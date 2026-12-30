package store

import (
	"context"
	"sort"
	"time"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// The queries in this file exist for the web UI, and they are all reads.
//
// Nothing here interprets a decision. The reason strings and notes are the
// ones decide and encode produced, verbatim, which is deliberate -- a status
// code the UI translates back into English is a second place for the meaning
// to drift, and this has to make sense to somebody who last looked six months
// ago.

// WarningGroup is every warning-level note with one cause, counted once.
//
// A wrong PUID/PGID makes the ownership warning fire on every replacement
// identically. Four thousand rows is a strictly worse way to say that than
// one line with a count, so warnings are grouped by Code and the newest one
// is kept as the example: its text is the verbatim explanation, and its path
// is somewhere to start looking.
type WarningGroup struct {
	Code string

	// Files is how many distinct paths raised it. A file retried after a
	// failure can have two jobs; it is still one file with the problem.
	Files int

	// Example and ExamplePath are from the newest job that raised it, and
	// LatestAt is when that job started.
	Example     string
	ExamplePath string
	LatestAt    time.Time
}

// RecentWarnings groups the warning-level notes on jobs started at or after
// since, biggest group first.
//
// Warnings live on jobs and never on files: they are raised by the replace
// itself, and the file row is forgotten the moment that succeeds. The window
// is the caller's choice and is what lets a fixed problem stop being reported
// -- the jobs table keeps everything forever, so "ever" would mean a PUID set
// wrong for one afternoon two years ago is still on the front page.
//
// The text column is filtered in SQL by its level marker and the lines are
// parsed here. The jobs table holds one row per replacement, not per file
// seen, and jobs_started bounds the scan to the window.
func (s *Store) RecentWarnings(ctx context.Context, since time.Time) ([]WarningGroup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT path, started_at, notes FROM jobs
		WHERE started_at >= ? AND instr(char(10) || notes, ?) > 0
		ORDER BY started_at DESC, id DESC`,
		unix(since), noteLevelMarker(decide.NoteWarning))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	groups := map[string]*WarningGroup{}
	seen := map[string]map[string]bool{}
	for rows.Next() {
		var path, notes string
		var started int64
		if err := rows.Scan(&path, &started, &notes); err != nil {
			return nil, err
		}
		for _, n := range splitNotes(notes) {
			if n.Level != decide.NoteWarning {
				continue
			}
			g, ok := groups[n.Code]
			if !ok {
				// Rows arrive newest first, so the first one seen for a code
				// is its example.
				g = &WarningGroup{Code: n.Code, Example: n.Text, ExamplePath: path,
					LatestAt: fromUnix(started)}
				groups[n.Code] = g
				seen[n.Code] = map[string]bool{}
			}
			if !seen[n.Code][path] {
				seen[n.Code][path] = true
				g.Files++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]WarningGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	// Biggest first, and by code after that so the order is stable from one
	// page load to the next.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Files != out[j].Files {
			return out[i].Files > out[j].Files
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

func (s *Store) queryFiles(ctx context.Context, query string, args ...any) ([]FileState, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FileState
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) queryJobs(ctx context.Context, query string, args ...any) ([]JobRecord, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []JobRecord
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
