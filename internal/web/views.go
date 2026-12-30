package web

import (
	"net/http"
	"time"

	"github.com/mjnitz02/media-compressor/internal/daemon"
	"github.com/mjnitz02/media-compressor/internal/decide"
	"github.com/mjnitz02/media-compressor/internal/store"
)

// listLimit is how many rows the older listing pages show. The library view
// has no such wall -- it pages with a keyset cursor -- and these pages are on
// their way out, so this stays only as long as they do.
const listLimit = 250

// page is what every template can rely on being there: the clock, and
// whatever the loop is doing.
//
// It is deliberately almost empty. The first version computed the whole
// dashboard here -- eight aggregates, two unindexed scans over `notes`, and a
// GROUP BY over every file -- on every page load, for a nav that showed three
// badges. That is roughly ten scans of a 40,000-row table per page view, on
// the single connection the scanning pass is writing through. The badges are
// gone and so is the cost: each page now asks only for what it draws.
type page struct {
	Title   string
	Nav     string
	Version string
	Now     time.Time

	// Activity is nil when this process is not running the loop -- `serve`
	// pointed at a database, or a daemon that has not started yet. The
	// templates say so rather than showing an idle daemon that is not there.
	Activity  *daemon.Activity
	HasEngine bool

	// Message is a one-off line above the page, for the result of a button.
	Message string
}

// base gathers what the layout needs, which is the activity block and nothing
// from the database at all.
func (s *Server) base(r *http.Request, nav, title string) (page, error) {
	p := page{Title: title, Nav: nav, Version: s.opts.Version, Now: s.now()}
	if s.opts.Engine != nil {
		a := s.opts.Engine.Activity()
		p.Activity, p.HasEngine = &a, true
	}
	return p, nil
}

// minAge is the settle period, which the file views need in order to say why
// a file is not eligible yet.
func (s *Server) minAge() time.Duration {
	if s.opts.Config == nil {
		return 0
	}
	return time.Duration(s.opts.Config.Scanner.MinAgeSeconds) * time.Second
}

// libraryFor names the library a path belongs to, or "" when it is under
// none. The library is configuration, so this asks the config -- it is never
// read back out of the database.
func (s *Server) libraryFor(path string) string {
	if s.opts.Config == nil {
		return ""
	}
	if lib, ok := s.opts.Config.LibraryFor(path); ok {
		return lib.Name
	}
	return ""
}

// needsYou is one actionable line on the Now page. The list is empty far more
// often than not, and when it is, the page shows nothing at all rather than a
// reassuring green row -- the absence is the message.
type needsYou struct {
	Text  string
	Href  string
	Count int
}

type nowPage struct {
	page
	Estate    store.LibraryStats
	EstateBar []barSegment
	Libraries []libraryView

	NeedsYou []needsYou
	Saved    int64
	Done     int
}

// now answers only two questions: what is happening, and does anything need
// me.
//
// What it no longer does is show four tables. The config dump moved to the
// Libraries page, the decision rollup and the recent-passes and recent-jobs
// tables to the pages that are about those things. A landing page with four
// tables on it is a table of tables.
func (s *Server) nowView(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "now", "Now")
	if err != nil {
		return err
	}
	estate, err := s.opts.Store.LibraryStats(r.Context(), nil)
	if err != nil {
		return err
	}
	libs, err := s.libraryViews(r)
	if err != nil {
		return err
	}

	p := nowPage{page: base, Estate: estate, EstateBar: segments(estate), Libraries: libs}
	for _, l := range libs {
		p.Saved += l.Work.BytesSaved
		p.Done += l.Work.Done
	}

	// Only genuinely actionable things belong here. A failed encode means the
	// source may be damaged and wants looking at; a conservative decision
	// does not, however many files it covers.
	if estate.Failed > 0 {
		p.NeedsYou = append(p.NeedsYou, needsYou{
			Count: estate.Failed,
			Text:  "failed and are being held back -- the source may be damaged",
			Href:  "/blocked",
		})
	}
	if estate.Total == 0 {
		p.NeedsYou = append(p.NeedsYou, needsYou{
			Text: "Nothing has been scanned yet. Start the daemon, or run " +
				"media-compressor scan -library NAME.",
		})
	}
	return s.render(w, "now", p)
}

// fileRow is a file plus the two questions the database alone cannot answer:
// is it eligible yet, and is something holding it back. Both need the clock
// and the configured settle period, so they are worked out here rather than
// in the query.
type fileRow struct {
	store.FileState
	Waiting string
}

func (s *Server) rows(files []store.FileState) []fileRow {
	now, minAge := s.now(), s.minAge()
	out := make([]fileRow, 0, len(files))
	for _, f := range files {
		row := fileRow{FileState: f}
		if blocked, why := f.Blocked(now); blocked {
			row.Waiting = why
		} else if settled, why := f.Settled(minAge, now); !settled {
			row.Waiting = why
		}
		out = append(out, row)
	}
	return out
}

// filesFragment is the sentinel's reply: the next batch of rows, and a fresh
// sentinel after them.
func (s *Server) filesFragment(w http.ResponseWriter, r *http.Request) error {
	l := readListing(r)
	lib, ok, err := s.findLibrary(l.Library)
	if err != nil {
		return err
	}
	if !ok {
		http.NotFound(w, r)
		return nil
	}
	body, err := s.listRows(r, l, lib.Paths)
	if err != nil {
		return err
	}
	return s.renderFragment(w, "filerows", body)
}

type filePage struct {
	page
	Path    string
	Found   bool
	File    fileRow
	Library string
	Jobs    []store.JobRecord
}

// fileView is everything known about one path, in one place.
//
// This view did not exist at all before, which was the biggest gap in the
// UI: the decision, the notes, the settle state, the failure history and the
// jobs that have touched a file were spread over four pages and joinable only
// by eye. It is also where the detail that used to be crammed into table
// cells belongs, which is what lets the library table stay one line per file.
func (s *Server) fileView(w http.ResponseWriter, r *http.Request) error {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "no path given", http.StatusBadRequest)
		return nil
	}

	base, err := s.base(r, "", shortName(path))
	if err != nil {
		return err
	}
	p := filePage{page: base, Path: path, Library: s.libraryFor(path)}

	f, ok, err := s.opts.Store.FileByPath(r.Context(), path)
	if err != nil {
		return err
	}
	p.Found = ok
	if ok {
		p.File = s.rows([]store.FileState{f})[0]
	}

	// The jobs are worth showing even for a path the store has forgotten: a
	// successful replace drops the row, so the history is all that is left.
	if p.Jobs, err = s.opts.Store.JobsForPath(r.Context(), path, 20); err != nil {
		return err
	}
	return s.render(w, "file", p)
}

type queuePage struct {
	page
	Files     []fileRow
	Total     int
	Truncated bool
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "", "Outstanding work")
	if err != nil {
		return err
	}
	total, err := s.opts.Store.PendingCount(r.Context())
	if err != nil {
		return err
	}
	files, err := s.opts.Store.PendingFiles(r.Context(), listLimit)
	if err != nil {
		return err
	}
	return s.render(w, "queue", queuePage{
		page: base, Files: s.rows(files), Total: total, Truncated: total > len(files),
	})
}

type skippedPage struct {
	page
	Groups    []store.DecisionGroup
	Files     []fileRow
	Action    string
	Video     string
	Selected  string
	Truncated bool
}

// skipped is the decision rollup: the shape of the whole estate in six rows,
// with the files of one bucket under it. It is not partitioned by library,
// which is why it is being replaced by the chips on the library page.
func (s *Server) skipped(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "", "Decisions")
	if err != nil {
		return err
	}
	groups, err := s.opts.Store.DecisionGroups(r.Context())
	if err != nil {
		return err
	}

	action := decide.Action(r.URL.Query().Get("action"))
	video := decide.VideoDecision(r.URL.Query().Get("video"))
	chosen := action != "" || video != ""
	if !chosen {
		// The default view is the one worth auditing: encodes this tool
		// declined because the target bitrate came out under the floor. The
		// stack this replaces declined 7,880 files that way.
		video = decide.VideoSkippedFloor
	}

	files, err := s.opts.Store.FilesByDecision(r.Context(), action, video, listLimit)
	if err != nil {
		return err
	}
	if len(files) == 0 && !chosen {
		// Nothing has been declined on the floor, which is a fine answer but
		// a poor first screen. Show everything instead of an empty table
		// nobody asked for.
		action, video = "", ""
		if files, err = s.opts.Store.FilesByDecision(r.Context(), "", "", listLimit); err != nil {
			return err
		}
	}
	return s.render(w, "skipped", skippedPage{
		page: base, Groups: groups, Files: s.rows(files),
		Action: string(action), Video: string(video),
		Selected: describeBucket(action, video), Truncated: len(files) == listLimit,
	})
}

type notesPage struct {
	page
	Files []fileRow
	Jobs  []store.JobRecord
}

func (s *Server) notes(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "", "Safety notes")
	if err != nil {
		return err
	}
	files, err := s.opts.Store.FilesWithNotes(r.Context(), listLimit)
	if err != nil {
		return err
	}
	jobs, err := s.opts.Store.JobsWithNotes(r.Context(), 50)
	if err != nil {
		return err
	}
	return s.render(w, "notes", notesPage{page: base, Files: s.rows(files), Jobs: jobs})
}

type blockedPage struct {
	page
	Files []fileRow
}

func (s *Server) blocked(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "", "Held back")
	if err != nil {
		return err
	}
	files, err := s.opts.Store.BlockedFiles(r.Context(), listLimit)
	if err != nil {
		return err
	}
	return s.render(w, "blocked", blockedPage{page: base, Files: s.rows(files)})
}

type historyPage struct {
	page
	Jobs []store.JobRecord
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) error {
	base, err := s.base(r, "history", "History")
	if err != nil {
		return err
	}
	jobs, err := s.opts.Store.RecentJobs(r.Context(), 100)
	if err != nil {
		return err
	}
	return s.render(w, "history", historyPage{page: base, Jobs: jobs})
}

// activityData is the polled fragment. It deliberately reads nothing from the
// database: it is fetched every couple of seconds, and the one connection the
// store keeps is also the one the pass is writing its sightings through.
type activityData struct {
	Activity  *daemon.Activity
	HasEngine bool
	Now       time.Time
	Message   string
}

func (s *Server) activity(message string) activityData {
	d := activityData{Now: s.now(), Message: message}
	if s.opts.Engine != nil {
		a := s.opts.Engine.Activity()
		d.Activity, d.HasEngine = &a, true
	}
	return d
}

func (s *Server) activityFragment(w http.ResponseWriter, r *http.Request) error {
	return s.renderFragment(w, "activity", s.activity(""))
}

// startPass is the one button that causes work. It asks the loop to make a
// pass now instead of at the next interval -- the same pass, with the same
// settle rules and the same safety checks. There is no way from here to make
// it do anything it would not have done by itself.
func (s *Server) startPass(w http.ResponseWriter, r *http.Request) error {
	if s.opts.Engine == nil {
		w.WriteHeader(http.StatusConflict)
		return s.renderFragment(w, "activity",
			s.activity("Nothing is running here, so there is no pass to start."))
	}

	msg := "A pass is already running; this asks for another as soon as it finishes."
	if s.opts.Engine.Trigger() {
		msg = "Starting a pass now."
		if a := s.opts.Engine.Activity(); a.Busy() {
			msg = "A pass is already running; another will follow it."
		}
	}
	return s.renderFragment(w, "activity", s.activity(msg))
}

// retry clears the backoff on one file that failed. It writes to the database
// and nothing else: the file is tried again on the next pass, through exactly
// the same checks as any other file.
//
// It answers in whichever shape the caller asked for, because a reply that is
// a table row cannot be swapped into the file page and a paragraph cannot be
// swapped into a table.
func (s *Server) retry(w http.ResponseWriter, r *http.Request) error {
	path := r.FormValue("path")
	if path == "" {
		http.Error(w, "no path given", http.StatusBadRequest)
		return nil
	}
	if err := s.opts.Store.ClearFailures(r.Context(), path); err != nil {
		return err
	}
	if r.FormValue("as") == "line" {
		return s.renderFragment(w, "retried-line", path)
	}
	return s.renderFragment(w, "retried", path)
}

// describeBucket names the selected group in the words the rest of the UI
// uses, so the heading of the list matches the row that was clicked.
func describeBucket(a decide.Action, v decide.VideoDecision) string {
	switch {
	case a != "" && v != "":
		return actionLabel(a) + ", " + videoLabel(v)
	case a != "":
		return actionLabel(a)
	case v != "":
		return videoLabel(v)
	}
	return "every decided file"
}
