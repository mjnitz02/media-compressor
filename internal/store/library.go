package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// This file answers "how is one library doing", which is the question the
// first UI could not be asked at all.
//
// A file belongs to whichever library it lives underneath, and that is
// derived here rather than stored. The library is configuration: caching it
// in a column would be the config-in-SQLite mixing this package exists to
// avoid, and it would go stale the moment a path was edited in YAML. What
// makes deriving it cheap is that `path` is the primary key, so "under this
// root" is a half-open key range and rides the index directly.

// pathRange turns a library root into the half-open key range holding every
// file under it.
//
// '0' is the character immediately after '/', so [root+"/", root+"0") is
// exactly "the paths that start with root and a separator". That is an index
// range on the primary key -- no LIKE, and so no escaping of the underscores
// that media filenames are full of. See escapeLike for what that costs
// elsewhere.
func pathRange(root string) (lo, hi string) {
	root = strings.TrimSuffix(root, "/")
	return root + "/", root + "0"
}

// rangeWhere builds the "is under one of these roots" condition. No roots
// means the whole table, which is how the estate-wide totals are asked for.
func rangeWhere(roots []string) (string, []any) {
	if len(roots) == 0 {
		return "1", nil
	}
	parts := make([]string, 0, len(roots))
	args := make([]any, 0, len(roots)*2)
	for _, root := range roots {
		lo, hi := pathRange(root)
		parts = append(parts, "(path >= ? AND path < ?)")
		args = append(args, lo, hi)
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// LibraryStats is everything a library's header needs, from one range scan of
// that library's slice of `files`.
type LibraryStats struct {
	Total int
	Bytes int64

	// These six are a disjoint partition of Total, and they are what the
	// stacked bar draws. TestSegmentsAccountForEveryFile pins that they add
	// up: a bar whose segments do not sum to the total is a bar that is
	// quietly hiding files.
	NeedsWork   int
	LeftAlone   int
	Declined    int
	Failed      int
	Unplannable int
	Undecided   int

	// These are filter-chip counts, not bar segments, and they overlap the
	// six above on purpose. An encode declined on the floor can still need a
	// remux for its audio, so that file is counted in NeedsWork and again in
	// FloorAll -- which is right for a chip ("show me everything the floor
	// declined") and wrong for a bar. Never add these into one.
	FloorAll int

	// NotableNotes and InfoNotes split the noted files by the highest level
	// they carry, so the two are disjoint with each other (though not with
	// the six). The split is the point: the info note about untrustworthy
	// language tags fires on thousands of anime files, and counted together
	// with the rare notable one it made the old Notes count meaningless.
	NotableNotes int
	InfoNotes    int
}

// LibraryStats counts one library's files by what was concluded about them.
//
// One query, one range scan per root. The conditional sums are what let the
// page say "8,901 left alone" without ever fetching 8,901 rows -- the counts
// are exact and the row list underneath is paged.
func (s *Store) LibraryStats(ctx context.Context, roots []string) (LibraryStats, error) {
	where, rangeArgs := rangeWhere(roots)

	// Named parameters rather than positional ones: there are a dozen
	// placeholders here and interleaving them with the range arguments by
	// hand is how a bucket ends up counting the wrong thing.
	args := []any{
		sql.Named("encode", string(decide.ActionEncode)),
		sql.Named("remux", string(decide.ActionRemux)),
		sql.Named("none", string(decide.ActionNone)),
		sql.Named("floor", string(decide.VideoSkippedFloor)),
		sql.Named("notable", noteLevelMarker(decide.NoteNotable)),
		sql.Named("warning", noteLevelMarker(decide.NoteWarning)),
	}
	args = append(args, rangeArgs...)

	var st LibraryStats
	err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(size), 0),

			-- The six disjoint segments, in the order the bar draws them.
			-- Every file lands in exactly one: failed first, then undecided,
			-- then the decided ones split by action, and anything decided
			-- that is neither work nor a leave-alone falls through to
			-- unplannable rather than vanishing.
			COALESCE(SUM(decided_at > 0 AND failures = 0 AND action IN (:encode, :remux)), 0),
			COALESCE(SUM(decided_at > 0 AND failures = 0 AND action = :none AND video <> :floor), 0),
			COALESCE(SUM(decided_at > 0 AND failures = 0 AND action = :none AND video =  :floor), 0),
			COALESCE(SUM(failures > 0), 0),
			COALESCE(SUM(decided_at > 0 AND failures = 0
				AND action NOT IN (:encode, :remux, :none)), 0),
			COALESCE(SUM(decided_at = 0 AND failures = 0), 0),

			-- The overlapping chip counts. A file's notes count once, at
			-- the highest level among them.
			COALESCE(SUM(video = :floor), 0),
			COALESCE(SUM(instr(char(10) || notes, :notable) > 0
				OR instr(char(10) || notes, :warning) > 0), 0),
			COALESCE(SUM(notes <> '' AND instr(char(10) || notes, :notable) = 0
				AND instr(char(10) || notes, :warning) = 0), 0)
		FROM files WHERE `+where,
		args...).Scan(
		&st.Total, &st.Bytes,
		&st.NeedsWork, &st.LeftAlone, &st.Declined, &st.Failed, &st.Unplannable, &st.Undecided,
		&st.FloorAll, &st.NotableNotes, &st.InfoNotes)
	return st, err
}

// LibraryWork is what a library's history adds to its statistics: when it was
// last touched and how much space that has reclaimed.
type LibraryWork struct {
	LastFinished time.Time
	BytesSaved   int64
	Done         int
	Failed       int
}

// WorkByLibrary summarises the jobs table per library, in one pass.
//
// It keys on the `library` column of `jobs` rather than on a path range,
// because that column records which library the job was run for at the time
// -- which is the honest answer even if the path has since been moved between
// libraries in YAML.
func (s *Store) WorkByLibrary(ctx context.Context) (map[string]LibraryWork, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT library,
			COALESCE(MAX(finished_at), 0),
			COALESCE(SUM(CASE WHEN status = ? AND size_after > 0
				THEN size_before - size_after ELSE 0 END), 0),
			COALESCE(SUM(status = ?), 0),
			COALESCE(SUM(status = ?), 0)
		FROM jobs GROUP BY library`, StatusDone, StatusDone, StatusFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]LibraryWork{}
	for rows.Next() {
		var name string
		var finished int64
		var w LibraryWork
		if err := rows.Scan(&name, &finished, &w.BytesSaved, &w.Done, &w.Failed); err != nil {
			return nil, err
		}
		w.LastFinished = fromUnix(finished)
		out[name] = w
	}
	return out, rows.Err()
}

// Filter is one chip on a library page. The chips overlap deliberately; see
// LibraryStats.
type Filter string

const (
	// FilterNeedsWork is the default view, and it is the whole scale fix:
	// the nine-thousand-row buckets are one click away and are never
	// rendered by accident.
	FilterNeedsWork Filter = "needs-work"
	FilterLeftAlone Filter = "left-alone"
	FilterDeclined  Filter = "declined"
	FilterFailed    Filter = "failed"
	FilterNotable   Filter = "notable"
	FilterInfo      Filter = "info"
	FilterAll       Filter = "all"
)

// condition is the SQL this filter selects by, with its bound arguments. It
// mirrors LibraryStats exactly -- a chip whose count and whose rows disagree
// is worse than either on its own -- including the overlapping chips
// (declined, notable, info), which use the same definitions there.
func (f Filter) condition() (string, []any) {
	switch f {
	case FilterNeedsWork:
		return "decided_at > 0 AND failures = 0 AND action IN (?, ?)",
			[]any{string(decide.ActionEncode), string(decide.ActionRemux)}
	case FilterLeftAlone:
		return "decided_at > 0 AND failures = 0 AND action = ? AND video <> ?",
			[]any{string(decide.ActionNone), string(decide.VideoSkippedFloor)}
	case FilterDeclined:
		return "video = ?", []any{string(decide.VideoSkippedFloor)}
	case FilterFailed:
		return "failures > 0", nil
	case FilterNotable:
		return "instr(char(10) || notes, ?) > 0 OR instr(char(10) || notes, ?) > 0",
			[]any{noteLevelMarker(decide.NoteNotable), noteLevelMarker(decide.NoteWarning)}
	case FilterInfo:
		return "notes <> '' AND instr(char(10) || notes, ?) = 0 AND instr(char(10) || notes, ?) = 0",
			[]any{noteLevelMarker(decide.NoteNotable), noteLevelMarker(decide.NoteWarning)}
	}
	return "1", nil
}

// Valid reports whether this is a filter the UI knows, so that a hand-edited
// URL falls back to the default rather than silently listing everything.
func (f Filter) Valid() bool {
	switch f {
	case FilterNeedsWork, FilterLeftAlone, FilterDeclined, FilterFailed, FilterNotable, FilterInfo, FilterAll:
		return true
	}
	return false
}

// Sort is the row order. There are two, not arbitrary sortable columns: each
// one needs its own keyset cursor, and "what are my biggest outstanding
// files" is the only question the path order does not already answer.
type Sort string

const (
	SortPath Sort = "path"
	SortSize Sort = "size"
)

// FileQuery asks for one page of a library's files.
type FileQuery struct {
	// Roots are the library's configured paths. Empty means the whole table.
	Roots  []string
	Filter Filter
	Sort   Sort

	// Search is matched anywhere in the path. It is a plain LIKE and so a
	// full scan of the range, which is tens of milliseconds on 40,000 rows.
	// FTS5 would be a new dependency and a second index to keep in step, for
	// a query that is already fast enough.
	Search string

	// TargetKbpsFrom and TargetKbpsTo narrow to one band of the floor
	// histogram, which is what makes a bar in it clickable: "show me the
	// files a floor of 2500 kbps would unlock". Zero means unbounded.
	TargetKbpsFrom int
	TargetKbpsTo   int

	// AfterPath and AfterSize are the keyset cursor: the last row of the
	// previous page. Keyset rather than OFFSET because it rides the primary
	// key, costs nothing to skip ahead, and stays stable while a pass is
	// inserting rows underneath the reader.
	AfterPath string
	AfterSize int64

	Limit int
}

// FilePage is one page of rows plus the cursor for the next.
type FilePage struct {
	Files []FileState

	// More is true when there is at least one further row. It is known
	// without a second COUNT because the query fetches one row more than it
	// returns.
	More bool

	// NextPath and NextSize are the cursor to pass back as AfterPath and
	// AfterSize. Both are zero when More is false.
	NextPath string
	NextSize int64
}

// FilesInLibrary lists one page of a library's files.
func (s *Store) FilesInLibrary(ctx context.Context, q FileQuery) (FilePage, error) {
	if q.Limit <= 0 {
		q.Limit = 100
	}
	if !q.Filter.Valid() {
		q.Filter = FilterNeedsWork
	}

	where, args := rangeWhere(q.Roots)

	cond, condArgs := q.Filter.condition()
	where += " AND (" + cond + ")"
	args = append(args, condArgs...)

	if q.Search != "" {
		where += ` AND path LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(q.Search)+"%")
	}

	// Half-open, matching the bands FloorHistogram produces, so clicking a
	// bar lists exactly the files that bar counted.
	if q.TargetKbpsFrom > 0 {
		where += " AND target_kbps >= ?"
		args = append(args, q.TargetKbpsFrom)
	}
	if q.TargetKbpsTo > 0 {
		where += " AND target_kbps < ?"
		args = append(args, q.TargetKbpsTo)
	}

	// The cursor has to match the sort exactly, including the tie-break on
	// path, or a page boundary that falls inside a run of equal sizes either
	// repeats rows or skips them.
	order := "ORDER BY path"
	if q.Sort == SortSize {
		order = "ORDER BY size DESC, path"
	}
	if q.AfterPath != "" {
		if q.Sort == SortSize {
			where += " AND (size < ? OR (size = ? AND path > ?))"
			args = append(args, q.AfterSize, q.AfterSize, q.AfterPath)
		} else {
			where += " AND path > ?"
			args = append(args, q.AfterPath)
		}
	}

	// One row more than asked for, which answers "is there a next page"
	// without a second query.
	args = append(args, q.Limit+1)

	files, err := s.queryFiles(ctx,
		"SELECT "+fileColumns+" FROM files WHERE "+where+" "+order+" LIMIT ?", args...)
	if err != nil {
		return FilePage{}, err
	}

	page := FilePage{Files: files}
	if len(files) > q.Limit {
		last := files[q.Limit-1]
		page.Files = files[:q.Limit]
		page.More, page.NextPath, page.NextSize = true, last.Path, last.Size
	}
	return page, nil
}

// FloorHistogram buckets the files the bitrate floor declined by how far
// under it they landed.
//
// This is a histogram and not a list because the reason strings embed their
// numbers -- "target bitrate 2410 kbps below floor 3000 kbps" -- so grouping
// by reason text collapses nothing, and because no list of 7,880 rows will
// ever answer the question the operator actually has: would dropping the
// floor to 2500 unlock much? Changing the floor on the strength of this
// should still show up as a reviewed diff in the golden corpus.
type FloorBucket struct {
	// FromKbps and ToKbps are the half-open target-bitrate band, so the
	// cumulative count is "how many files a floor of ToKbps would unlock".
	FromKbps int
	ToKbps   int
	Count    int
	Bytes    int64
}

// FloorHistogram returns the declined files banded by target bitrate, lowest
// band first. Width is the band size in kbps.
func (s *Store) FloorHistogram(ctx context.Context, roots []string, width int) ([]FloorBucket, error) {
	if width <= 0 {
		width = 250
	}
	where, args := rangeWhere(roots)
	args = append([]any{width}, args...)

	rows, err := s.db.QueryContext(ctx, `
		SELECT (target_kbps / ?) AS band, COUNT(*), COALESCE(SUM(size), 0)
		FROM files
		WHERE `+where+` AND video = ? AND target_kbps > 0
		GROUP BY band ORDER BY band`, append(args, string(decide.VideoSkippedFloor))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FloorBucket
	for rows.Next() {
		var band int
		var b FloorBucket
		if err := rows.Scan(&band, &b.Count, &b.Bytes); err != nil {
			return nil, err
		}
		b.FromKbps, b.ToKbps = band*width, (band+1)*width
		out = append(out, b)
	}
	return out, rows.Err()
}

// FileByPath is everything known about one path, for the single-file view.
func (s *Store) FileByPath(ctx context.Context, path string) (FileState, bool, error) {
	f, err := scanFile(s.db.QueryRowContext(ctx,
		"SELECT "+fileColumns+" FROM files WHERE path = ?", path))
	if errors.Is(err, sql.ErrNoRows) {
		return FileState{}, false, nil
	}
	if err != nil {
		return FileState{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return f, true, nil
}

// JobsForPath is every job that has touched this path, newest first.
func (s *Store) JobsForPath(ctx context.Context, path string, limit int) ([]JobRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	return s.queryJobs(ctx, "SELECT "+jobColumns+` FROM jobs
		WHERE path = ? OR final_path = ? ORDER BY started_at DESC, id DESC LIMIT ?`,
		path, path, limit)
}
