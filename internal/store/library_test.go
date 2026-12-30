package store

import (
	"context"
	"testing"
	"time"

	"github.com/mjnitz02/media-compressor/internal/decide"
)

// The two libraries here are the shape that matters: adjacent roots whose
// names are prefixes of one another, and filenames full of the underscores
// that would be wildcards under LIKE.
const (
	anime  = "/mnt/media_video/anime"
	animeX = "/mnt/media_video/anime_movies"
)

func libStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, context.Background()
}

// seed writes one file in every bucket the bar draws, under root.
func seed(t *testing.T, s *Store, ctx context.Context, root string) {
	t.Helper()
	at := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	mtime := at.Add(-72 * time.Hour)

	files := []struct {
		name string
		size int64
	}{
		{"needs_an_encode.mkv", 8 << 30},
		{"needs_a_remux.mkv", 2 << 30},
		{"left_alone.mkv", 4 << 30},
		{"under_the_floor.mkv", 1 << 30},
		{"no_video_at_all.mkv", 1 << 20},
		{"never_decided.mkv", 3 << 30},
		{"broken.mkv", 5 << 30},
	}
	seen := make([]Sighting, len(files))
	for i, f := range files {
		seen[i] = Sighting{Path: root + "/" + f.name, Size: f.size, ModTime: mtime}
	}
	if _, err := s.Observe(ctx, seen, at); err != nil {
		t.Fatal(err)
	}

	record := func(i int, d Decision) {
		t.Helper()
		d.DecidedAt = at
		if err := s.RecordDecision(ctx, seen[i].Path, seen[i].Size, mtime, d); err != nil {
			t.Fatal(err)
		}
	}
	record(0, Decision{Action: "encode", Video: "encode", TargetKbps: 4000})
	record(1, Decision{Action: "remux", Video: "copy",
		// Info first on purpose, so the notable marker has to be found on a
		// line other than the first.
		Notes: []decide.Note{
			{Level: decide.NoteInfo, Code: decide.NoteTagsUntrusted, Text: "kept every audio track"},
			{Level: decide.NoteNotable, Code: decide.NoteLastTrackKept, Text: "kept audio track 0"},
		}})
	record(2, Decision{Action: "none", Video: "copy"})
	record(3, Decision{Action: "none", Video: "skipped_floor", TargetKbps: 2410,
		Notes: []decide.Note{{Level: decide.NoteInfo, Code: decide.NoteTagsUntrusted,
			Text: "kept every audio track"}}})
	record(4, Decision{Action: "error", Video: ""})
	// files[5] stays undecided on purpose.
	record(6, Decision{Action: "encode", Video: "encode", TargetKbps: 5000})
	if err := s.RecordFailure(ctx, seen[6].Path, seen[6].Size, mtime, "ffmpeg failed", at); err != nil {
		t.Fatal(err)
	}
}

// TestSegmentsAccountForEveryFile is the property the stacked bar rests on.
// A bar whose segments do not sum to the total is a bar quietly hiding files,
// which is the exact failure the old flat tables had.
func TestSegmentsAccountForEveryFile(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)

	st, err := s.LibraryStats(ctx, []string{anime})
	if err != nil {
		t.Fatal(err)
	}
	sum := st.NeedsWork + st.LeftAlone + st.Declined + st.Failed + st.Unplannable + st.Undecided
	if sum != st.Total {
		t.Errorf("segments sum to %d but the library holds %d files:\n%+v", sum, st.Total, st)
	}
	if st.Total != 7 {
		t.Errorf("expected 7 files, got %d", st.Total)
	}
	if st.NeedsWork != 2 {
		t.Errorf("needs work: want 2 (an encode and a remux), got %d", st.NeedsWork)
	}
	if st.LeftAlone != 1 {
		t.Errorf("left alone: want 1, got %d", st.LeftAlone)
	}
	if st.Declined != 1 {
		t.Errorf("declined on the floor: want 1, got %d", st.Declined)
	}
	if st.Failed != 1 {
		t.Errorf("failed: want 1, got %d", st.Failed)
	}
	if st.Unplannable != 1 {
		t.Errorf("could not be planned: want 1, got %d", st.Unplannable)
	}
	if st.Undecided != 1 {
		t.Errorf("not yet decided: want 1, got %d", st.Undecided)
	}
	// The remux carries a notable note and an info one; it counts once, as
	// notable. The floor-declined file carries only info.
	if st.NotableNotes != 1 || st.InfoNotes != 1 {
		t.Errorf("notes: want 1 notable and 1 info, got %d and %d", st.NotableNotes, st.InfoNotes)
	}
}

// TestAnAdjacentLibraryIsNotCounted is the bug a LIKE prefix or a sloppy
// range would introduce: /mnt/media_video/anime must not swallow
// /mnt/media_video/anime_movies.
func TestAnAdjacentLibraryIsNotCounted(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	seed(t, s, ctx, animeX)

	st, err := s.LibraryStats(ctx, []string{anime})
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 7 {
		t.Errorf("anime should hold its own 7 files, got %d", st.Total)
	}

	all, err := s.LibraryStats(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 14 {
		t.Errorf("no roots means the whole table, so 14 files, got %d", all.Total)
	}
}

func TestAChipCountMatchesTheRowsItLists(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	st, err := s.LibraryStats(ctx, []string{anime})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		filter Filter
		count  int
	}{
		{FilterNeedsWork, st.NeedsWork},
		{FilterLeftAlone, st.LeftAlone},
		{FilterDeclined, st.FloorAll},
		{FilterFailed, st.Failed},
		{FilterNotable, st.NotableNotes},
		{FilterInfo, st.InfoNotes},
		{FilterAll, st.Total},
	} {
		page, err := s.FilesInLibrary(ctx, FileQuery{
			Roots: []string{anime}, Filter: tc.filter, Limit: 100,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.filter, err)
		}
		if len(page.Files) != tc.count {
			t.Errorf("chip %q says %d files but the list has %d",
				tc.filter, tc.count, len(page.Files))
		}
	}
}

// TestKeysetPagingWalksEveryRowOnce is the property that replaces the 250-row
// wall. Repeating or skipping a row at a page boundary is the classic keyset
// bug, so this walks the whole library two rows at a time and checks the
// result against one unpaged read.
func TestKeysetPagingWalksEveryRowOnce(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)

	for _, sort := range []Sort{SortPath, SortSize} {
		want, err := s.FilesInLibrary(ctx, FileQuery{
			Roots: []string{anime}, Filter: FilterAll, Sort: sort, Limit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		q := FileQuery{Roots: []string{anime}, Filter: FilterAll, Sort: sort, Limit: 2}
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatalf("%s: paging did not terminate", sort)
			}
			page, err := s.FilesInLibrary(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range page.Files {
				got = append(got, f.Path)
			}
			if !page.More {
				break
			}
			q.AfterPath, q.AfterSize = page.NextPath, page.NextSize
		}

		if len(got) != len(want.Files) {
			t.Fatalf("%s: paging produced %d rows, one read produced %d",
				sort, len(got), len(want.Files))
		}
		for i, f := range want.Files {
			if got[i] != f.Path {
				t.Errorf("%s: row %d is %s when paged and %s when not",
					sort, i, got[i], f.Path)
			}
		}
	}
}

func TestSizeSortIsBiggestFirst(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	page, err := s.FilesInLibrary(ctx, FileQuery{
		Roots: []string{anime}, Filter: FilterAll, Sort: SortSize, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(page.Files); i++ {
		if page.Files[i-1].Size < page.Files[i].Size {
			t.Fatalf("row %d (%d bytes) is smaller than row %d (%d bytes)",
				i-1, page.Files[i-1].Size, i, page.Files[i].Size)
		}
	}
}

// TestSearchTreatsUnderscoresAsLiteral is why escapeLike exists. Media
// filenames are full of underscores, and an unescaped one is LIKE's
// single-character wildcard.
func TestSearchTreatsUnderscoresAsLiteral(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)

	hit, err := s.FilesInLibrary(ctx, FileQuery{
		Roots: []string{anime}, Filter: FilterAll, Search: "under_the", Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hit.Files) != 1 {
		t.Fatalf("searching for under_the should find the one file, found %d", len(hit.Files))
	}

	miss, err := s.FilesInLibrary(ctx, FileQuery{
		Roots: []string{anime}, Filter: FilterAll, Search: "underXthe", Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(miss.Files) != 0 {
		t.Errorf("the underscore was treated as a wildcard: %d rows matched underXthe",
			len(miss.Files))
	}
}

func TestAnUnknownFilterFallsBackToTheDefault(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	page, err := s.FilesInLibrary(ctx, FileQuery{
		Roots: []string{anime}, Filter: Filter("../../etc/passwd"), Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != 2 {
		t.Errorf("a nonsense filter should show the needs-work default, got %d rows",
			len(page.Files))
	}
}

func TestFloorHistogramBandsTheDeclinedEncodes(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	bands, err := s.FloorHistogram(ctx, []string{anime}, 250)
	if err != nil {
		t.Fatal(err)
	}
	if len(bands) != 1 {
		t.Fatalf("one declined file means one band, got %d", len(bands))
	}
	// 2410 kbps falls in the 2250-2500 band.
	if bands[0].FromKbps != 2250 || bands[0].ToKbps != 2500 || bands[0].Count != 1 {
		t.Errorf("unexpected band: %+v", bands[0])
	}
}

func TestStatsOnAnEmptyLibraryAreZeroNotAnError(t *testing.T) {
	s, ctx := libStore(t)
	st, err := s.LibraryStats(ctx, []string{anime})
	if err != nil {
		t.Fatalf("an empty library should not error: %v", err)
	}
	if st.Total != 0 || st.Bytes != 0 {
		t.Errorf("expected an empty library, got %+v", st)
	}
}

func TestEverythingUnderASecondRootIsIncluded(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)
	seed(t, s, ctx, animeX)

	st, err := s.LibraryStats(ctx, []string{anime, animeX})
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 14 {
		t.Errorf("a library with two roots holds both, want 14, got %d", st.Total)
	}

	page, err := s.FilesInLibrary(ctx, FileQuery{
		Roots: []string{anime, animeX}, Filter: FilterNeedsWork, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != 4 {
		t.Errorf("two roots, two needs-work files each, want 4, got %d", len(page.Files))
	}
}

func TestWorkByLibrarySummarisesTheJobsTable(t *testing.T) {
	s, ctx := libStore(t)
	at := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

	id, err := s.StartJob(ctx, JobStart{
		Path: anime + "/a.mkv", Library: "anime", Action: "encode",
		SizeBefore: 10 << 30, StartedAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, id, JobFinish{
		FinishedAt: at.Add(time.Minute), SizeAfter: 6 << 30,
	}); err != nil {
		t.Fatal(err)
	}

	work, err := s.WorkByLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := work["anime"]
	if got.Done != 1 || got.Failed != 0 {
		t.Errorf("want one done and none failed, got %+v", got)
	}
	if got.BytesSaved != 4<<30 {
		t.Errorf("want 4 GiB reclaimed, got %d", got.BytesSaved)
	}
	if !got.LastFinished.Equal(at.Add(time.Minute)) {
		t.Errorf("last finished: want %s, got %s", at.Add(time.Minute), got.LastFinished)
	}
}

func TestFileByPathAndItsJobs(t *testing.T) {
	s, ctx := libStore(t)
	seed(t, s, ctx, anime)

	path := anime + "/needs_an_encode.mkv"
	f, ok, err := s.FileByPath(ctx, path)
	if err != nil || !ok {
		t.Fatalf("looking up %s: ok=%v err=%v", path, ok, err)
	}
	if f.Decision.Action != "encode" {
		t.Errorf("want the cached encode decision, got %q", f.Decision.Action)
	}

	if _, _, err := s.FileByPath(ctx, anime+"/not-here.mkv"); err != nil {
		t.Errorf("a missing path is not an error: %v", err)
	}
	if _, ok, _ := s.FileByPath(ctx, anime+"/not-here.mkv"); ok {
		t.Error("a missing path reported as found")
	}

	id, err := s.StartJob(ctx, JobStart{Path: path, Library: "anime", StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, id, JobFinish{FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.JobsForPath(ctx, path, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Errorf("want the one job that touched this file, got %d", len(jobs))
	}
}
