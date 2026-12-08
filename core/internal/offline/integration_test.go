package offline

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fslog "github.com/rclone/rclone/fs/log"

	"github.com/DonMikone/CloudWire/core/internal/paths"
	"github.com/DonMikone/CloudWire/core/internal/rcl"
	"github.com/DonMikone/CloudWire/core/internal/store"
	sv "github.com/DonMikone/CloudWire/core/internal/supervisor"
	"github.com/DonMikone/CloudWire/core/internal/worker"
)

var (
	logMu    sync.Mutex
	logLines []sv.LogLine
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cw-offline")
	if err != nil {
		panic(err)
	}
	if err := rcl.Init(filepath.Join(dir, "rclone.conf"), "test-pass", rcl.Options{JSONLog: true, CacheDir: filepath.Join(dir, "cache")}); err != nil {
		panic(err)
	}
	if _, err := rcl.Call("config/create", map[string]any{"name": "loc", "type": "local", "parameters": map[string]any{}}); err != nil {
		panic(err)
	}
	// The worker runs rclone at INFO; copies and deletes are logged at that level.
	if _, err := rcl.Call("options/set", map[string]any{"main": map[string]any{"LogLevel": "INFO"}}); err != nil {
		panic(err)
	}
	// Capture rclone's JSON log lines like the supervisor does from worker stderr.
	fslog.Handler.AddOutput(true, func(_ slog.Level, text string) {
		for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
			var l sv.LogLine
			if json.Unmarshal([]byte(line), &l) == nil {
				l.Raw = line
				logMu.Lock()
				logLines = append(logLines, l)
				logMu.Unlock()
			}
		}
	})
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type pair struct {
	t     *testing.T
	local string
	cloud string
	p     paths.Paths
	item  store.OfflineItem
}

func newPair(t *testing.T, kind string, files ...string) *pair {
	t.Helper()
	root := t.TempDir()
	pr := &pair{t: t, local: filepath.Join(root, "local"), cloud: filepath.Join(root, "cloud"), p: paths.ForHome(root)}
	for _, d := range []string{pr.local, pr.cloud} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pr.item = store.OfflineItem{ID: "it" + fmt.Sprint(time.Now().UnixNano()), Kind: kind, RemotePath: pr.cloud, Files: files,
		StoragePath: pr.local, Excludes: store.DefaultSettings().DefaultExcludes, NeedsResync: true}
	return pr
}

func write(t *testing.T, p, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// sync runs bisync in-process with exactly the params the worker would use.
// The listing cache is on: the local remote reports no folder ETags, so it
// never reuses a folder, but every scenario runs through the recording path.
func (pr *pair) sync(force bool) error {
	pr.t.Helper()
	if err := WriteFilters(pr.p, pr.item); err != nil {
		pr.t.Fatal(err)
	}
	if err := os.MkdirAll(pr.p.BisyncWorkdir(pr.item.ID), 0o700); err != nil {
		pr.t.Fatal(err)
	}
	logMu.Lock()
	logLines = nil
	logMu.Unlock()
	_, err := rcl.Call("sync/bisync", BisyncParams(pr.item, "loc", pr.p, "Konflikt", force, ListingCacheUse, 0))
	if err == nil {
		pr.item.NeedsResync = false
	}
	return err
}

func classified(label string) map[string]string {
	logMu.Lock()
	defer logMu.Unlock()
	out := map[string]string{}
	for _, l := range logLines {
		if a := ClassifyLog(l, label); a != "" && out[l.Object] != "conflict" {
			out[l.Object] = a
		}
	}
	return out
}

// sawTransferStart reports whether the last sync logged the line that ends
// bisync's listing phase.
func sawTransferStart() bool {
	logMu.Lock()
	defer logMu.Unlock()
	return slices.ContainsFunc(logLines, transferStarted)
}

func TestBisyncInitialResyncAndConflict(t *testing.T) {
	pr := newPair(t, "folder")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	write(t, filepath.Join(pr.local, "a.txt"), "local a", base)
	write(t, filepath.Join(pr.cloud, "b.txt"), "cloud b", base)
	write(t, filepath.Join(pr.cloud, "Song.wav"), "v0", base)
	write(t, filepath.Join(pr.local, ".DS_Store"), "junk", base)
	if err := pr.sync(false); err != nil {
		t.Fatalf("initial resync: %v", err)
	}
	for _, d := range []string{pr.local, pr.cloud} {
		for _, n := range []string{"a.txt", "b.txt", "Song.wav"} {
			if _, err := os.Stat(filepath.Join(d, n)); err != nil {
				t.Fatalf("initial resync must copy both ways: %s missing in %s", n, d)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(pr.cloud, ".DS_Store")); err == nil {
		t.Fatal("excluded .DS_Store uploaded")
	}
	if !sawTransferStart() {
		t.Fatal("resync's transfer start not recognised in the log")
	}
	if got := classified("Konflikt"); got["b.txt"] != "transferred" || got["a.txt"] != "transferred" {
		t.Fatalf("log classification of initial copies: %v", got)
	}

	// Change the same file on both sides.
	write(t, filepath.Join(pr.local, "Song.wav"), "local edit", base.Add(10*time.Second))
	write(t, filepath.Join(pr.cloud, "Song.wav"), "cloud edit!!", base.Add(20*time.Second))
	if err := pr.sync(false); err != nil {
		t.Fatalf("conflict run: %v", err)
	}
	re := regexp.MustCompile(`^Song\.Konflikt \d{4}-\d{2}-\d{2} \d{4}\.wav$`)
	for _, d := range []string{pr.local, pr.cloud} {
		if got := read(t, filepath.Join(d, "Song.wav")); got != "local edit" {
			t.Fatalf("%s/Song.wav = %q; the local version must keep the name", d, got)
		}
		var conflict string
		for _, n := range names(t, d) {
			if re.MatchString(n) {
				conflict = n
			}
		}
		if conflict == "" {
			t.Fatalf("no conflict copy in %s: %v", d, names(t, d))
		}
		if got := read(t, filepath.Join(d, conflict)); got != "cloud edit!!" {
			t.Fatalf("conflict copy holds %q, want the cloud version", got)
		}
	}
	if !sawTransferStart() {
		t.Fatal("bisync's transfer start not recognised in the log")
	}
	got := classified("Konflikt")
	found := false
	for obj, a := range got {
		if a == "conflict" && re.MatchString(filepath.Base(obj)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("conflict not recognised in the log: %v", got)
	}
}

func TestBisyncMassDeleteGuard(t *testing.T) {
	pr := newPair(t, "folder")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := range 10 {
		write(t, filepath.Join(pr.local, fmt.Sprintf("f%02d.wav", i)), "x", base)
	}
	if err := pr.sync(false); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if err := os.Remove(filepath.Join(pr.local, fmt.Sprintf("f%02d.wav", i))); err != nil {
			t.Fatal(err)
		}
	}
	err := pr.sync(false)
	if err == nil || !worker.IsMassDelete(err.Error()) {
		t.Fatalf("deleting 6 of 10 must trip the Mass-Delete Guard, got %v", err)
	}
	if n := len(names(t, pr.cloud)); n != 10 {
		t.Fatalf("cloud must keep all 10 files after the guard stopped, has %d", n)
	}
	// "Nicht löschen – Dateien wiederherstellen": resync (newer) restores them locally.
	pr.item.NeedsResync = true
	if err := pr.sync(false); err != nil {
		t.Fatal(err)
	}
	if n := len(names(t, pr.local)); n != 10 {
		t.Fatalf("restore must bring back the deleted files, local has %d", n)
	}
}

func TestBisyncFilesItemSyncsOnlyListedFiles(t *testing.T) {
	pr := newPair(t, "files", "Keep [1].wav")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	write(t, filepath.Join(pr.cloud, "Keep [1].wav"), "keep", base)
	write(t, filepath.Join(pr.cloud, "Other.wav"), "other", base)
	write(t, filepath.Join(pr.cloud, "Sub", "Deep.wav"), "deep", base)
	write(t, filepath.Join(pr.local, "Private.txt"), "mine", base)
	if err := pr.sync(false); err != nil {
		t.Fatal(err)
	}
	got := names(t, pr.local)
	slices.Sort(got)
	if !slices.Equal(got, []string{"Keep [1].wav", "Private.txt"}) {
		t.Fatalf("local files %v", got)
	}
	if _, err := os.Stat(filepath.Join(pr.cloud, "Private.txt")); err == nil {
		t.Fatal("an unlisted local file was uploaded")
	}
}

// allFiles lists the regular files below dir, relative and sorted.
func allFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func TestBisyncNestedSelectionMirrorsTree(t *testing.T) {
	pr := newPair(t, "files", "Meine Daten/123/B", "Meine Daten/123/C")
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, f := range []string{"Meine Daten/123/A/a.txt", "Meine Daten/123/B/b.txt", "Meine Daten/123/C/c.txt",
		"Meine Daten/123/readme.txt", "Meine Daten/other.txt"} {
		write(t, filepath.Join(pr.cloud, f), f, base)
	}
	if err := pr.sync(false); err != nil {
		t.Fatal(err)
	}
	if got := allFiles(t, pr.local); !slices.Equal(got, []string{"Meine Daten/123/B/b.txt", "Meine Daten/123/C/c.txt"}) {
		t.Fatalf("local files %v", got)
	}
	if _, err := os.Stat(filepath.Join(pr.local, "Meine Daten/123/A")); err == nil {
		t.Fatal("an unselected folder was created locally")
	}
	// A checked folder includes later additions; parents stay structure only.
	write(t, filepath.Join(pr.cloud, "Meine Daten/123/B/New/n.txt"), "new", base)
	write(t, filepath.Join(pr.local, "Meine Daten/123/local.txt"), "mine", base)
	if err := pr.sync(false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(pr.local, "Meine Daten/123/B/New/n.txt")); got != "new" {
		t.Fatalf("new cloud file %q", got)
	}
	if _, err := os.Stat(filepath.Join(pr.cloud, "Meine Daten/123/local.txt")); err == nil {
		t.Fatal("a local file in a structure-only parent was uploaded")
	}
}

// Issue #1: macOS stores umlauts as NFD, Nextcloud as NFC. Two bisync
// defects turned a lost-listings situation into permanent failure:
// (A) --recover compared the backup listings byte by byte while the
// AliasMap was still empty and failed with "out of sync" on every run;
// (B) a resync that hit the same names aborted on "hash is missing"
// ("Unable to rollback during --resync"). With the patched fork under
// core/third_party/rclone, --recover heals the lost listings itself and
// the resync fallback stays as the second line of defense.
func TestRecoverAfterNormalizationMismatch(t *testing.T) {
	pr := newPair(t, "folder")
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	write(t, filepath.Join(pr.local, "Ho\u0308hner/Stell d'r vu\u0308r +Strophe/a.mp3"), "song", base)
	write(t, filepath.Join(pr.cloud, "H\u00f6hner/Stell d'r v\u00fcr +Strophe/a.mp3"), "song", base)
	for i := range 2 { // resync, then a normal run
		if err := pr.sync(false); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	// rclone renames the listings to *-err after a critical error.
	lists, err := filepath.Glob(filepath.Join(pr.p.BisyncWorkdir(pr.item.ID), "*.path[12].lst"))
	if err != nil || len(lists) != 2 {
		t.Fatalf("listings %v %v", lists, err)
	}
	for _, l := range lists {
		if err := os.Remove(l); err != nil {
			t.Fatal(err)
		}
	}
	// Patch A: --recover validates the backup listings across the
	// normalization twins and heals without a resync.
	if err := pr.sync(false); err != nil {
		t.Fatalf("--recover must heal the normalization mismatch: %v", err)
	}
	if lostListingsInLog() {
		t.Fatal("--recover fell back to a resync although the backups validate")
	}
	pr.item.NeedsResync = true
	for i := range 2 { // the engine's resync, then a normal run
		if err := pr.sync(false); err != nil {
			t.Fatalf("after resync, run %d: %v", i, err)
		}
	}
	if got := allFiles(t, pr.local); len(got) != 1 {
		t.Fatalf("local files %v", got)
	}
}

// A directory new on both sides whose names differ only in Unicode
// normalization (macOS NFD locally, NFC in the cloud) made applyDeltas look
// the Path2 listing up by the Path1 name, get nil and panic ("panic received:
// runtime error: invalid memory address or nil pointer dereference"), every
// run. Patch 3 in core/third_party/rclone looks each side up under its own name.
func TestNormalizationTwinDirsNewOnBothSides(t *testing.T) {
	pr := newPair(t, "folder")
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	write(t, filepath.Join(pr.local, "a.txt"), "a", base)
	if err := pr.sync(false); err != nil {
		t.Fatalf("initial resync: %v", err)
	}
	nfd, nfc := "Daten fu\u0308r Barbosi", "Daten f\u00fcr Barbosi"
	write(t, filepath.Join(pr.local, nfd, "v.wav"), "vox", base)
	write(t, filepath.Join(pr.cloud, nfc, "v.wav"), "vox", base)
	if err := pr.sync(false); err != nil {
		t.Fatalf("twin directories new on both sides: %v", err)
	}
	// Each listing carries the directory under its own side's name, so the
	// next run no longer sees it as new.
	for side, name := range map[string]string{"path1": nfd, "path2": nfc} {
		lists, err := filepath.Glob(filepath.Join(pr.p.BisyncWorkdir(pr.item.ID), "*."+side+".lst"))
		if err != nil || len(lists) != 1 {
			t.Fatalf("%s listing %v %v", side, lists, err)
		}
		if got := read(t, lists[0]); !strings.Contains(got, fmt.Sprintf("%q\n", name)) {
			t.Fatalf("%s listing lacks directory %q:\n%s", side, name, got)
		}
	}
	if err := pr.sync(false); err != nil {
		t.Fatalf("run after the twin directories: %v", err)
	}
	dirs := 0
	for _, n := range names(t, pr.local) {
		if strings.HasPrefix(n, "Daten") {
			dirs++
		}
	}
	if dirs != 1 {
		t.Fatalf("local entries %v; want exactly one Daten… directory", names(t, pr.local))
	}
}

func lostListingsInLog() bool {
	logMu.Lock()
	defer logMu.Unlock()
	return slices.ContainsFunc(logLines, func(l sv.LogLine) bool { return lostListings(l.Msg) })
}
