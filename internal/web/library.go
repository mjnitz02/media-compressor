package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mjnitz02/media-compressor/internal/store"
)

// This file is the library level of the UI, and the reason the rest of it is
// being reshaped.
//
// The first version partitioned files by why they were decided -- outstanding,
// declined, noted, held back -- which at 40,000 files makes every bucket
// either enormous or empty. The axis that does partition well is the library,
// and it was missing entirely: libraries appeared once, as a static config
// dump. So this page is per library, with statistics above one filterable
// table, and the filter defaults to the few hundred files that need work
// rather than the nine thousand that do not.

// rowLimit is how many file rows one request renders. The rest arrive a page
// at a time through the sentinel at the foot of the table, so this is a batch
// size and not the wall the old 250-row limit was.
const rowLimit = 100

// barSegment is one piece of a stacked bar, ready for the template. Only
// non-empty segments are produced: a zero-width segment is invisible anyway
// and its label is noise.
type barSegment struct {
	Class string
	Label string
	Count int
	Pct   float64
}

// segments turns a library's disjoint counts into the bar.
//
// The order is deliberate -- what needs doing, then what is settled, then
// what is wrong -- and the labels are the words the rest of the UI uses. The
// bar draws only store.LibraryStats' disjoint six; the overlapping chip
// counts beside them would make it add up to more than the library holds.
func segments(st store.LibraryStats) []barSegment {
	if st.Total == 0 {
		return nil
	}
	all := []barSegment{
		{"work", "needs work", st.NeedsWork, 0},
		{"floor", "declined on the floor", st.Declined, 0},
		{"alone", "left alone", st.LeftAlone, 0},
		{"undecided", "not yet decided", st.Undecided, 0},
		{"unplannable", "could not be planned", st.Unplannable, 0},
		{"failed", "failed", st.Failed, 0},
	}
	out := make([]barSegment, 0, len(all))
	for _, seg := range all {
		if seg.Count == 0 {
			continue
		}
		seg.Pct = float64(seg.Count) / float64(st.Total) * 100
		out = append(out, seg)
	}
	return out
}

// libraryView is one library: what the operator asked for, next to what has
// happened to it.
type libraryView struct {
	Name      string
	Profile   string
	Container string
	Paths     []string

	Stats store.LibraryStats
	Bar   []barSegment
	Work  store.LibraryWork

	// Now is the clock. It is carried on the library rather than read from
	// the page because a template invoked with one library as its data
	// cannot reach the page's own fields through $.
	Now time.Time
}

// Href is the link to this library's own page.
func (l libraryView) Href() string { return "/library/" + url.PathEscape(l.Name) }

// libraryViews reads every configured library and its statistics.
//
// One range scan per library, which is where the cost of this page is: eight
// libraries is eight scans, and that is the whole Libraries page. It is not
// on the activity poll, which still touches no database at all.
func (s *Server) libraryViews(r *http.Request) ([]libraryView, error) {
	if s.opts.Config == nil {
		return nil, nil
	}
	work, err := s.opts.Store.WorkByLibrary(r.Context())
	if err != nil {
		return nil, err
	}

	out := make([]libraryView, 0, len(s.opts.Config.Libraries))
	for _, l := range s.opts.Config.Libraries {
		st, err := s.opts.Store.LibraryStats(r.Context(), l.Paths)
		if err != nil {
			return nil, err
		}
		out = append(out, libraryView{
			Now:       s.now(),
			Name:      l.Name,
			Profile:   l.Profile.Name,
			Container: string(l.Profile.Container),
			Paths:     l.Paths,
			Stats:     st,
			Bar:       segments(st),
			Work:      work[l.Name],
		})
	}
	return out, nil
}

// findLibrary looks a library up by the name in the URL. It matches the
// configured name exactly rather than normalising, so a mistyped link is a
// 404 and not a page about some other library's files.
func (s *Server) findLibrary(name string) (libraryView, bool, error) {
	if s.opts.Config == nil {
		return libraryView{}, false, nil
	}
	for _, l := range s.opts.Config.Libraries {
		if l.Name != name {
			continue
		}
		return libraryView{
			Now: s.now(), Name: l.Name, Profile: l.Profile.Name,
			Container: string(l.Profile.Container), Paths: l.Paths,
		}, true, nil
	}
	return libraryView{}, false, nil
}

// chip is one segmented filter control.
type chip struct {
	Label string
	Count int
	Href  string
	On    bool
}

// filterLabels are the chip captions. The counts beside them are exact, from
// the aggregate -- which is what lets the page say "8,901 left alone" without
// ever rendering 8,901 rows.
var filterLabels = []struct {
	Filter store.Filter
	Label  string
	Count  func(store.LibraryStats) int
}{
	{store.FilterNeedsWork, "needs work", func(s store.LibraryStats) int { return s.NeedsWork }},
	{store.FilterLeftAlone, "left alone", func(s store.LibraryStats) int { return s.LeftAlone }},
	{store.FilterDeclined, "declined on the floor", func(s store.LibraryStats) int { return s.FloorAll }},
	{store.FilterFailed, "failed", func(s store.LibraryStats) int { return s.Failed }},
	// Two note chips, not one. The info note about untrustworthy language
	// tags fires on thousands of anime files; counted together with the
	// rare notable one it made the old Notes count mean nothing.
	{store.FilterNotable, "notable", func(s store.LibraryStats) int { return s.NotableNotes }},
	{store.FilterInfo, "info notes", func(s store.LibraryStats) int { return s.InfoNotes }},
	{store.FilterAll, "all", func(s store.LibraryStats) int { return s.Total }},
}

// listing is the state of one library's table, all of it taken from the URL
// so that the page is bookmarkable, the back button works, and HTMX gets
// hx-push-url for nothing.
type listing struct {
	Library string
	Filter  store.Filter
	Sort    store.Sort
	Search  string

	// BandFrom and BandTo narrow to one bar of the floor histogram, so that
	// clicking a bar lists exactly the files it counted.
	BandFrom int
	BandTo   int

	// After is the keyset cursor, and is only ever set on the fragment
	// request the sentinel makes.
	AfterPath string
	AfterSize int64
}

// readListing pulls the table's state out of a request. Anything unrecognised
// falls back to the default rather than being reported as an error: these are
// hand-editable URLs, and the right answer to a mistyped filter is the
// default view, not a 500.
func readListing(r *http.Request) listing {
	q := r.URL.Query()
	l := listing{
		Library:   q.Get("library"),
		Filter:    store.Filter(q.Get("state")),
		Sort:      store.Sort(q.Get("sort")),
		Search:    strings.TrimSpace(q.Get("q")),
		AfterPath: q.Get("after"),
	}
	if name := r.PathValue("name"); name != "" {
		l.Library = name
	}
	if !l.Filter.Valid() {
		l.Filter = store.FilterNeedsWork
	}
	if l.Sort != store.SortSize {
		l.Sort = store.SortPath
	}
	if n, err := strconv.ParseInt(q.Get("after_size"), 10, 64); err == nil {
		l.AfterSize = n
	}
	l.BandFrom, _ = strconv.Atoi(q.Get("from"))
	l.BandTo, _ = strconv.Atoi(q.Get("to"))
	return l
}

// values is this listing as query parameters. Defaults are left out so that
// the common URL stays short and legible.
func (l listing) values() url.Values {
	v := url.Values{}
	if l.Filter != store.FilterNeedsWork {
		v.Set("state", string(l.Filter))
	}
	if l.Sort != store.SortPath {
		v.Set("sort", string(l.Sort))
	}
	if l.Search != "" {
		v.Set("q", l.Search)
	}
	if l.BandFrom > 0 {
		v.Set("from", strconv.Itoa(l.BandFrom))
	}
	if l.BandTo > 0 {
		v.Set("to", strconv.Itoa(l.BandTo))
	}
	return v
}

// pageHref is the bookmarkable link to this view of the library.
func (l listing) pageHref() string {
	href := "/library/" + url.PathEscape(l.Library)
	if v := l.values().Encode(); v != "" {
		href += "?" + v
	}
	return href
}

// fragmentHref is what the "show more" sentinel fetches: the same view, from
// one row past the end of what is already on screen.
func (l listing) fragmentHref(afterPath string, afterSize int64) string {
	v := l.values()
	v.Set("library", l.Library)
	v.Set("after", afterPath)
	if l.Sort == store.SortSize {
		v.Set("after_size", strconv.FormatInt(afterSize, 10))
	}
	return "/partials/files?" + v.Encode()
}

// withFilter is this listing showing a different chip, back at the first row.
// Changing chip also drops the histogram band, which only means anything
// inside the declined bucket.
func (l listing) withFilter(f store.Filter) listing {
	l.Filter, l.AfterPath, l.AfterSize = f, "", 0
	l.BandFrom, l.BandTo = 0, 0
	return l
}

// withSort is this listing in a different order, back at the first row.
func (l listing) withSort(s store.Sort) listing {
	l.Sort, l.AfterPath, l.AfterSize = s, "", 0
	return l
}

// withBand is this listing narrowed to one bar of the floor histogram.
func (l listing) withBand(from, to int) listing {
	l.BandFrom, l.BandTo = from, to
	l.AfterPath, l.AfterSize = "", 0
	return l
}

// withoutBand clears the histogram band, for the "all of them" link beside a
// narrowed table.
func (l listing) withoutBand() listing { return l.withBand(0, 0) }

// rows is the table body: a page of files plus whatever comes after it.
//
// It is rendered both inside the full page and on its own, because the
// sentinel row at the foot replaces itself with the next batch and a fresh
// sentinel. That is the whole of the pagination: no offsets, no row count, no
// second query.
type rows struct {
	Files []fileRow

	// More and NextHref drive the sentinel. NextHref is empty when this is
	// the last page.
	More     bool
	NextHref string
	Batch    int

	// Columns is the table's width, for the sentinel's colspan. A wrong
	// number here is a visibly broken row rather than a subtle bug, but it
	// still has to be passed in rather than guessed.
	Columns int
}

func (s *Server) listRows(r *http.Request, l listing, roots []string) (rows, error) {
	page, err := s.opts.Store.FilesInLibrary(r.Context(), store.FileQuery{
		Roots: roots, Filter: l.Filter, Sort: l.Sort, Search: l.Search,
		TargetKbpsFrom: l.BandFrom, TargetKbpsTo: l.BandTo,
		AfterPath: l.AfterPath, AfterSize: l.AfterSize, Limit: rowLimit,
	})
	if err != nil {
		return rows{}, err
	}
	out := rows{
		Files: s.rows(page.Files),
		More:  page.More, Batch: rowLimit, Columns: 6,
	}
	if page.More {
		out.NextHref = l.fragmentHref(page.NextPath, page.NextSize)
	}
	return out, nil
}

type libraryPage struct {
	page
	Library libraryView
	Listing listing
	Chips   []chip
	Rows    rows

	// SortHrefs are the two orders this table can be read in. Two, not
	// arbitrary sortable columns: each order needs its own keyset cursor, and
	// "what are my biggest outstanding files" is the only question the path
	// order does not already answer.
	ByPath string
	BySize string

	// Floor is shown on the declined chip only. It answers the question a
	// list of several thousand declined files never will: would dropping the
	// floor unlock much?
	Floor      []floorBand
	FloorTotal int

	// AllBands clears a histogram selection, for the link beside a table
	// that one bar has narrowed.
	AllBands string
}

// floorBand is one bar of the histogram, with the running total that makes it
// readable as "a floor of this much would unlock this many files".
type floorBand struct {
	store.FloorBucket
	Cumulative int
	Pct        float64
	Href       string
	On         bool
}

func (s *Server) library(w http.ResponseWriter, r *http.Request) error {
	l := readListing(r)
	lib, ok, err := s.findLibrary(l.Library)
	if err != nil {
		return err
	}
	if !ok {
		http.NotFound(w, r)
		return nil
	}

	base, err := s.base(r, "libraries", lib.Name)
	if err != nil {
		return err
	}

	if lib.Stats, err = s.opts.Store.LibraryStats(r.Context(), lib.Paths); err != nil {
		return err
	}
	lib.Bar = segments(lib.Stats)

	work, err := s.opts.Store.WorkByLibrary(r.Context())
	if err != nil {
		return err
	}
	lib.Work = work[lib.Name]

	chips := make([]chip, 0, len(filterLabels))
	for _, f := range filterLabels {
		chips = append(chips, chip{
			Label: f.Label, Count: f.Count(lib.Stats),
			Href: l.withFilter(f.Filter).pageHref(), On: f.Filter == l.Filter,
		})
	}

	body, err := s.listRows(r, l, lib.Paths)
	if err != nil {
		return err
	}

	p := libraryPage{
		page: base, Library: lib, Listing: l, Chips: chips, Rows: body,
		ByPath: l.withSort(store.SortPath).pageHref(),
		BySize: l.withSort(store.SortSize).pageHref(),
	}

	if l.Filter == store.FilterDeclined && lib.Stats.FloorAll > 0 {
		if p.Floor, p.FloorTotal, err = s.floor(r, l, lib.Paths); err != nil {
			return err
		}
		p.AllBands = l.withoutBand().pageHref()
	}
	return s.render(w, "library", p)
}

// floor builds the histogram of how far under the bitrate floor the declined
// encodes landed.
//
// A histogram and not a list because the reason strings embed their numbers --
// "target bitrate 2410 kbps below floor 3000 kbps" -- so grouping by reason
// text collapses nothing. Given that the floor is the single most important
// quality control in the system, this is the screen worth building.
func (s *Server) floor(r *http.Request, l listing, roots []string) ([]floorBand, int, error) {
	buckets, err := s.opts.Store.FloorHistogram(r.Context(), roots, 250)
	if err != nil {
		return nil, 0, err
	}

	total, widest := 0, 0
	for _, b := range buckets {
		total += b.Count
		if b.Count > widest {
			widest = b.Count
		}
	}

	out := make([]floorBand, 0, len(buckets))
	running := 0
	for _, b := range buckets {
		running += b.Count
		band := floorBand{FloorBucket: b, Cumulative: running}
		if widest > 0 {
			band.Pct = float64(b.Count) / float64(widest) * 100
		}
		band.Href = l.withBand(b.FromKbps, b.ToKbps).pageHref()
		band.On = l.BandFrom == b.FromKbps && l.BandTo == b.ToKbps
		out = append(out, band)
	}
	return out, total, nil
}

type librariesPage struct {
	page
	Libraries []libraryView
	Estate    store.LibraryStats
	EstateBar []barSegment

	// Unattributed is how many rows sit under no configured library path.
	// They are rows for files whose library was removed from the YAML: the
	// scanner never visits them again, so nothing sweeps them away either.
	// It is information, not a warning, so it reads as a quiet line.
	Unattributed int
}

func (s *Server) libraries(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "libraries", "Libraries")
	if err != nil {
		return err
	}
	libs, err := s.libraryViews(r)
	if err != nil {
		return err
	}
	estate, err := s.opts.Store.LibraryStats(r.Context(), nil)
	if err != nil {
		return err
	}

	attributed := 0
	for _, l := range libs {
		attributed += l.Stats.Total
	}
	return s.render(w, "libraries", librariesPage{
		page: base, Libraries: libs, Estate: estate, EstateBar: segments(estate),
		Unattributed: estate.Total - attributed,
	})
}
