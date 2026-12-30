package store

import (
	"context"
	"testing"
	"time"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// A note's level and code have to survive the trip through the TEXT column,
// including a text that would otherwise break the line format.
func TestNotesRoundTripWithTheirLevelAndCode(t *testing.T) {
	in := []decide.Note{
		{Level: decide.NoteInfo, Code: decide.NoteTagsUntrusted, Text: "kept every audio track"},
		{Level: decide.NoteWarning, Code: "owner.chown", Text: "could not set owner 99:100:\toperation not permitted"},
		{Level: decide.NoteNotable, Code: decide.NoteLastTrackKept, Text: "kept track 0\nacross two lines"},
	}
	out := splitNotes(joinNotes(in))
	if len(out) != len(in) {
		t.Fatalf("got %d notes back from %d: %+v", len(out), len(in), out)
	}
	// A tab inside the text is kept; a newline is flattened, because it
	// would otherwise come back as two notes.
	want := in
	want[2].Text = "kept track 0 across two lines"
	for i := range want {
		if out[i] != want[i] {
			t.Errorf("note %d: got %+v, want %+v", i, out[i], want[i])
		}
	}
}

// Rows written before notes had levels hold plain sentences. They read back
// as info with no code: that is right for nearly all of them, and guessing a
// level from the sentence is the drift levels exist to prevent.
func TestANoteFromBeforeLevelsReadsBackAsInfo(t *testing.T) {
	out := splitNotes("kept every audio track: no track is in eng\nthe original had 2 hard links")
	if len(out) != 2 {
		t.Fatalf("got %+v", out)
	}
	for _, n := range out {
		if n.Level != decide.NoteInfo || n.Code != "" {
			t.Errorf("legacy line read as %s/%q, want info with no code", n.Level, n.Code)
		}
	}
	if out[0].Text != "kept every audio track: no track is in eng" {
		t.Errorf("legacy text changed: %q", out[0].Text)
	}
}

// finishedJob records one completed job with the given notes.
func finishedJob(t *testing.T, s *Store, path string, started time.Time, notes ...decide.Note) {
	t.Helper()
	ctx := context.Background()
	id, err := s.StartJob(ctx, JobStart{Path: path, Library: "movies", StartedAt: started})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, id, JobFinish{FinishedAt: started.Add(time.Hour), Notes: notes}); err != nil {
		t.Fatal(err)
	}
}

func chown(path string) decide.Note {
	return decide.Note{Level: decide.NoteWarning, Code: "owner.chown",
		Text: "could not set owner 99:100 on the replacement: " + path}
}

// A wrong PUID/PGID raises the same warning on every replacement. That is one
// problem, and it has to come back as one group with a count -- not as N rows,
// and not counting a file twice because it was retried.
func TestWarningsAreGroupedByCauseAndCountedByFile(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	finishedJob(t, s, "/m/a.mkv", t0.Add(-3*hour), chown("a"))
	finishedJob(t, s, "/m/b.mkv", t0.Add(-2*hour), chown("b"))
	// The same file again, after a retry: still one file.
	finishedJob(t, s, "/m/b.mkv", t0.Add(-1*hour), chown("b again"))
	finishedJob(t, s, "/m/c.mkv", t0.Add(-1*hour), decide.Note{Level: decide.NoteWarning,
		Code: "owner.mode", Text: "could not set permissions"})
	// Info and notable notes are not warnings, however many there are.
	finishedJob(t, s, "/m/d.mkv", t0.Add(-1*hour),
		decide.Note{Level: decide.NoteInfo, Code: "replace.hardlinks", Text: "2 hard links"},
		decide.Note{Level: decide.NoteNotable, Code: decide.NoteLastTrackKept, Text: "kept track 0"})
	finishedJob(t, s, "/m/quiet.mkv", t0.Add(-1*hour))

	groups, err := s.RecentWarnings(ctx, t0.Add(-24*hour))
	if err != nil {
		t.Fatalf("RecentWarnings: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want owner.chown and owner.mode: %+v", len(groups), groups)
	}

	g := groups[0]
	if g.Code != "owner.chown" || g.Files != 2 {
		t.Errorf("first group = %s with %d files, want owner.chown with 2 (b retried counts once)", g.Code, g.Files)
	}
	// The example is the newest one: its text is the explanation, and its
	// path is somewhere to start.
	if g.ExamplePath != "/m/b.mkv" || g.Example != chown("b again").Text {
		t.Errorf("example = %q at %s, want the newest", g.Example, g.ExamplePath)
	}
	if !g.LatestAt.Equal(t0.Add(-1 * hour)) {
		t.Errorf("latest = %v, want %v", g.LatestAt, t0.Add(-1*hour))
	}
	if groups[1].Code != "owner.mode" || groups[1].Files != 1 {
		t.Errorf("second group = %+v", groups[1])
	}
}

// The jobs table keeps everything forever, so without a window a PUID that
// was wrong for one afternoon would be reported for good. Fixing the cause
// has to make the line go away.
func TestAWarningOlderThanTheWindowIsNotReported(t *testing.T) {
	s := open(t)
	finishedJob(t, s, "/m/old.mkv", t0.Add(-30*24*hour), chown("old"))

	groups, err := s.RecentWarnings(context.Background(), t0.Add(-7*24*hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 0 {
		t.Errorf("a month-old warning was reported against a week's window: %+v", groups)
	}
}
