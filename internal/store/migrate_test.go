package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// The database on the Unraid box was written by a build at schema 1. This
// builds one of those by hand -- the schema 1 text, including the index
// schema 2 drops -- and checks that opening it upgrades in place rather than
// failing or losing the rows that are already in it.
func TestUpgradingASchema1Database(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE INDEX files_action ON files(action)"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO files
		(path, size, mtime_ns, first_seen, last_seen, unchanged_since, sightings,
		 decided_at, action, video)
		VALUES ('/mnt/media_video/anime/keep_me.mkv', 1024, 1, 1, 1, 1, 2, 1, 'none', 'copy')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("opening a schema 1 database: %v", err)
	}
	defer s.Close()

	var have int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&have); err != nil {
		t.Fatal(err)
	}
	if have != schemaVersion {
		t.Errorf("user_version is %d after opening, want %d", have, schemaVersion)
	}

	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM files").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("the existing row did not survive the upgrade: %d rows", n)
	}

	idx := map[string]bool{}
	rows, err := s.db.Query("SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'files'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		idx[name] = true
	}
	if !idx["files_action_video"] {
		t.Error("the composite index was not created")
	}
	if idx["files_action"] {
		t.Error("the index the composite replaces was not dropped")
	}

	// And the new queries work against the upgraded database.
	st, err := s.LibraryStats(t.Context(), []string{"/mnt/media_video/anime"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 1 || st.LeftAlone != 1 {
		t.Errorf("stats against the upgraded database: %+v", st)
	}
}

// Opening twice must be a no-op the second time.
func TestOpeningAnUpgradedDatabaseAgainChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "twice.db")
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("open %d: %v", i+1, err)
		}
		s.Close()
	}
}
