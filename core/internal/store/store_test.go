package store

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DonMikone/CloudWire/core/internal/msg"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "cloudwire.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// undoMigration7 removes the columns of migration 7, for tests that pretend an older schema.
const undoMigration7 = `ALTER TABLE offline_items DROP COLUMN full_listing_at;
ALTER TABLE sync_runs DROP COLUMN start_ms; ALTER TABLE sync_runs DROP COLUMN renames_ms;
ALTER TABLE sync_runs DROP COLUMN listing_ms; ALTER TABLE sync_runs DROP COLUMN transfer_ms;
ALTER TABLE sync_runs DROP COLUMN finish_ms;
`

func TestMigrationsAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloudwire.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.SchemaVersion(); v != len(migrations) {
		t.Fatalf("schema version %d, want %d", v, len(migrations))
	}
	var av int
	if err := s.DB().QueryRow(`PRAGMA auto_vacuum`).Scan(&av); err != nil || av != 2 {
		t.Fatalf("auto_vacuum = %d (%v), want 2 (incremental)", av, err)
	}
	if err := s.InsertConnection(Connection{ID: "a", Name: "Cloud", Kind: "remote", RcloneRemote: "cw-a", Provider: "webdav", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	c, err := s.ConnectionByName("CLOUD")
	if err != nil || c.ID != "a" {
		t.Fatalf("case-insensitive lookup after reopen: %+v %v", c, err)
	}
	err = s.InsertConnection(Connection{ID: "b", Name: "cloud", Kind: "remote", RcloneRemote: "cw-b", Provider: "webdav", CreatedAt: 1})
	if !IsUniqueViolation(err) {
		t.Fatalf("duplicate name must violate UNIQUE NOCASE, got %v", err)
	}
}

func TestMountFolderMigrationKeepsOldDefaultForExistingMounts(t *testing.T) {
	fresh := openTest(t)
	if st, _ := fresh.Settings(); st.MountFolder != "~/CloudWire/Mounts" {
		t.Fatalf("fresh install mount folder %q", st.MountFolder)
	}

	path := filepath.Join(t.TempDir(), "cloudwire.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertConnection(Connection{ID: "a", Name: "Cloud", Kind: "remote", RcloneRemote: "cw-a", Provider: "webdav", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertMount(Mount{ID: "m", ConnectionID: "a", MountPoint: "/x", VolumeName: "x", MountType: "nfsmount", CacheMaxGB: 1}); err != nil {
		t.Fatal(err)
	}
	// Pretend the database predates migration 3 (and so the later ones).
	if _, err := s.DB().Exec(undoMigration7 + `UPDATE schema_version SET version = 2;
ALTER TABLE activity DROP COLUMN code; ALTER TABLE activity DROP COLUMN params;
ALTER TABLE offline_items DROP COLUMN root_ino`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st, _ := s.Settings(); st.MountFolder != "~/CloudWire/Laufwerke" {
		t.Fatalf("existing install mount folder %q, want the previous default", st.MountFolder)
	}
}

func TestActivityCodesMigrationKeepsOldEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloudwire.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend the database predates migration 4 and holds an entry of that time.
	if _, err := s.DB().Exec(undoMigration7 + `ALTER TABLE activity DROP COLUMN code; ALTER TABLE activity DROP COLUMN params;
ALTER TABLE offline_items DROP COLUMN root_ino; UPDATE schema_version SET version = 3;
INSERT INTO activity(ts,level,category,message) VALUES (1,'info','mount','Mount "NC" removed')`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	failed := msg.New("sync.failed", "name", "Album", "detail", "directory not found")
	if _, err := s.AppendActivity("error", "sync", "of1", failed, nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.QueryActivity(ActivityFilter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("entries after upgrade: %+v %v", got, err)
	}
	if !reflect.DeepEqual(got[0].Text, failed) {
		t.Fatalf("new entry text %+v, want %+v", got[0].Text, failed)
	}
	if old := got[1].Text; !reflect.DeepEqual(old, msg.Text{Message: `Mount "NC" removed`}) {
		t.Fatalf("old entry must keep its message without a code: %+v", old)
	}
}

func TestOfflineItemUpgradeAndUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloudwire.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertConnection(Connection{ID: "a", Name: "Cloud", Kind: "remote", RcloneRemote: "cw-a", Provider: "webdav", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	// An item stored before migration 5 has no Storage Location inode yet.
	if _, err := s.DB().Exec(undoMigration7 + `ALTER TABLE offline_items DROP COLUMN root_ino; UPDATE schema_version SET version = 4;
INSERT INTO offline_items(id,connection_id,kind,remote_path,storage_path,excludes,created_at)
VALUES ('of1','a','folder','Musik','/Users/mike/CloudWire/Musik','[]',1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	it, err := s.OfflineItem("of1")
	if err != nil || it.RootIno != 0 {
		t.Fatalf("upgraded item %+v %v", it, err)
	}
	// A renamed cloud root and Storage Location are both stored.
	it.RemotePath, it.StoragePath, it.RootIno = "000 - Musik", "/Users/mike/CloudWire/000 - Musik", 1<<40+7
	if err := s.UpdateOfflineItem(it); err != nil {
		t.Fatal(err)
	}
	got, err := s.OfflineItem("of1")
	if err != nil || got.RemotePath != it.RemotePath || got.StoragePath != it.StoragePath || got.RootIno != it.RootIno {
		t.Fatalf("updated item %+v %v", got, err)
	}
}

func TestDAWAutosaveExcludesMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloudwire.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertConnection(Connection{ID: "a", Name: "Cloud", Kind: "remote", RcloneRemote: "cw-a", Provider: "webdav", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	// Items and a customised default list stored before migration 6; one item already has a pattern.
	if _, err := s.DB().Exec(undoMigration7 + `UPDATE schema_version SET version = 5;
INSERT INTO offline_items(id,connection_id,kind,remote_path,storage_path,excludes,created_at) VALUES
  ('of1','a','folder','Musik','/m','[".DS_Store","Stems/**"]',1),
  ('of2','a','folder','Cubase','/c','["Auto Saves/**"]',1),
  ('of3','a','folder','Leer','/l','[]',1);
INSERT INTO settings(key, value) VALUES ('defaultExcludes', '["._*","Bounces/**"]')`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	daw := []string{"*.logicx/Alternatives/*/Autosave/**", "*.band/Alternatives/*/Autosave/**", "Auto Saves/**"}
	check := func() {
		t.Helper()
		for id, want := range map[string][]string{
			"of1": append([]string{".DS_Store", "Stems/**"}, daw...),
			"of2": {"Auto Saves/**", daw[0], daw[1]},
			"of3": daw,
		} {
			if it, err := s.OfflineItem(id); err != nil || !reflect.DeepEqual(it.Excludes, want) {
				t.Fatalf("%s excludes %q %v, want %q", id, it.Excludes, err, want)
			}
		}
		if st, _ := s.Settings(); !reflect.DeepEqual(st.DefaultExcludes, append([]string{"._*", "Bounces/**"}, daw...)) {
			t.Fatalf("default excludes %q", st.DefaultExcludes)
		}
	}
	check()
	// Applying it again changes nothing.
	if _, err := s.DB().Exec(migrations[5]); err != nil {
		t.Fatal(err)
	}
	check()
	// A fresh install has no stored default list; the built-in one holds the patterns.
	if st, _ := openTest(t).Settings(); !reflect.DeepEqual(st.DefaultExcludes[len(st.DefaultExcludes)-3:], daw) {
		t.Fatalf("fresh default excludes %q", st.DefaultExcludes)
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	s := openTest(t)
	err := s.InsertMount(Mount{ID: "m", ConnectionID: "missing", MountPoint: "/x", VolumeName: "x", MountType: "nfsmount", CacheMaxGB: 1})
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected foreign key failure, got %v", err)
	}
}

func TestSettingsDefaultsAndMergePatch(t *testing.T) {
	s := openTest(t)
	st, err := s.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if st.QuietPeriodSeconds != 30 || st.Bandwidth.DownloadMiBps != 20 || !st.PauseRules.CPU.Enabled || st.Log.Level != "info" {
		t.Fatalf("defaults wrong: %+v", st)
	}
	if st.PauseRules.StudioMode.Enabled || st.PauseRules.StudioMode.Apps == nil {
		t.Fatalf("Studio Mode must default to off with no apps (first start turns it on with a DAW): %+v", st.PauseRules.StudioMode)
	}
	// An existing installation stored its whole pauseRules row at first start;
	// the changed default never turns its Studio Mode off.
	if _, err := s.DB().Exec(`INSERT INTO settings(key, value) VALUES ('pauseRules', '{"studioMode":{"enabled":true,"apps":["/Applications/Logic Pro.app"]}}')`); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Settings(); !st.PauseRules.StudioMode.Enabled || len(st.PauseRules.StudioMode.Apps) != 1 || !st.PauseRules.Battery.Enabled {
		t.Fatalf("stored Studio Mode lost: %+v", st.PauseRules)
	}
	st, err = s.UpdateSettings(map[string]any{"pauseRules": map[string]any{"cpu": map[string]any{"thresholdPercent": 85}}})
	if err != nil {
		t.Fatal(err)
	}
	if st.PauseRules.CPU.ThresholdPercent != 85 || !st.PauseRules.CPU.Enabled || !st.PauseRules.Battery.Enabled {
		t.Fatalf("merge patch must keep siblings: %+v", st.PauseRules)
	}
	st, _ = s.Settings()
	if st.PauseRules.CPU.ThresholdPercent != 85 {
		t.Fatal("setting not persisted")
	}
	if _, err := s.UpdateSettings(map[string]any{"defaultMountType": "fuse"}); err == nil {
		t.Fatal("invalid mount type accepted")
	}
	st, _ = s.UpdateSettings(map[string]any{"pauseRules": nil})
	if st.PauseRules.CPU.ThresholdPercent != 70 {
		t.Fatalf("null must reset to default, got %d", st.PauseRules.CPU.ThresholdPercent)
	}
}

func TestRunPhasesAndFullListing(t *testing.T) {
	s := openTest(t)
	_ = s.InsertConnection(Connection{ID: "c1", Name: "NC", Kind: "remote", RcloneRemote: "cw-c1", Provider: "local", CreatedAt: 1})
	for _, id := range []string{"x", "y"} {
		if err := s.InsertOfflineItem(OfflineItem{ID: id, ConnectionID: "c1", Kind: "folder", RemotePath: id, StoragePath: "/tmp/" + id, State: "idle", CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	run := func(item, kind, status string, phases *RunPhases, ms int64) int64 {
		t.Helper()
		id, err := s.StartRun(item, kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(SyncRun{ID: id, Status: status, Phases: phases}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE sync_runs SET started_at = finished_at - ? WHERE id=?`, ms, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	phasesOf := func(id int64) [5]sql.NullInt64 {
		t.Helper()
		var v [5]sql.NullInt64
		if err := s.DB().QueryRow(`SELECT start_ms,renames_ms,listing_ms,transfer_ms,finish_ms FROM sync_runs WHERE id=?`, id).
			Scan(&v[0], &v[1], &v[2], &v[3], &v[4]); err != nil {
			t.Fatal(err)
		}
		return v
	}
	withPhases := run("x", "bisync", "ok", &RunPhases{Start: 1, Renames: 2, Listing: 3, Transfer: 4, Finish: 5}, 5000)
	for i, v := range phasesOf(withPhases) {
		if !v.Valid || v.Int64 != int64(i+1) {
			t.Fatalf("phase %d stored as %+v", i, v)
		}
	}
	migration := run("y", "vault-migrate", "ok", nil, 1000)
	for i, v := range phasesOf(migration) {
		if v.Valid {
			t.Fatalf("run without phases stored phase %d: %+v", i, v)
		}
	}
	run("x", "bisync", "ok", nil, 7000)
	run("x", "bisync", "error", nil, 9000)
	run("y", "bisync", "error", nil, 3000)
	durations, err := s.LastRunDurations()
	if err != nil {
		t.Fatal(err)
	}
	if len(durations) != 1 || durations["x"] != 7000 {
		t.Fatalf("last ok bisync durations %v, want x=7000 only", durations)
	}

	if err := s.SetOfflineFullListing("x", 12345); err != nil {
		t.Fatal(err)
	}
	it, err := s.OfflineItem("x")
	if err != nil {
		t.Fatal(err)
	}
	it.State = "syncing"
	if err := s.UpdateOfflineItem(it); err != nil {
		t.Fatal(err)
	}
	listings, err := s.OfflineFullListings()
	if err != nil {
		t.Fatal(err)
	}
	if len(listings) != 1 || listings["x"] != 12345 {
		t.Fatalf("full listings %v, want x=12345 kept across an item update", listings)
	}
}

func TestFreeSpaceReserveRange(t *testing.T) {
	s := openTest(t)
	st, err := s.Settings()
	if err != nil || st.FreeSpaceReservePercent != 10 {
		t.Fatalf("default reserve %d, %v", st.FreeSpaceReservePercent, err)
	}
	for p, ok := range map[int]bool{-1: false, 0: true, 50: true, 51: false} {
		st.FreeSpaceReservePercent = p
		if err := st.Validate(); (err == nil) != ok {
			t.Errorf("reserve %d: %v", p, err)
		}
	}
}

func TestActivityFilters(t *testing.T) {
	s := openTest(t)
	mustAppend := func(level, cat, text string) {
		if _, err := s.AppendActivity(level, cat, "", msg.Text{Message: text}, map[string]any{"k": text}); err != nil {
			t.Fatal(err)
		}
	}
	mustAppend("info", "sync", "Synced Music")
	mustAppend("error", "mount", "Mount failed 50%_off")
	mustAppend("warn", "sync", "Mass delete")
	got, _ := s.QueryActivity(ActivityFilter{Levels: []string{"error", "warn"}})
	if len(got) != 2 || got[0].Message != "Mass delete" {
		t.Fatalf("level filter/newest first: %+v", got)
	}
	got, _ = s.QueryActivity(ActivityFilter{Categories: []string{"sync"}, Search: "music"})
	if len(got) != 1 || got[0].Message != "Synced Music" {
		t.Fatalf("category+search: %+v", got)
	}
	got, _ = s.QueryActivity(ActivityFilter{Search: "50%_"})
	if len(got) != 1 {
		t.Fatalf("LIKE wildcards must be escaped: %+v", got)
	}
	got, _ = s.QueryActivity(ActivityFilter{Search: "5_%"})
	if len(got) != 0 {
		t.Fatalf("escaped search matched literally-different text: %+v", got)
	}
	got, _ = s.QueryActivity(ActivityFilter{Limit: 1})
	if len(got) != 1 {
		t.Fatal("limit ignored")
	}
}

func TestPruneByAge(t *testing.T) {
	s := openTest(t)
	old := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	if _, err := s.DB().Exec(`INSERT INTO activity(ts,level,category,message) VALUES (?,?,?,?)`, old, "info", "core", "old"); err != nil {
		t.Fatal(err)
	}
	runID, _ := s.StartRun("item", "bisync")
	_ = s.FinishRun(SyncRun{ID: runID, Status: "ok"}, []SyncRunFile{{Action: "transferred", Path: "a"}})
	_, _ = s.DB().Exec(`UPDATE sync_runs SET started_at=? WHERE id=?`, old, runID)
	_, _ = s.AppendActivity("info", "core", "", msg.Text{Message: "new"}, nil)
	if err := s.Prune(30, 50); err != nil {
		t.Fatal(err)
	}
	got, _ := s.QueryActivity(ActivityFilter{})
	if len(got) != 1 || got[0].Message != "new" {
		t.Fatalf("age pruning: %+v", got)
	}
	var files int
	_ = s.DB().QueryRow(`SELECT count(*) FROM sync_run_files`).Scan(&files)
	if files != 0 {
		t.Fatal("run files must cascade with their run")
	}
}

func TestPruneBySize(t *testing.T) {
	s := openTest(t)
	big := strings.Repeat("x", 4096)
	tx, _ := s.DB().Begin()
	for i := range 1500 {
		if _, err := tx.Exec(`INSERT INTO activity(ts,level,category,message) VALUES (?,?,?,?)`, time.Now().UnixMilli()+int64(i), "info", "core", big); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	before, _ := s.Size()
	if before < 5<<20 {
		t.Fatalf("test data too small: %d", before)
	}
	if err := s.Prune(30, 2); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Size()
	if after > 2<<20 {
		t.Fatalf("size after prune %d > 2 MB", after)
	}
	// The newest entries survive.
	got, _ := s.QueryActivity(ActivityFilter{Limit: 1})
	var maxTS int64
	_ = s.DB().QueryRow(`SELECT max(ts) FROM activity`).Scan(&maxTS)
	if len(got) != 1 || got[0].TS != maxTS {
		t.Fatal("oldest entries must be deleted first")
	}
	var n int
	_ = s.DB().QueryRow(`SELECT count(*) FROM activity`).Scan(&n)
	if n == 0 {
		t.Fatal("size pruning deleted everything")
	}
	var free int
	_ = s.DB().QueryRow(`PRAGMA freelist_count`).Scan(&free)
	if free != 0 {
		t.Fatalf("incremental vacuum left %d free pages; the file never shrinks", free)
	}
}

func TestNewIDFormat(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := NewID()
		if len(id) != 12 || strings.ToLower(id) != id || strings.ContainsAny(id, "018=") {
			t.Fatalf("bad id %q", id)
		}
		if seen[id] {
			t.Fatal("duplicate id")
		}
		seen[id] = true
	}
}
