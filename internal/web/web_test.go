package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mjnitz02/media-compressor/internal/config"
	"github.com/mjnitz02/media-compressor/internal/daemon"
	"github.com/mjnitz02/media-compressor/internal/decide"
	"github.com/mjnitz02/media-compressor/internal/encode"
	"github.com/mjnitz02/media-compressor/internal/queue"
	"github.com/mjnitz02/media-compressor/internal/store"
)

var now = time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

// fakeEngine stands in for the daemon. The web package only ever asks it two
// questions, which is the point of the interface being this small.
type fakeEngine struct {
	activity  daemon.Activity
	triggered int
	accept    bool
}

func (f *fakeEngine) Activity() daemon.Activity { return f.activity }
func (f *fakeEngine) Trigger() bool {
	f.triggered++
	return f.accept
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// populate writes one of everything the pages have to render: a file already
// as the profile wants it, one whose encode was declined on the floor, one
// with work outstanding, one held back after a failure, one carrying a safety
// note, and both outcomes of a job.
func populate(t *testing.T, db *store.Store) {
	t.Helper()
	ctx := context.Background()
	mtime := now.Add(-72 * time.Hour)

	paths := []string{
		"/mnt/media/movies/Already HEVC.mkv",
		"/mnt/media/movies/Under The Floor.mkv",
		"/mnt/media/movies/Needs An Encode.mkv",
		"/mnt/media/movies/Broken.mkv",
		"/mnt/media/movies/Only One Audio Track.mkv",
	}
	seen := make([]store.Sighting, len(paths))
	for i, p := range paths {
		seen[i] = store.Sighting{Path: p, Size: int64(i+1) << 30, ModTime: mtime}
	}
	// Twice, so the files are settled and the queue page can say "ready".
	if _, err := db.Observe(ctx, seen, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Observe(ctx, seen, now); err != nil {
		t.Fatal(err)
	}

	decisions := []struct {
		path string
		size int64
		d    store.Decision
	}{
		{paths[0], 1 << 30, store.Decision{Action: decide.ActionNone, Video: decide.VideoCopy,
			SourceKbps: 2100}},
		{paths[1], 2 << 30, store.Decision{Action: decide.ActionNone, Video: decide.VideoSkippedFloor,
			Reason: "target 1470 kbps is below floor 3000 kbps", SourceKbps: 2940, TargetKbps: 1470}},
		{paths[2], 3 << 30, store.Decision{Action: decide.ActionEncode, Video: decide.VideoEncode,
			SourceKbps: 8412, TargetKbps: 4206}},
		{paths[4], 5 << 30, store.Decision{Action: decide.ActionRemux, Video: decide.VideoCopy,
			Notes: []decide.Note{
				{Level: decide.NoteInfo, Code: decide.NoteTagsUntrusted,
					Text: "kept every audio track: no track is in eng/jpn"},
				{Level: decide.NoteNotable, Code: decide.NoteLastTrackKept,
					Text: `kept audio track 0 (aac, language "chi") even though it matches no keep rule: dropping it would leave the file with no audio`},
			}}},
	}
	for _, d := range decisions {
		d.d.Profile, d.d.Fingerprint, d.d.DecidedAt = "standard", "abc123", now
		if err := db.RecordDecision(ctx, d.path, d.size, mtime, d.d); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.RecordFailure(ctx, paths[3], 4<<30, mtime,
		"the re-encode was larger than the source, so it was rejected", now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}

	done, err := db.StartJob(ctx, store.JobStart{Path: "/mnt/media/movies/Finished.mkv",
		Library: "movies", Profile: "standard", Action: decide.ActionEncode,
		SizeBefore: 10 << 30, StartedAt: now.Add(-3 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(ctx, done, store.JobFinish{FinishedAt: now.Add(-time.Hour),
		Elapsed: 2 * time.Hour, SizeAfter: 6 << 30,
		Notes: []decide.Note{
			{Level: decide.NoteWarning, Code: encode.NoteOwnerChown,
				Text: "could not set owner 99:100 on the replacement: operation not permitted"},
			{Level: decide.NoteInfo, Code: encode.NoteHardlinks,
				Text: "the original had 2 hard links, so the old data stays on disk"},
		}}); err != nil {
		t.Fatal(err)
	}

	failed, err := db.StartJob(ctx, store.JobStart{Path: "/mnt/media/movies/Went Wrong.mkv",
		Library: "movies", Action: decide.ActionRemux,
		SizeBefore: 2 << 30, StartedAt: now.Add(-20 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(ctx, failed, store.JobFinish{FinishedAt: now.Add(-19 * time.Minute),
		Err:        errors.New("ffmpeg exited 1"),
		FFmpegTail: "Invalid data found when processing input"}); err != nil {
		t.Fatal(err)
	}
}

func testConfig() *config.Config {
	return &config.Config{
		Libraries: []config.Library{{
			Name: "movies", ProfileName: "standard",
			Paths:   []string{"/mnt/media/movies"},
			Profile: decide.Profile{Name: "standard", Container: decide.ContainerMKV},
		}},
		Scanner: config.Scanner{MinAgeSeconds: 900, IntervalMinutes: 180},
	}
}

func newServer(t *testing.T, db *store.Store, engine Engine) *Server {
	t.Helper()
	s, err := New(Options{
		Store: db, Config: testConfig(), Engine: engine,
		Version: "test", Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d\n%s", path, rec.Code, rec.Body.String())
	}
	return rec
}

func mustContain(t *testing.T, body, want, why string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("%s: page does not mention %q", why, want)
	}
}

func TestEveryPageRenders(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, &fakeEngine{accept: true})

	for _, tc := range []struct{ path, want, why string }{
		{"/", "By library", "Now breaks the estate down by library"},
		{"/libraries", "movies", "the configured library is named"},
		{"/library/movies", "needs work", "the library page leads with its chips"},
		{"/library/movies", "Needs An Encode.mkv", "the default chip lists what needs work"},
		{"/file?path=/mnt/media/movies/Under+The+Floor.mkv", "below floor 3000 kbps",
			"the file page quotes the reason verbatim"},
		{"/library/movies", "8412 kbps", "the table shows the bitrate arithmetic"},
		{"/library/movies?state=notable", "Only One Audio Track.mkv", "the notable chip lists the noted file"},
		{"/library/movies?state=failed", "Broken.mkv", "the failed chip lists the held-back file"},
		{"/history", "Finished.mkv", "completed work is in the history"},
		{"/history", "Invalid data found", "the ffmpeg tail is kept for failures"},
	} {
		body := get(t, s, tc.path).Body.String()
		mustContain(t, body, tc.want, tc.path+": "+tc.why)
	}
}

// Now answers "what is happening, and does anything need me", and nothing
// else. The four tables that used to be here each moved to the level they
// belong at, and this pins that they have gone -- a landing page with four
// tables on it is a table of tables.
func TestNowShowsTheEstateAndNotFourTables(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	body := get(t, newServer(t, db, nil), "/").Body.String()

	mustContain(t, body, "4.0 GiB", "what it has actually reclaimed is on the front page")
	mustContain(t, body, "5 files", "the estate total is stated")
	mustContain(t, body, "/library/movies", "each library links to its own page")

	for _, gone := range []struct{ text, was string }{
		{"Container", "the config dump"},
		{"What it decided", "the decision rollup"},
		{"Recent work", "the recent-jobs table"},
		{"Recent passes", "the recent-passes table"},
	} {
		if strings.Contains(body, gone.text) {
			t.Errorf("%s is still on the landing page", gone.was)
		}
	}
}

// The needs-you line carries only genuinely actionable things, and is absent
// when there are none. A conservative decision is not actionable however many
// files it covers; a failed encode is, because the source may be damaged.
func TestNowAsksForAttentionOnlyWhenSomethingIsWrong(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	mustContain(t, get(t, newServer(t, db, nil), "/").Body.String(),
		"the source may be damaged", "the one failed file is surfaced")

	clean := newStore(t)
	ctx := context.Background()
	mtime := now.Add(-72 * time.Hour)
	path := "/mnt/media/movies/Fine.mkv"
	if _, err := clean.Observe(ctx, []store.Sighting{{Path: path, Size: 1 << 30, ModTime: mtime}}, now); err != nil {
		t.Fatal(err)
	}
	if err := clean.RecordDecision(ctx, path, 1<<30, mtime, store.Decision{
		Fingerprint: "x", DecidedAt: now,
		Action: decide.ActionNone, Video: decide.VideoCopy}); err != nil {
		t.Fatal(err)
	}
	if body := get(t, newServer(t, clean, nil), "/").Body.String(); strings.Contains(body, "needsyou") {
		t.Error("with nothing wrong the page still asked for attention")
	}
}

// A failed file's line lands on its library's failed chip, which lists
// exactly those files. It used to point at an estate-wide page that is gone.
func TestAFailureLinksToItsLibrarysFailedChip(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	body := get(t, newServer(t, db, nil), "/").Body.String()

	mustContain(t, body, "in movies failed", "the failure names its library")
	mustContain(t, body, `href="/library/movies?state=failed"`, "and links to that library's failed chip")
}

// A wrong PUID/PGID raises the same warning on every replacement. That is one
// line with a count and the newest example, never one row per file.
func TestOwnershipWarningsAreOneLinePerCause(t *testing.T) {
	db := newStore(t)
	ctx := context.Background()
	for i, name := range []string{"A.mkv", "B.mkv", "C.mkv"} {
		path := "/mnt/media/movies/" + name
		id, err := db.StartJob(ctx, store.JobStart{Path: path, Library: "movies",
			StartedAt: now.Add(-time.Duration(3-i) * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.FinishJob(ctx, id, store.JobFinish{FinishedAt: now, Notes: []decide.Note{{
			Level: decide.NoteWarning, Code: encode.NoteOwnerChown,
			Text: "could not set owner 99:100 on the replacement of " + name}}}); err != nil {
			t.Fatal(err)
		}
	}

	body := get(t, newServer(t, db, nil), "/").Body.String()
	mustContain(t, body, "<strong>3 files</strong> replaced in the last week could not be given their original owner",
		"three warnings with one cause are one line with a count")
	mustContain(t, body, "PUID/PGID", "the line says where to look")
	mustContain(t, body, "replacement of C.mkv", "the newest note is quoted verbatim as the example")
	if n := strings.Count(body, "could not set owner"); n != 1 {
		t.Errorf("the warning text appears %d times; grouped, it should appear once", n)
	}
}

// Fixing the cause has to make the line go away. The jobs table keeps
// everything, so the window is what does that.
func TestAWarningFromLastMonthIsNotOnTheFrontPage(t *testing.T) {
	db := newStore(t)
	ctx := context.Background()
	id, err := db.StartJob(ctx, store.JobStart{Path: "/mnt/media/movies/Old.mkv",
		Library: "movies", StartedAt: now.Add(-30 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(ctx, id, store.JobFinish{FinishedAt: now, Notes: []decide.Note{{
		Level: decide.NoteWarning, Code: encode.NoteOwnerChown, Text: "could not set owner"}}}); err != nil {
		t.Fatal(err)
	}
	if body := get(t, newServer(t, db, nil), "/").Body.String(); strings.Contains(body, "original owner") {
		t.Error("a month-old warning is still asking for attention")
	}
}

// Info notes are the overwhelming majority and want no action. They belong on
// the file page and behind a chip, and nowhere that is read proactively.
func TestInfoNotesStayOutOfTheWay(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, nil)

	// The file with a notable and an info note counts once, as notable.
	lib := get(t, s, "/library/movies").Body.String()
	mustContain(t, lib, "notable", "the notable chip is on the library page")
	mustContain(t, lib, "info notes", "and so is the info chip")
	if strings.Contains(get(t, s, "/library/movies?state=info").Body.String(), "Only One Audio Track.mkv") {
		t.Error("a file with a notable note was listed under info as well")
	}

	file := get(t, s, "/file?path=%2Fmnt%2Fmedia%2Fmovies%2FOnly+One+Audio+Track.mkv").Body.String()
	mustContain(t, file, `class="note info"`, "the file page shows the info note, marked as info")
	mustContain(t, file, `class="note notable"`, "and the notable one, marked as notable")

	// History shows the warning on a finished job but not the info note
	// beside it; the file page for that job shows both.
	history := get(t, s, "/history").Body.String()
	mustContain(t, history, "could not set owner", "a warning on a job is shown in the history")
	if strings.Contains(history, "hard links") {
		t.Error("the history table showed an info note")
	}
	finished := get(t, s, "/file?path=%2Fmnt%2Fmedia%2Fmovies%2FFinished.mkv").Body.String()
	mustContain(t, finished, "hard links", "the file page shows info notes on its jobs")
}

// The four estate-wide pages the chips replaced are gone, not hidden.
func TestThePagesTheChipsReplacedAreGone(t *testing.T) {
	s := newServer(t, newStore(t), nil)
	for _, path := range []string{"/queue", "/skipped", "/notes", "/blocked"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, rec.Code)
		}
	}
}

// The chips default to needs-work, which is the whole scale fix: the
// thousands-of-rows buckets are one click away and are never rendered by
// accident.
func TestTheLibraryPageDefaultsToWhatNeedsWork(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, nil)

	body := get(t, s, "/library/movies").Body.String()
	mustContain(t, body, "Needs An Encode.mkv", "the needs-work file is listed by default")
	for _, elsewhere := range []string{"Already HEVC.mkv", "Under The Floor.mkv"} {
		if strings.Contains(body, elsewhere) {
			t.Errorf("the default view listed %s, which does not need work", elsewhere)
		}
	}

	alone := get(t, s, "/library/movies?state=left-alone").Body.String()
	mustContain(t, alone, "Already HEVC.mkv", "the left-alone chip lists the left-alone file")
	if strings.Contains(alone, "Needs An Encode.mkv") {
		t.Error("the left-alone chip listed a file that needs work")
	}
}

// The chip counts are exact and come from the aggregate; the rows are paged.
// That combination is what lets the page name a number it is not rendering.
func TestChipCountsComeFromTheAggregateNotTheRows(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	body := get(t, newServer(t, db, nil), "/library/movies?state=declined").Body.String()

	mustContain(t, body, "declined on the floor", "the chip is labelled")
	mustContain(t, body, "Under The Floor.mkv", "the declined file is listed")
	mustContain(t, body, "How far under the floor", "the histogram is the answer, not a list")
	mustContain(t, body, "1250–1500 kbps", "the declined file is banded by its target bitrate")
}

// A library name that is not configured is a 404, not a page about some other
// library's files.
func TestAnUnknownLibraryIsNotFound(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, nil)

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/library/not-a-library", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("want 404 for an unconfigured library, got %d", rec.Code)
	}
}

// The file page is the view that did not exist before: everything about one
// path, in one place, instead of spread over four pages.
func TestTheFilePageGathersEverythingAboutOnePath(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, nil)

	body := get(t, s, "/file?path=%2Fmnt%2Fmedia%2Fmovies%2FBroken.mkv").Body.String()
	mustContain(t, body, "larger than the source", "the failure and its verbatim error are here")
	mustContain(t, body, "Try again", "the retry button is on the file page")
	mustContain(t, body, "movies", "the file says which library it belongs to")

	// A path the store has forgotten is the normal state after a successful
	// replace, and its job history is all that is left of it.
	gone := get(t, s, "/file?path=%2Fmnt%2Fmedia%2Fmovies%2FFinished.mkv").Body.String()
	mustContain(t, gone, "knows nothing about this path", "a forgotten path says so")
	mustContain(t, gone, "Finished.mkv", "its job history survives")

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/file", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("want 400 with no path, got %d", rec.Code)
	}
}

// Paging is a sentinel row that replaces itself with the next batch and a
// fresh sentinel. This pins that the fragment is table rows and nothing else,
// because anything wrapping them would not swap into a tbody.
func TestTheSentinelFragmentIsTableRowsOnly(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	body := get(t, newServer(t, db, nil),
		"/partials/files?library=movies&state=all").Body.String()

	if strings.Contains(body, "<table") || strings.Contains(body, "<html") {
		t.Error("the row fragment is wrapped in markup that cannot swap into a tbody")
	}
	mustContain(t, body, "<tr>", "the fragment is rows")
}

// All of the table's state lives in the URL, so the page is bookmarkable and
// the back button works.
func TestTheTableStateIsInTheURL(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	body := get(t, newServer(t, db, nil), "/library/movies?state=all&sort=size").Body.String()

	mustContain(t, body, "state=all", "the chip links carry the current state")
	mustContain(t, body, "sort=size", "the order is in the links too")

	// Biggest first: the 5 GiB file must precede the 1 GiB one.
	big := strings.Index(body, "Only One Audio Track.mkv")
	small := strings.Index(body, "Already HEVC.mkv")
	if big < 0 || small < 0 || big > small {
		t.Errorf("sort=size did not put the biggest file first (%d vs %d)", big, small)
	}
}

// Every page must work against a database nothing has been written to yet,
// because that is what the operator sees first.
func TestPagesSurviveAnEmptyDatabase(t *testing.T) {
	s := newServer(t, newStore(t), nil)
	for _, path := range []string{"/", "/libraries", "/library/movies", "/history",
		"/file?path=%2Fmnt%2Fmedia%2Fmovies%2FNothing.mkv"} {
		body := get(t, s, path).Body.String()
		if strings.Contains(body, "<no value>") {
			t.Errorf("%s rendered a missing value", path)
		}
	}
	mustContain(t, get(t, s, "/").Body.String(), "Nothing has been scanned yet",
		"an empty database says so plainly")
}

func TestRunningWorkIsShownWithItsProgress(t *testing.T) {
	db := newStore(t)
	engine := &fakeEngine{activity: daemon.Activity{
		Phase:       daemon.PhaseWorking,
		Target:      "library movies (profile standard, container mkv)",
		PassStarted: now.Add(-10 * time.Minute),
		Considered:  1204,
		Queued:      8,
		Running: []daemon.Running{{
			Path: "/mnt/media/movies/Blade Runner.mkv", Kind: queue.KindEncode,
			Started:  now.Add(-9 * time.Minute),
			Progress: encode.Progress{Fraction: 0.42, Speed: 1.8},
		}},
	}}

	body := get(t, newServer(t, db, engine), "/partials/activity").Body.String()
	mustContain(t, body, "Blade Runner.mkv", "the running file is named")
	mustContain(t, body, `value="42"`, "progress is shown as a proportion")
	mustContain(t, body, "1.8x", "the encoding speed is shown")
	mustContain(t, body, "1204 files considered", "the pass's own counts are shown")
}

func TestAnIdleDaemonSaysWhenItWillLookAgain(t *testing.T) {
	engine := &fakeEngine{activity: daemon.Activity{
		Phase: daemon.PhaseIdle, NextPass: now.Add(90 * time.Minute)}}
	body := get(t, newServer(t, newStore(t), engine), "/partials/activity").Body.String()

	mustContain(t, body, "idle", "an idle daemon says so")
	mustContain(t, body, "in 1h 30m", "and says when the next pass is due")
}

func post(t *testing.T, s *Server, path, body, origin string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	return rec
}

func TestTheButtonAsksTheDaemonForAPass(t *testing.T) {
	engine := &fakeEngine{accept: true}
	rec := post(t, newServer(t, newStore(t), engine), "/pass", "", "http://example.com")

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /pass: %d\n%s", rec.Code, rec.Body.String())
	}
	if engine.triggered != 1 {
		t.Fatalf("the daemon was asked %d times, want once", engine.triggered)
	}
	mustContain(t, rec.Body.String(), "Starting a pass now", "the answer says what happened")
}

func TestTriggeringWhileBusyIsHonestAboutIt(t *testing.T) {
	engine := &fakeEngine{accept: true, activity: daemon.Activity{Phase: daemon.PhaseWorking}}
	rec := post(t, newServer(t, newStore(t), engine), "/pass", "", "")
	mustContain(t, rec.Body.String(), "already running", "it says the pass will follow the current one")
}

func TestWithNothingRunningThereIsNoPassToStart(t *testing.T) {
	rec := post(t, newServer(t, newStore(t), nil), "/pass", "", "")
	if rec.Code != http.StatusConflict {
		t.Errorf("POST /pass with no engine: %d, want 409", rec.Code)
	}
	mustContain(t, rec.Body.String(), "Nothing is running here", "and says so")
}

// There is no login on this UI, as there was none on the stack it replaces.
// That is a decision about a LAN service, not a licence for any page on the
// internet to start an encode in the operator's browser.
func TestACrossOriginPostIsRefused(t *testing.T) {
	engine := &fakeEngine{accept: true}
	rec := post(t, newServer(t, newStore(t), engine), "/pass", "", "http://elsewhere.invalid")

	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST: %d, want 403", rec.Code)
	}
	if engine.triggered != 0 {
		t.Error("a cross-origin POST reached the daemon")
	}
}

func TestRetryClearsTheBackoffOnOneFile(t *testing.T) {
	db := newStore(t)
	populate(t, db)
	s := newServer(t, db, nil)

	blocked, err := db.BlockedFiles(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocked) != 1 {
		t.Fatalf("expected one blocked file, got %d", len(blocked))
	}

	rec := post(t, s, "/retry", "path="+blocked[0].Path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /retry: %d\n%s", rec.Code, rec.Body.String())
	}
	mustContain(t, rec.Body.String(), "will be tried again", "the row says what happened")

	after, err := db.BlockedFiles(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Errorf("the file is still held back: %+v", after[0])
	}
}

func TestRetryNeedsAPath(t *testing.T) {
	rec := post(t, newServer(t, newStore(t), nil), "/retry", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /retry with no path: %d, want 400", rec.Code)
	}
}

// `serve` points the UI at a database whose daemon is somewhere else. It must
// say that rather than showing an idle daemon that is not there.
func TestWithoutAnEngineThePageSaysNothingIsRunningHere(t *testing.T) {
	body := get(t, newServer(t, newStore(t), nil), "/").Body.String()
	mustContain(t, body, "not running here", "a read-only view says what it is")
	if strings.Contains(body, "Run a pass now") {
		t.Error("offered a button that cannot do anything")
	}
}

func TestStaticAssetsAreServedFromTheBinary(t *testing.T) {
	s := newServer(t, newStore(t), nil)
	for _, path := range []string{"/static/app.css", "/static/htmx.min.js"} {
		if body := get(t, s, path).Body.Len(); body == 0 {
			t.Errorf("%s came back empty", path)
		}
	}
}

func TestHealthzAnswersWithoutTouchingTheDatabase(t *testing.T) {
	mustContain(t, get(t, newServer(t, newStore(t), nil), "/healthz").Body.String(), "ok",
		"the container's health check has something to ask")
}
