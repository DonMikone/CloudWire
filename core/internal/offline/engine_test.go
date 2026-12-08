package offline

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/cmd/bisync"
	"github.com/rclone/rclone/fs/config/obscure"

	"github.com/DonMikone/CloudWire/core/internal/activity"
	"github.com/DonMikone/CloudWire/core/internal/paths"
	"github.com/DonMikone/CloudWire/core/internal/pauserules"
	"github.com/DonMikone/CloudWire/core/internal/platform"
	"github.com/DonMikone/CloudWire/core/internal/rcl"
	"github.com/DonMikone/CloudWire/core/internal/store"
	sv "github.com/DonMikone/CloudWire/core/internal/supervisor"
)

type fakePub struct{}

func (fakePub) Publish(string, any) {}

type fakeNotify struct {
	mu    sync.Mutex
	kinds []string
}

func (f *fakeNotify) Notify(kind string, _ any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds = append(f.kinds, kind)
}

type fakeConns struct{}

func (fakeConns) Get(id string) (store.Connection, error) {
	return store.Connection{ID: id, Name: "NC", Kind: "remote", RcloneRemote: "cw-" + id, Provider: "local"}, nil
}
func (fakeConns) Config(store.Connection) (map[string]string, error) { return map[string]string{}, nil }

type fakeVaults map[string]bool

func (f fakeVaults) IsLocked(id string) bool { return f[id] }

type fakeProbes struct {
	mu      sync.Mutex
	battery bool
	exes    []string
}

func (f *fakeProbes) RunningExecutables() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exes, nil
}
func (f *fakeProbes) setExes(exes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exes = exes
}
func (f *fakeProbes) BundleID(string) string { return "" }
func (f *fakeProbes) OnBattery() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.battery
}
func (f *fakeProbes) setBattery(b bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.battery = b
}
func (f *fakeProbes) LowPowerMode() bool                { return false }
func (f *fakeProbes) Network() (bool, bool, bool)       { return false, false, true }
func (f *fakeProbes) CPUTicks() (uint64, uint64, error) { return 0, 0, nil }

type fakeJob struct {
	job     sv.Job
	h       sv.Handlers
	done    chan struct{}
	mu      sync.Mutex
	out     sv.Msg
	stopped bool
	grace   time.Duration
	stopOut sv.Msg // outcome after Stop; zero = "stopped"
	sent    []sv.Command
}

func (j *fakeJob) Done() <-chan struct{} { return j.done }
func (j *fakeJob) Outcome() sv.Msg {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.out
}
func (j *fakeJob) Stop(grace time.Duration) {
	j.mu.Lock()
	j.stopped, j.grace = true, grace
	j.out = sv.Msg{Type: "result", Status: sv.StatusStopped}
	if j.stopOut.Status != "" {
		j.out = j.stopOut
	}
	j.mu.Unlock()
	j.finish()
}
func (j *fakeJob) Send(c sv.Command) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.sent = append(j.sent, c)
	return nil
}
func (j *fakeJob) finish() {
	select {
	case <-j.done:
	default:
		close(j.done)
	}
}
func (j *fakeJob) complete(status, errText string) {
	j.mu.Lock()
	j.out = sv.Msg{Type: "result", Status: status, Error: errText}
	j.mu.Unlock()
	j.finish()
}

type harness struct {
	t      *testing.T
	e      *Engine
	st     *store.Store
	probes *fakeProbes
	notify *fakeNotify
	mu     sync.Mutex
	jobs   []*fakeJob
	now    time.Time
	dir    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	_ = st.InsertConnection(store.Connection{ID: "c1", Name: "NC", Kind: "remote", RcloneRemote: "cw-c1", Provider: "local", CreatedAt: 1})
	_, _ = st.UpdateSettings(map[string]any{"conflictLabel": "Konflikt"})
	h := &harness{t: t, st: st, probes: &fakeProbes{}, notify: &fakeNotify{}, dir: dir, now: time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)}
	pub := fakePub{}
	e := New(st, activity.New(st, pub), h.notify, pub, paths.ForHome(dir), "pass", nil)
	e.Conns = fakeConns{}
	e.Vaults = fakeVaults{"vault-conn": true}
	e.Eval = &pauserules.Evaluator{Probes: h.probes, Settings: func() store.Settings { s, _ := st.Settings(); return s }}
	e.Now = func() time.Time { return h.now }
	e.Run = func(job sv.Job, hs sv.Handlers) (Job, error) {
		j := &fakeJob{job: job, h: hs, done: make(chan struct{})}
		h.mu.Lock()
		h.jobs = append(h.jobs, j)
		h.mu.Unlock()
		return j, nil
	}
	h.e = e
	return h
}

func (h *harness) addItem(id string) store.OfflineItem {
	h.t.Helper()
	ts := int64(1)
	it := store.OfflineItem{ID: id, ConnectionID: "c1", Kind: "folder", RemotePath: id, StoragePath: filepath.Join(h.dir, "store", id),
		Excludes: store.DefaultSettings().DefaultExcludes, State: StateIdle, LastSyncAt: &ts, CreatedAt: 1}
	if err := h.st.InsertOfflineItem(it); err != nil {
		h.t.Fatal(err)
	}
	if err := mkdir(it.StoragePath); err != nil {
		h.t.Fatal(err)
	}
	h.e.mu.Lock()
	h.e.itemRT(id)
	h.e.mu.Unlock()
	return it
}

func (h *harness) step() { h.e.step(h.now) }

func (h *harness) started() []*fakeJob {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*fakeJob{}, h.jobs...)
}

// waitIdle waits until the engine processed a finished job.
func (h *harness) waitIdle() {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		h.e.mu.Lock()
		busy := h.e.cur != nil
		h.e.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("job did not finish")
}

func (h *harness) state(id string) store.OfflineItem {
	it, err := h.st.OfflineItem(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return it
}

func TestQuietPeriodRestartsOnEachChange(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	t0 := h.now
	h.e.localChange("a", "Song.wav", t0)
	h.step()
	h.now = t0.Add(15 * time.Second)
	h.e.localChange("a", "Song.wav", h.now)
	h.now = t0.Add(30 * time.Second)
	h.step()
	if n := len(h.started()); n != 0 {
		t.Fatalf("sync started %d jobs before the quiet period after the last change ended", n)
	}
	h.now = t0.Add(44 * time.Second)
	h.step()
	if len(h.started()) != 0 {
		t.Fatal("started one second early")
	}
	h.now = t0.Add(45 * time.Second)
	h.step()
	jobs := h.started()
	if len(jobs) != 1 || jobs[0].job.Type != sv.JobBisync || jobs[0].job.ID != "a" || !jobs[0].job.Background {
		t.Fatalf("expected one background bisync job for a at t0+45s, got %+v", jobs)
	}
	// Excluded names never trigger a sync.
	h.e.localChange("a", ".DS_Store", h.now)
	if h.e.rt["a"].pendingPaths[filepath.Join(h.dir, "store", "a", ".DS_Store")] {
		t.Fatal("excluded change recorded")
	}
}

func TestPauseRuleBlocksAndSyncNowBypasses(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.probes.setBattery(true)
	h.e.rt["a"].due = h.now
	h.step()
	if len(h.started()) != 0 {
		t.Fatal("job started although a Pause Rule is active")
	}
	if it := h.state("a"); it.State != StatePaused || it.LastError != pauserules.RuleBattery {
		t.Fatalf("item must be paused by battery rule: %+v", it)
	}
	if err := h.e.SyncNow("a"); err != nil {
		t.Fatal(err)
	}
	h.step()
	jobs := h.started()
	if len(jobs) != 1 {
		t.Fatalf("Jetzt synchronisieren must ignore Pause Rules, got %d jobs", len(jobs))
	}
	if jobs[0].job.BwLimit != "5M:20M" || !jobs[0].job.Background {
		t.Fatalf("syncNow keeps background priority and bandwidth limit: %+v", jobs[0].job)
	}
}

func TestRunningJobStopsWhenRuleActivates(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	jobs := h.started()
	if len(jobs) != 1 {
		t.Fatal("job not started")
	}
	h.probes.setBattery(true)
	h.now = h.now.Add(10 * time.Second)
	h.step()
	h.waitIdle()
	jobs[0].mu.Lock()
	stopped := jobs[0].stopped
	jobs[0].mu.Unlock()
	if !stopped {
		t.Fatal("running job not stopped by the Pause Rule")
	}
	if it := h.state("a"); it.State != StatePaused {
		t.Fatalf("item state %s, want paused", it.State)
	}
	h.probes.setBattery(false)
	h.now = h.now.Add(30 * time.Second)
	h.step()
	if len(h.started()) != 2 {
		t.Fatal("paused job must resume when the rule ends")
	}
}

func TestFIFOOneJobAtATime(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.e.rt["b"].due = h.now.Add(-time.Second)
	h.step()
	h.e.rt["a"].due = h.now
	h.step()
	jobs := h.started()
	if len(jobs) != 1 || jobs[0].job.ID != "b" {
		t.Fatalf("expected only b running, got %d jobs", len(jobs))
	}
	jobs[0].complete(sv.StatusOK, "")
	h.waitIdle()
	h.step()
	jobs = h.started()
	if len(jobs) != 2 || jobs[1].job.ID != "a" {
		t.Fatalf("a must run after b finished, got %d jobs", len(jobs))
	}
	if it := h.state("b"); it.State != StateIdle || it.LastSyncAt == nil || it.NeedsResync {
		t.Fatalf("b after ok run: %+v", it)
	}
}

// listingCacheOf returns the listingCache param a bisync job was started with.
func listingCacheOf(t *testing.T, j *fakeJob) any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(j.job.Bisync, &p); err != nil {
		t.Fatal(err)
	}
	return p["listingCache"]
}

// stopState reports whether a job was stopped and with which grace.
func stopState(j *fakeJob) (bool, time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stopped, j.grace
}

// dueMaintenance makes the items due for a Maintenance Run now.
func (h *harness) dueMaintenance(ids ...string) {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	for _, id := range ids {
		h.e.rt[id].dueMaintenance(h.now)
	}
}

// lastJob returns the latest started job and checks it belongs to id.
func (h *harness) lastJob(id string, n int) *fakeJob {
	h.t.Helper()
	jobs := h.started()
	if len(jobs) != n || jobs[n-1].job.ID != id {
		ids := []string{}
		for _, j := range jobs {
			ids = append(ids, j.job.ID)
		}
		h.t.Fatalf("want %d jobs, the last for %s; got %v", n, id, ids)
	}
	return jobs[n-1]
}

// changeA changes a file of a and lets its Quiet Period pass: a Change Run of a waits.
func (h *harness) changeA() {
	h.e.localChange("a", "x.wav", h.now)
	h.now = h.now.Add(h.e.settleTime())
	h.step()
}

func TestChangeRunPreemptsMaintenanceRun(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.e.mu.Lock()
	h.e.rt["b"].remote = &remoteWatch{kind: remoteETag}
	h.e.mu.Unlock()
	h.dueMaintenance("b")
	h.step()
	b := h.lastJob("b", 1)
	if got := listingCacheOf(t, b); got != ListingCacheRefresh {
		t.Fatalf("first run of b: listingCache %v", got)
	}
	h.changeA()
	h.waitIdle()
	if stopped, grace := stopState(b); !stopped || grace != stopGrace {
		t.Fatalf("Maintenance Run of b not stopped cleanly for a's Change Run: stopped %v grace %v", stopped, grace)
	}
	h.step()
	h.lastJob("a", 2).complete(sv.StatusOK, "")
	h.waitIdle()
	h.step()
	// The stopped run still lists the cloud completely: only a success renews the cache.
	if got := listingCacheOf(t, h.lastJob("b", 3)); got != ListingCacheRefresh {
		t.Fatalf("b after preemption: listingCache %v, want refresh", got)
	}
}

func TestMaintenanceRunPreemptedAtMostTwice(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.dueMaintenance("b")
	h.step()
	n := 1
	b := h.lastJob("b", n)
	for range maxPreemptions {
		h.changeA()
		h.waitIdle()
		if stopped, _ := stopState(b); !stopped {
			t.Fatal("Maintenance Run not stopped for a Change Run")
		}
		h.step()
		n++
		h.lastJob("a", n).complete(sv.StatusOK, "")
		h.waitIdle()
		h.step()
		n++
		b = h.lastJob("b", n)
	}
	h.changeA()
	h.e.mu.Lock()
	stopping := h.e.cur == nil || h.e.cur.stopping
	h.e.mu.Unlock()
	if stopping {
		t.Fatal("Maintenance Run stopped a third time")
	}
	b.complete(sv.StatusOK, "")
	h.waitIdle()
	h.e.mu.Lock()
	preempted := h.e.rt["b"].preempted
	h.e.mu.Unlock()
	if preempted != 0 {
		t.Fatalf("preempted %d after a successful run, want 0", preempted)
	}
	h.step()
	h.lastJob("a", n+1)
}

func TestMaintenanceRunsShortestFirst(t *testing.T) {
	h := newHarness(t)
	for _, id := range []string{"a", "b", "c"} {
		h.addItem(id)
	}
	h.e.mu.Lock()
	h.e.rt["a"].lastDuration = 4 * time.Minute
	h.e.rt["b"].lastDuration = 40 * time.Second
	h.e.mu.Unlock()
	h.dueMaintenance("a", "b", "c")
	h.step()
	for i, id := range []string{"c", "b", "a"} {
		h.lastJob(id, i+1).complete(sv.StatusOK, "")
		h.waitIdle()
		h.step()
	}
	// A Change Run goes before a shorter Maintenance Run.
	h.e.mu.Lock()
	h.e.rt["c"].dueMaintenance(h.now)
	h.e.rt["a"].dueChange(h.now)
	h.e.mu.Unlock()
	h.step()
	h.lastJob("a", 4)
}

func TestFailedMaintenanceRetriesAsMaintenance(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.dueMaintenance("b")
	h.step()
	h.lastJob("b", 1).complete(sv.StatusError, "boom")
	h.waitIdle()
	h.e.mu.Lock()
	h.now = h.e.rt["b"].retryAt
	h.e.mu.Unlock()
	h.step()
	b := h.lastJob("b", 2)
	h.e.mu.Lock()
	maintenance := h.e.cur != nil && h.e.cur.q.maintenance
	h.e.mu.Unlock()
	if !maintenance {
		t.Fatal("retry of a Maintenance Run must stay a Maintenance Run")
	}
	h.changeA()
	h.waitIdle()
	if stopped, _ := stopState(b); !stopped {
		t.Fatal("retried Maintenance Run not stopped for a Change Run")
	}
	h.step()
	h.lastJob("a", 3)
}

// curMaintenance reports whether a run is going and whether it is a Maintenance Run.
func (h *harness) curMaintenance() (running, maintenance bool) {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if h.e.cur == nil || h.e.cur.stopping {
		return false, false
	}
	return true, h.e.cur.q.maintenance
}

func TestSyncNowMakesQueuedMaintenanceRunAChangeRun(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.dueMaintenance("a", "b")
	h.step()
	first := h.started()[0]
	other := "b"
	if first.job.ID == "b" {
		other = "a"
	}
	if err := h.e.SyncNow(other); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.waitIdle()
	if stopped, _ := stopState(first); !stopped {
		t.Fatal("Sync Now of a queued item must stop the running Maintenance Run")
	}
	h.step()
	h.lastJob(other, 2)
	if running, maintenance := h.curMaintenance(); !running || maintenance {
		t.Fatalf("Sync Now runs as a Change Run: running %v maintenance %v", running, maintenance)
	}
}

func TestMaintenanceRunWithChangeDueIsNotPreempted(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.dueMaintenance("b")
	h.step()
	h.lastJob("b", 1)
	// A cloud change of b during its run: b runs again right after.
	h.e.mu.Lock()
	h.e.rt["b"].dueChange(h.now)
	h.e.mu.Unlock()
	h.changeA()
	if running, _ := h.curMaintenance(); !running {
		t.Fatal("a run of an item with a Change Run due was stopped; it would restart ahead of a")
	}
}

func TestPendingChangeRetryStaysChangeRun(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.e.mu.Lock()
	h.e.rt["b"].dueChange(h.now)
	h.e.mu.Unlock()
	h.step()
	h.lastJob("b", 1).complete(sv.StatusError, "boom")
	h.waitIdle()
	// Before the retry a Maintenance Run of b starts and is stopped for a.
	h.dueMaintenance("b")
	h.step()
	h.lastJob("b", 2)
	h.changeA()
	h.waitIdle()
	h.step()
	h.lastJob("a", 3).complete(sv.StatusOK, "")
	h.waitIdle()
	h.e.mu.Lock()
	h.now = h.e.rt["b"].retryAt
	h.e.mu.Unlock()
	h.step()
	h.lastJob("b", 4)
	if running, maintenance := h.curMaintenance(); !running || maintenance {
		t.Fatalf("retry of a failed Change Run: running %v maintenance %v", running, maintenance)
	}
}

func TestCoreStartFullListingFollowsPersistedTime(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	if err := h.st.SetOfflineFullListing("a", h.now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := h.st.SetOfflineFullListing("b", h.now.Add(-7*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	items, err := h.st.OfflineItems()
	if err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	h.e.startItemsLocked(items, h.now)
	h.e.rt["a"].remote = &remoteWatch{kind: remoteETag}
	h.e.rt["b"].remote = &remoteWatch{kind: remoteETag}
	h.e.mu.Unlock()
	want := map[string]any{"a": ListingCacheUse, "b": ListingCacheRefresh}
	for n := 1; n <= 2; n++ {
		h.step()
		jobs := h.started()
		if len(jobs) != n {
			t.Fatalf("%d jobs, want %d", len(jobs), n)
		}
		j := jobs[n-1]
		if got := listingCacheOf(t, j); got != want[j.job.ID] {
			t.Fatalf("%s at Core start: listingCache %v, want %v", j.job.ID, got, want[j.job.ID])
		}
		j.complete(sv.StatusOK, "")
		h.waitIdle()
	}
	got, err := h.st.OfflineFullListings()
	if err != nil {
		t.Fatal(err)
	}
	if got["b"] != h.now.UnixMilli() || got["a"] != h.now.Add(-time.Hour).UnixMilli() {
		t.Fatalf("full listing times %v", got)
	}
}

func TestRunPhasesAreTimedAndPublished(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.mu.Lock()
	h.e.rt["a"].dueChange(h.now)
	h.e.mu.Unlock()
	h.step()
	j := h.lastJob("a", 1)
	phase := func(want string) {
		t.Helper()
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		if p := h.e.rt["a"].progress; p == nil || p.Phase != want {
			t.Fatalf("progress %+v, want phase %s", p, want)
		}
	}
	phase(sv.PhaseStarting)
	h.now = h.now.Add(3 * time.Second)
	j.h.OnMsg(sv.Msg{Type: "phase", Phase: sv.PhaseListing})
	phase(sv.PhaseListing)
	h.now = h.now.Add(5 * time.Second)
	j.h.OnLog(sv.LogLine{Level: "info", Msg: "Applying changes"})
	phase(sv.PhaseTransferring)
	j.h.OnMsg(sv.Msg{Type: "phase", Phase: sv.PhaseListing})
	phase(sv.PhaseTransferring)
	h.now = h.now.Add(7 * time.Second)
	j.h.OnMsg(sv.Msg{Type: "phase", Phase: sv.PhaseFinishing})
	phase(sv.PhaseFinishing)
	h.now = h.now.Add(2 * time.Second)
	j.complete(sv.StatusOK, "")
	h.waitIdle()
	runs, err := h.st.Runs("a", 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v %v", runs, err)
	}
	var got store.RunPhases
	if err := h.st.DB().QueryRow(`SELECT start_ms,renames_ms,listing_ms,transfer_ms,finish_ms FROM sync_runs WHERE id=?`, runs[0].ID).
		Scan(&got.Start, &got.Renames, &got.Listing, &got.Transfer, &got.Finish); err != nil {
		t.Fatal(err)
	}
	if want := (store.RunPhases{Start: 3000, Listing: 5000, Transfer: 7000, Finish: 2000}); got != want {
		t.Fatalf("phases %+v, want %+v", got, want)
	}
}

func TestMassDeleteConfirmFlow(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	// rclone logs the abort reason before the job fails.
	h.started()[0].h.OnLog(sv.LogLine{Level: "error", Object: "Safety abort",
		Msg: `too many deletes (>50%, 5 of 9) on Path2 "cw-c1:a/". Run with --force if desired.`})
	h.started()[0].complete(sv.StatusMassDelete, "too many deletes")
	h.waitIdle()
	if it := h.state("a"); it.State != StateNeedsConfirmation || !strings.HasPrefix(it.LastError, "Safety abort: too many deletes (>50%, 5 of 9) on Path2") {
		t.Fatalf("item after Mass-Delete Guard stop: %+v", it)
	}
	if md := massDeleteOf(t, h.e, "a"); md == nil || *md != (MassDeleteInfo{Reason: "tooManyDeletes", Side: "cloud", Deletes: 5, Total: 9}) {
		t.Fatalf("massDelete %+v", md)
	}
	if len(h.notify.kinds) != 1 || h.notify.kinds[0] != "massDelete" {
		t.Fatalf("notifications %v", h.notify.kinds)
	}
	// While waiting for confirmation, triggers do not start runs.
	h.e.rt["a"].due = h.now
	h.step()
	if len(h.started()) != 1 {
		t.Fatal("item ran without confirmation")
	}
	if _, err := h.e.ConfirmMassDelete(context.Background(), "a", "delete"); err != nil {
		t.Fatal(err)
	}
	h.step()
	jobs := h.started()
	var params map[string]any
	_ = json.Unmarshal(jobs[1].job.Bisync, &params)
	if params["force"] != true {
		t.Fatalf("confirmed delete must run with force: %v", params)
	}
	jobs[1].complete(sv.StatusMassDelete, "too many deletes")
	h.waitIdle()
	// Without a logged reason the worker's error is kept; no details then.
	if it := h.state("a"); it.LastError != "too many deletes" || massDeleteOf(t, h.e, "a") != nil {
		t.Fatalf("fallback reason: %+v", it)
	}
	if _, err := h.e.ConfirmMassDelete(context.Background(), "a", "restore"); err != nil {
		t.Fatal(err)
	}
	h.step()
	jobs = h.started()
	params = nil
	_ = json.Unmarshal(jobs[2].job.Bisync, &params)
	if params["force"] != nil || params["resync"] != true || params["journal"] != true {
		t.Fatalf("restore must resync through the journal without force: %v", params)
	}
}

func TestLostListingsResyncs(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	outOfSync := sv.LogLine{Level: "error", Msg: "Bisync critical error: path1 and path2 are out of sync, run --resync to recover"}
	h.started()[0].h.OnLog(outOfSync)
	h.started()[0].complete(sv.StatusError, "sync/bisync: bisync aborted")
	h.waitIdle()
	if it := h.state("a"); it.State != StatePending || it.LastError != "" || !it.NeedsResync {
		t.Fatalf("item after lost listings: %+v", it)
	}
	if len(h.notify.kinds) != 0 {
		t.Fatalf("self-healing must not notify: %v", h.notify.kinds)
	}
	// The resync run starts right away, without the 5-minute retry delay.
	h.step()
	jobs := h.started()
	if len(jobs) != 2 {
		t.Fatalf("resync run did not start, got %d jobs", len(jobs))
	}
	var params map[string]any
	_ = json.Unmarshal(jobs[1].job.Bisync, &params)
	if params["resync"] != true || params["journal"] != true {
		t.Fatalf("recovery must resync through the journal: %v", params)
	}
	// A failing resync takes the normal error path (with retry backoff): no
	// resync loop. NeedsResync stays set, so the next attempt resyncs again,
	// only at an escalating interval.
	jobs[1].h.OnLog(outOfSync)
	jobs[1].complete(sv.StatusError, "sync/bisync: bisync aborted")
	h.waitIdle()
	if it := h.state("a"); it.State != StateError || !it.NeedsResync {
		t.Fatalf("item after failed resync: %+v", it)
	}
	if len(h.notify.kinds) != 1 || h.notify.kinds[0] != "error" {
		t.Fatalf("notifications %v", h.notify.kinds)
	}
	// First consecutive failure: 1-minute backoff instead of the fixed 5.
	if got := h.e.rt["a"].retryAt; !got.Equal(h.now.Add(h.e.backoff(1))) {
		t.Fatalf("retryAt %v", got)
	}
}

// A run that left files for later (still being written, or a transfer
// failed) succeeds and schedules the next run after the Quiet Period.
func TestLeftForLaterRunSchedulesFollowUp(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	h.started()[0].h.OnLog(sv.LogLine{Level: "notice", Msg: "1 " + bisync.LeftForLaterRun})
	h.started()[0].complete(sv.StatusOK, "")
	h.waitIdle()
	if it := h.state("a"); it.State != StateIdle || it.LastError != "" {
		t.Fatalf("item after a run with files left for later: %+v", it)
	}
	quiet := time.Duration(h.e.settings().QuietPeriodSeconds) * time.Second
	h.e.mu.Lock()
	due := h.e.rt["a"].due
	h.e.mu.Unlock()
	if due.IsZero() || due.After(h.now.Add(quiet)) {
		t.Fatalf("follow-up due %v, want by %v", due, h.now.Add(quiet))
	}
}

// Files that could not be transferred leave consistent listings, but the
// run is a failure the user sees, retried with backoff.
func TestFailedTransfersFailTheRun(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	h.started()[0].h.OnLog(sv.LogLine{Level: "notice", Msg: bisync.TransfersFailed + ": quota exceeded"})
	h.started()[0].complete(sv.StatusOK, "")
	h.waitIdle()
	if it := h.state("a"); it.State != StateError || !strings.Contains(it.LastError, "quota exceeded") {
		t.Fatalf("item after failed transfers: %+v", it)
	}
	if got := h.e.rt["a"].retryAt; !got.Equal(h.now.Add(h.e.backoff(1))) {
		t.Fatalf("retry at %v, want backoff", got)
	}
}

// Consecutive sync failures escalate the retry delay 1, 2, 5 minutes;
// the first successful run resets the count.
func TestFailedRunsBackOff(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	run := func() *fakeJob {
		if err := h.e.SyncNow("a"); err != nil {
			t.Fatal(err)
		}
		h.step()
		jobs := h.started()
		return jobs[len(jobs)-1]
	}
	// three failing runs in a row
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute} {
		jobs := run()
		jobs.complete(sv.StatusError, "boom")
		h.waitIdle()
		wantAt := h.now.Add(want)
		if got := h.e.rt["a"].retryAt; !got.Equal(wantAt) {
			t.Fatalf("after failure %d: retryAt %v, want %v (retryCount %d)", i+1, got, wantAt, h.e.rt["a"].retryCount)
		}
		if got := h.e.rt["a"].retryCount; got != i+1 {
			t.Fatalf("after failure %d: retryCount %d", i+1, got)
		}
		if it := h.state("a"); it.State != StateError {
			t.Fatalf("after failure %d: state %s", i+1, it.State)
		}
	}
	// the run after a success resets count and retryAt
	jobs := run()
	if len(h.started()) != 4 {
		t.Fatalf("4th run did not start, %d jobs", len(h.started()))
	}
	jobs.complete(sv.StatusOK, "")
	h.waitIdle()
	if got := h.e.rt["a"].retryCount; got != 0 {
		t.Fatalf("retryCount after success %d, want 0", got)
	}
	if got := h.e.rt["a"].retryAt; !got.IsZero() {
		t.Fatalf("retryAt after success %v, want zero", got)
	}
	if it := h.state("a"); it.State != StateIdle {
		t.Fatalf("state after success %s", it.State)
	}
	// a single new failure retries in 1 minute again
	jobs = run()
	if len(h.started()) != 5 {
		t.Fatalf("5th run did not start, %d jobs", len(h.started()))
	}
	jobs.complete(sv.StatusError, "boom again")
	h.waitIdle()
	if got := h.e.rt["a"].retryAt; !got.Equal(h.now.Add(time.Minute)) {
		t.Fatalf("retryAt after reset %v, want +1 minute", got)
	}
}

// A run that panicked inside rclone ("panic received: …") is an error like
// any other for state and retry, but logs and notifies a translatable
// message instead of the raw panic text.
func TestPanickedRunRetriesWithBackoff(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	if err := h.e.SyncNow("a"); err != nil {
		t.Fatal(err)
	}
	h.step()
	jobs := h.started()
	jobs[len(jobs)-1].complete(sv.StatusError, "panic received: boom")
	h.waitIdle()
	if it := h.state("a"); it.State != StateError {
		t.Fatalf("state %s", it.State)
	}
	if got := h.e.rt["a"].retryAt; !got.Equal(h.now.Add(h.e.backoff(1))) {
		t.Fatalf("retryAt %v, want the first backoff step", got)
	}
	if len(h.notify.kinds) != 1 || h.notify.kinds[0] != "error" {
		t.Fatalf("notifications %v", h.notify.kinds)
	}
	got, err := h.st.QueryActivity(store.ActivityFilter{Levels: []string{"error"}, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	crashed := false
	for _, a := range got {
		switch a.Code {
		case "sync.crashed":
			crashed = true
		case "sync.failed":
			t.Fatalf("panic logged as sync.failed: %+v", a)
		}
	}
	if !crashed {
		t.Fatalf("no sync.crashed entry: %+v", got)
	}
}

// A Nextcloud item lists the cloud completely at Core start, on every safety
// run and after a failed run; every other run reuses unchanged folders.
// Other Connections keep bisync's default.
func TestListingCacheModeFollowsSafetyRunsAndFailures(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.addItem("b")
	h.e.mu.Lock()
	h.e.rt["a"].remote = &remoteWatch{kind: remoteETag}
	h.e.mu.Unlock()
	run := func(id, status string) any {
		t.Helper()
		if err := h.e.SyncNow(id); err != nil {
			t.Fatal(err)
		}
		h.step()
		jobs := h.started()
		j := jobs[len(jobs)-1]
		j.complete(status, "boom")
		h.waitIdle()
		return listingCacheOf(t, j)
	}
	steps := []struct {
		name, status string
		safety       bool
		advance      time.Duration
		want         any
	}{
		{"Core start", sv.StatusOK, false, 0, ListingCacheRefresh},
		{"next run", sv.StatusOK, false, 0, ListingCacheUse},
		{"safety run within 6 h", sv.StatusOK, true, 0, ListingCacheUse},
		{"safety run", sv.StatusOK, true, FullListingInterval, ListingCacheRefresh},
		{"after the safety run", sv.StatusError, false, 0, ListingCacheUse},
		{"retry after a failure", sv.StatusOK, false, 0, ListingCacheRefresh},
		{"after the retry", sv.StatusOK, false, 0, ListingCacheUse},
	}
	for _, s := range steps {
		h.now = h.now.Add(s.advance)
		if s.safety {
			h.e.mu.Lock()
			h.e.rt["a"].nextSafety = h.now
			h.e.mu.Unlock()
			h.step()
		}
		if got := run("a", s.status); got != s.want {
			t.Fatalf("%s: listingCache %v, want %v", s.name, got, s.want)
		}
	}
	if got := run("b", sv.StatusOK); got != nil {
		t.Fatalf("non-Nextcloud item sent listingCache %v", got)
	}
}

func massDeleteOf(t *testing.T, e *Engine, id string) *MassDeleteInfo {
	t.Helper()
	items, err := e.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range items {
		if d.ID == id {
			return d.MassDelete
		}
	}
	t.Fatalf("item %s not listed", id)
	return nil
}

// migrationHarness queues a migration whose callbacks report to channels.
func migrationHarness(t *testing.T, h *harness, jobID string) (results chan sv.Msg, progress chan sv.Msg) {
	t.Helper()
	results, progress = make(chan sv.Msg, 4), make(chan sv.Msg, 4)
	h.e.EnqueueMigration(&MigrationRequest{JobID: jobID, VaultID: "v1", Job: sv.MigrateJob{SrcFs: "cw-c1:", SrcPath: "Docs"},
		OnResult:   func(m sv.Msg) { results <- m },
		OnProgress: func(m sv.Msg) { progress <- m },
	})
	return results, progress
}

func noResult(t *testing.T, results chan sv.Msg) {
	t.Helper()
	select {
	case m := <-results:
		t.Fatalf("OnResult called for a canceled job: %+v", m)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestCancelQueuedMigration(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	results, _ := migrationHarness(t, h, "m1")
	if !h.e.CancelMigration("m1") {
		t.Fatal("queued migration not found")
	}
	if h.e.CancelMigration("m1") {
		t.Fatal("a canceled migration must not be cancelable again")
	}
	h.started()[0].complete(sv.StatusOK, "")
	h.waitIdle()
	h.step()
	if jobs := h.started(); len(jobs) != 1 {
		t.Fatalf("canceled migration started: %d jobs", len(jobs))
	}
	noResult(t, results)
}

func TestCancelRunningMigration(t *testing.T) {
	h := newHarness(t)
	results, progress := migrationHarness(t, h, "m1")
	h.step()
	jobs := h.started()
	if len(jobs) != 1 || jobs[0].job.Type != sv.JobVaultMigrate {
		t.Fatalf("migration not started: %+v", jobs)
	}
	jobs[0].h.OnMsg(sv.Msg{Type: "progress", Bytes: 10, TotalBytes: 40, Transfers: 1})
	if p := <-progress; p.Bytes != 10 || p.TotalBytes != 40 || p.Transfers != 1 {
		t.Fatalf("progress %+v", p)
	}
	// A Pause Rule stop underway would re-queue the job; the cancel wins.
	h.probes.setBattery(true)
	h.now = h.now.Add(10 * time.Second)
	h.step()
	if !h.e.CancelMigration("m1") {
		t.Fatal("running migration not found")
	}
	h.waitIdle()
	jobs[0].mu.Lock()
	stopped := jobs[0].stopped
	jobs[0].mu.Unlock()
	if !stopped {
		t.Fatal("running migration not stopped")
	}
	h.probes.setBattery(false)
	h.now = h.now.Add(time.Minute)
	h.step()
	if n := len(h.started()); n != 1 {
		t.Fatalf("canceled migration re-queued: %d jobs", n)
	}
	noResult(t, results)
}

func TestCancelRunningMigrationWithoutPause(t *testing.T) {
	h := newHarness(t)
	results, _ := migrationHarness(t, h, "m1")
	h.step()
	if !h.e.CancelMigration("m1") {
		t.Fatal("running migration not found")
	}
	h.waitIdle()
	h.step()
	if n := len(h.started()); n != 1 {
		t.Fatalf("canceled migration re-queued: %d jobs", n)
	}
	noResult(t, results)
	if h.e.CancelMigration("m1") {
		t.Fatal("a finished migration must not be cancelable")
	}
}

func TestLocationMissingPausesOnlyThatItem(t *testing.T) {
	h := newHarness(t)
	a := h.addItem("a")
	h.addItem("b")
	if err := removeAll(a.StoragePath); err != nil {
		t.Fatal(err)
	}
	h.e.rt["a"].due = h.now
	h.e.rt["b"].due = h.now
	h.step()
	if it := h.state("a"); it.State != StatePaused || it.LastError != ReasonLocationMissing {
		t.Fatalf("a: %+v", it)
	}
	jobs := h.started()
	if len(jobs) != 1 || jobs[0].job.ID != "b" {
		t.Fatalf("b must still sync: %d jobs", len(jobs))
	}
}

func TestCreateRejectsLockedVault(t *testing.T) {
	h := newHarness(t)
	_, err := h.e.Create(context.Background(), CreateParams{ConnectionID: "vault-conn", Kind: "folder", RemotePath: "x"})
	if appCode(err) != "offline.vaultLocked" {
		t.Fatalf("got %v", err)
	}
}

func TestConflictStatusForPaths(t *testing.T) {
	h := newHarness(t)
	a := h.addItem("a")
	h.e.localChange("a", "Sub/Changed.wav", h.now)
	got, err := h.e.StatusForPaths([]string{
		filepath.Join(a.StoragePath, "Bassline.Konflikt 2026-09-23 1405.wav"),
		filepath.Join(a.StoragePath, "Sub/Changed.wav"),
		filepath.Join(a.StoragePath, "Clean.wav"),
		"/elsewhere/file",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		filepath.Join(a.StoragePath, "Bassline.Konflikt 2026-09-23 1405.wav"): "conflict",
		filepath.Join(a.StoragePath, "Sub/Changed.wav"):                       "syncing",
		filepath.Join(a.StoragePath, "Clean.wav"):                             "synced",
		"/elsewhere/file": "none",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s, want %s", k, got[k], v)
		}
	}
}

func TestResyncRequestedDuringRunSurvives(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.e.rt["a"].due = h.now
	h.step()
	// While the run is in progress the excludes change: bisync must resync next time.
	if _, err := h.e.Update(context.Background(), UpdateParams{ID: "a", Excludes: &[]string{"*.tmp"}}); err != nil {
		t.Fatal(err)
	}
	h.started()[0].complete(sv.StatusOK, "")
	h.waitIdle()
	if it := h.state("a"); !it.NeedsResync || it.LastSyncAt == nil {
		t.Fatalf("finishing an older run cleared a newer resync request: %+v", it)
	}
	h.step()
	jobs := h.started()
	var params map[string]any
	_ = json.Unmarshal(jobs[len(jobs)-1].job.Bisync, &params)
	if params["resync"] != true {
		t.Fatalf("next run must resync: %v", params)
	}
	jobs[len(jobs)-1].complete(sv.StatusOK, "")
	h.waitIdle()
	if h.state("a").NeedsResync {
		t.Fatal("a completed resync run must clear the flag")
	}
}

func TestPauseTransitionLoggedAfterStatusQuery(t *testing.T) {
	h := newHarness(t)
	h.addItem("a")
	h.probes.setBattery(true)
	// The App asking for the pause state must not hide the transition from the scheduler.
	if ps := h.e.PauseStatus(); !ps.Effective || len(ps.ActiveRules) != 1 {
		t.Fatalf("pause status %+v", ps)
	}
	h.e.rt["a"].due = h.now
	h.step()
	got, _ := h.st.QueryActivity(store.ActivityFilter{Search: "Syncing paused"})
	if len(got) != 1 {
		t.Fatalf("pause transition not logged: %+v", got)
	}
}

func TestNoRunsWhileRelocatingOrRemoving(t *testing.T) {
	h := newHarness(t)
	it := h.addItem("a")
	h.e.stopItem("a") // what Relocate and Remove do before touching files
	h.e.rt["a"].due = h.now
	h.e.rt["a"].nextSafety = h.now
	h.step()
	_ = h.e.SyncNow("a")
	h.step()
	if n := len(h.started()); n != 0 {
		t.Fatalf("%d run(s) started on an item that is being moved", n)
	}
	h.e.restartItem(it)
	h.step()
	if len(h.started()) != 1 {
		t.Fatal("item must run again after the move finished")
	}
}

func TestSetSelectionTrashesDeselected(t *testing.T) {
	h := newHarness(t)
	a := h.addItem("a")
	writeFiles(t, a.StoragePath, "x/1.txt", "y/2.txt")
	var trashed []string
	moveToTrash = func(p string) error { trashed = append(trashed, p); return os.RemoveAll(p) }
	t.Cleanup(func() { moveToTrash = platform.MoveToTrash })
	if _, err := h.e.SetSelection(context.Background(), SelectionParams{ID: "a", Kind: "files", Files: []string{"x/"}, BaseKind: "folder"}); err != nil {
		t.Fatal(err)
	}
	it := h.state("a")
	if it.Kind != "files" || !slices.Equal(it.Files, []string{"x"}) || !it.NeedsResync {
		t.Fatalf("stored item %+v", it)
	}
	filters, _ := os.ReadFile(paths.ForHome(h.dir).FiltersFile("a"))
	if !strings.Contains(string(filters), "+ /x\n+ /x/**\n- **\n") {
		t.Fatalf("filters %q", filters)
	}
	if !slices.Equal(trashed, []string{filepath.Join(a.StoragePath, "y")}) {
		t.Fatalf("trashed %v", trashed)
	}
	if _, err := os.Stat(filepath.Join(a.StoragePath, "x/1.txt")); err != nil {
		t.Fatalf("selected local copy gone: %v", err)
	}
	// Widening back to the whole root trashes nothing.
	if _, err := h.e.SetSelection(context.Background(), SelectionParams{ID: "a", Kind: "folder", BaseKind: "files", BaseFiles: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if it := h.state("a"); it.Kind != "folder" || len(it.Files) != 0 || len(trashed) != 1 {
		t.Fatalf("widened item %+v, trashed %v", it, trashed)
	}
}

// addFilesItem stores a files item rooted at store/ with the given Selection.
func (h *harness) addFilesItem(id string, needsResync bool, files ...string) store.OfflineItem {
	h.t.Helper()
	it := store.OfflineItem{ID: id, ConnectionID: "c1", Kind: "files", Files: files, NeedsResync: needsResync,
		StoragePath: filepath.Join(h.dir, "store"), Excludes: store.DefaultSettings().DefaultExcludes, State: StateIdle}
	if err := h.st.InsertOfflineItem(it); err != nil {
		h.t.Fatal(err)
	}
	if err := mkdir(it.StoragePath); err != nil {
		h.t.Fatal(err)
	}
	h.e.mu.Lock()
	h.e.itemRT(id)
	h.e.mu.Unlock()
	return it
}

// runOnce starts the due run of an item and completes it successfully.
func (h *harness) runOnce(id string) {
	h.t.Helper()
	h.e.mu.Lock()
	h.e.rt[id].due = h.now
	h.e.mu.Unlock()
	before := len(h.started())
	h.step()
	jobs := h.started()
	if len(jobs) != before+1 || jobs[before].job.ID != id {
		h.t.Fatalf("jobs %+v", jobs)
	}
	jobs[before].complete(sv.StatusOK, "")
	h.waitIdle()
	h.now = h.now.Add(time.Minute)
}

func TestSetSelectionKeepsEntriesJoinedMeanwhile(t *testing.T) {
	h := newHarness(t)
	it := h.addFilesItem("t", false, "T/B", "T/C", "T/New")
	writeFiles(t, it.StoragePath, "T/B/b", "T/C/c", "T/New/n")
	var trashed []string
	moveToTrash = func(p string) error { trashed = append(trashed, p); return os.RemoveAll(p) }
	t.Cleanup(func() { moveToTrash = platform.MoveToTrash })
	// The sheet opened before T/New joined and only unchecked T/C.
	if _, err := h.e.SetSelection(context.Background(), SelectionParams{ID: "t", Kind: "files", Files: []string{"T/B"},
		BaseKind: "files", BaseFiles: []string{"T/B", "T/C"}}); err != nil {
		t.Fatal(err)
	}
	if got := h.state("t").Files; !slices.Equal(got, []string{"T/B", "T/New"}) {
		t.Fatalf("stored %q", got)
	}
	if !slices.Equal(trashed, []string{filepath.Join(it.StoragePath, "T/C")}) {
		t.Fatalf("trashed %v", trashed)
	}
	if _, err := os.Stat(filepath.Join(it.StoragePath, "T/New/n")); err != nil {
		t.Fatalf("joined entry trashed: %v", err)
	}
	if _, err := h.e.SetSelection(context.Background(), SelectionParams{ID: "t", Kind: "files", Files: []string{"T/B"}}); err == nil {
		t.Fatal("an edit without its base must fail")
	}
}

func TestUmlautAdditionJoinsInNFC(t *testing.T) {
	h := newHarness(t)
	it := h.addFilesItem("t", false, "T/B")
	writeFiles(t, it.StoragePath, "T/B/b", "T/U\u0308bung/u") // Finder names are NFD
	h.runOnce("t")
	want := []string{"T/B", "T/\u00dcbung"}
	if got := h.state("t").Files; !slices.Equal(got, want) {
		t.Fatalf("after the first run %q", got)
	}
	filters, _ := os.ReadFile(paths.ForHome(h.dir).FiltersFile("t"))
	if !strings.Contains(string(filters), "+ /T/{\u00dc,U\u0308}bung/**\n") {
		t.Fatalf("filters %q", filters)
	}
	h.runOnce("t")
	if got := h.state("t").Files; !slices.Equal(got, want) {
		t.Fatalf("after the second run %q", got)
	}
}

func TestRunRenewsFiltersHashAfterRuleUpdate(t *testing.T) {
	for _, needsResync := range []bool{false, true} {
		h := newHarness(t)
		it := h.addFilesItem("t", needsResync, "\u00dcbung")
		f := paths.ForHome(h.dir).FiltersFile("t")
		old := "+ /\u00dcbung\n+ /\u00dcbung/**\n- **\n" // before the spelling-tolerant rules
		oldSum := md5.Sum([]byte(old))
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(f, []byte(old), 0o600)
		_ = os.WriteFile(f+".md5", []byte(hex.EncodeToString(oldSum[:])), 0o600)
		// The listing of the old rules still holds a path the new excludes skip.
		workdir := paths.ForHome(h.dir).BisyncWorkdir("t")
		listing := filepath.Join(workdir, "s.path1.lst")
		const header = "# bisync listing v1 from 2026-11-02T12:00:00.000000000+0000\n"
		const kept = `-        7 - - 2026-11-02T12:00:00.000000000+0000 "` + "\u00dcbung/Song.logicx/Alternatives/000/ProjectData" + "\"\n"
		const autosave = `-        7 - - 2026-11-02T12:00:00.000000000+0000 "` + "\u00dcbung/Song.logicx/Alternatives/000/Autosave/a.songData" + "\"\n"
		_ = os.MkdirAll(workdir, 0o700)
		_ = os.WriteFile(listing, []byte(header+kept+autosave), 0o600)
		h.e.mu.Lock()
		h.e.rt["t"].due = h.now
		h.e.mu.Unlock()
		h.step()
		b, _ := os.ReadFile(f)
		if string(b) != filtersContent(it) {
			t.Fatalf("filters %q", b)
		}
		sum, _ := os.ReadFile(f + ".md5")
		newSum := md5.Sum(b)
		want := hex.EncodeToString(newSum[:])
		if needsResync {
			want = hex.EncodeToString(oldSum[:]) // the resync writes it
		}
		if string(sum) != want {
			t.Fatalf("needsResync=%v: hash %s, want %s", needsResync, sum, want)
		}
		wantListing := header + kept
		if needsResync {
			wantListing += autosave // the resync rebuilds the listings
		}
		if b, _ := os.ReadFile(listing); string(b) != wantListing {
			t.Fatalf("needsResync=%v: listing %q", needsResync, b)
		}
	}
}

func TestSpaceVerdict(t *testing.T) {
	const total = 1000
	for _, c := range []struct {
		name        string
		remote      int64
		free, total uint64
		reserve     int
		fits, low   bool
		code        string
	}{
		{"exactly the free space", 500, 500, total, 0, true, false, ""},
		{"larger than the free space", 501, 500, total, 10, false, false, "offline.insufficientSpace"},
		{"exactly at the reserve", 400, 500, total, 10, true, false, ""},
		{"one byte into the reserve", 401, 500, total, 10, true, true, "offline.lowSpace"},
		{"reserve off", 499, 500, total, 0, true, false, ""},
		{"capacity unknown", 499, 500, 0, 10, true, false, ""},
	} {
		fits, low, text := spaceVerdict(c.remote, c.free, c.total, c.reserve)
		code := ""
		if text != nil {
			code = text.Code
		}
		if fits != c.fits || low != c.low || code != c.code {
			t.Errorf("%s: fits=%v low=%v code=%q", c.name, fits, low, code)
		}
	}
}

// ncConns serves a Nextcloud Connection at url.
type ncConns struct{ url string }

func (ncConns) Get(id string) (store.Connection, error) {
	return store.Connection{ID: id, Name: "NC", Kind: "remote", RcloneRemote: "cw-" + id, Provider: "webdav"}, nil
}
func (c ncConns) Config(store.Connection) (map[string]string, error) {
	return map[string]string{"vendor": "nextcloud", "url": c.url + "/remote.php/dav/files/u", "user": "u", "pass": obscure.MustObscure("p")}, nil
}

func TestPreflightNextcloudSizeAndSupersede(t *testing.T) {
	var block atomic.Bool
	arrived := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read first: the server notices a cancelled request only after its body.
		body, _ := io.ReadAll(r.Body)
		if block.CompareAndSwap(true, false) {
			arrived <- struct{}{}
			<-r.Context().Done()
			return
		}
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "0" || !strings.Contains(string(body), "<oc:size/>") {
			t.Errorf("unexpected %s depth=%s body=%s", r.Method, r.Header.Get("Depth"), body)
		}
		if r.URL.Path != "/remote.php/dav/files/u/A" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:response><d:href>/remote.php/dav/files/u/A/</d:href><d:propstat><d:prop><oc:size>12345</oc:size></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	}))
	defer srv.Close()
	h := newHarness(t)
	h.e.Conns = ncConns{url: srv.URL}
	p := PreflightParams{ConnectionID: "c1", Kind: "files", Files: []string{"A", "missing"}}
	res, err := h.e.Preflight(context.Background(), p)
	if err != nil || res.RemoteBytes != 12345 || !res.Fits || res.TotalBytes == 0 {
		t.Fatalf("preflight %+v, %v", res, err)
	}
	// A new measurement cancels the one still waiting for the server.
	block.Store(true)
	first := make(chan error, 1)
	go func() {
		_, err := h.e.Preflight(context.Background(), p)
		first <- err
	}()
	<-arrived
	if _, err := h.e.Preflight(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("superseded preflight: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("superseded preflight still running")
	}
}

func TestPreflightMeasuresWithRclone(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "A/1.txt", "A/2.txt", "f.txt")
	for name, content := range map[string]string{"A/1.txt": "abc", "A/2.txt": "defg", "f.txt": "12345"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rcl.Call("config/create", map[string]any{"name": "sizes", "type": "alias", "parameters": map[string]any{"remote": dir}}); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.e.Conns = aliasConns{}
	res, err := h.e.Preflight(context.Background(), PreflightParams{ConnectionID: "c1", Kind: "files", Files: []string{"A", "f.txt", "missing"}})
	if err != nil || res.RemoteBytes != 12 {
		t.Fatalf("preflight %+v, %v", res, err)
	}
}

// aliasConns serves the rclone remote "sizes".
type aliasConns struct{}

func (aliasConns) Get(id string) (store.Connection, error) {
	return store.Connection{ID: id, Name: "Sizes", Kind: "remote", RcloneRemote: "sizes", Provider: "alias"}, nil
}
func (aliasConns) Config(store.Connection) (map[string]string, error) {
	return map[string]string{}, nil
}

func TestLocalAdditionsJoinTheSelection(t *testing.T) {
	h := newHarness(t)
	inner := h.addItem("in") // folder item at store/in: another item's Storage Location
	it := store.OfflineItem{ID: "t", ConnectionID: "c1", Kind: "files", Files: []string{"T/B", "T/C"},
		StoragePath: filepath.Join(h.dir, "store"), Excludes: store.DefaultSettings().DefaultExcludes, State: StateIdle}
	if err := h.st.InsertOfflineItem(it); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	h.e.itemRT("t")
	h.e.mu.Unlock()
	writeFiles(t, it.StoragePath, "T/B/b", "T/New/n", "T/.DS_Store", "T/~$Doc.docx", "T/x.Konflikt 2026-09-23 1200.txt", "top.txt")
	writeFiles(t, inner.StoragePath, "song.wav")

	// The watcher starts a run for a new child of a partial folder only.
	h.e.localChange("t", "T/New/n", h.now)
	h.e.localChange("t", "T/~$Doc.docx", h.now)
	h.e.localChange("t", "in/song.wav", h.now)
	pending := h.e.rt["t"].pendingPaths
	if !pending[filepath.Join(it.StoragePath, "T/New/n")] || len(pending) != 1 {
		t.Fatalf("pending %v", pending)
	}

	// After a successful run: T/New and top.txt join, the missing T/C leaves.
	h.e.rt["t"].due = h.now
	h.now = h.now.Add(time.Hour)
	h.step()
	jobs := h.started()
	if len(jobs) != 1 || jobs[0].job.ID != "t" {
		t.Fatalf("jobs %+v", jobs)
	}
	jobs[0].complete(sv.StatusOK, "")
	h.waitIdle()
	got := h.state("t")
	if !slices.Equal(got.Files, []string{"T/B", "T/New", "top.txt"}) || !got.NeedsResync {
		t.Fatalf("adjusted item %+v", got)
	}
	filters, _ := os.ReadFile(paths.ForHome(h.dir).FiltersFile("t"))
	if !strings.Contains(string(filters), "+ /T/New/**\n") || strings.Contains(string(filters), "/T/C") {
		t.Fatalf("filters %q", filters)
	}
	if h.e.rt["t"].due != h.now {
		t.Fatal("the resync must run right away")
	}

	// Nothing new: the Selection stays; it never becomes empty.
	for _, p := range []string{"T", "top.txt"} {
		_ = os.RemoveAll(filepath.Join(it.StoragePath, p))
	}
	h.e.mu.Lock()
	fresh := h.state("t")
	changed := h.e.adjustSelectionLocked(&fresh, true)
	h.e.mu.Unlock()
	if changed || len(fresh.Files) != 3 {
		t.Fatalf("emptied Selection: changed=%v %+v", changed, fresh)
	}
}

func TestNoPruneAfterSelectionChangedDuringRun(t *testing.T) {
	h := newHarness(t)
	it := store.OfflineItem{ID: "t", ConnectionID: "c1", Kind: "files", Files: []string{"a.wav"},
		StoragePath: filepath.Join(h.dir, "store"), Excludes: store.DefaultSettings().DefaultExcludes, State: StateIdle}
	if err := h.st.InsertOfflineItem(it); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, it.StoragePath, "a.wav")
	h.e.mu.Lock()
	h.e.itemRT("t").due = h.now
	h.e.mu.Unlock()
	h.step()
	jobs := h.started()
	if len(jobs) != 1 {
		t.Fatalf("jobs %+v", jobs)
	}
	// b.wav is merged while the run is in progress; it is not local yet.
	h.e.mu.Lock()
	merged := h.state("t")
	merged.Files = []string{"a.wav", "b.wav"}
	h.e.requestResyncLocked(&merged)
	if err := h.st.UpdateOfflineItem(merged); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Unlock()
	jobs[0].complete(sv.StatusOK, "")
	h.waitIdle()
	if got := h.state("t"); !slices.Equal(got.Files, []string{"a.wav", "b.wav"}) || !got.NeedsResync {
		t.Fatalf("merged entry pruned: %+v", got)
	}
}

func TestStatusForNestedStorage(t *testing.T) {
	h := newHarness(t)
	inner := h.addItem("in") // folder item "in" at store/in
	outer := store.OfflineItem{ID: "out", ConnectionID: "c1", Kind: "files", Files: []string{"other/x.wav"},
		StoragePath: filepath.Join(h.dir, "store"), State: StateIdle} // listed before the inner item
	if err := h.st.InsertOfflineItem(outer); err != nil {
		t.Fatal(err)
	}
	h.e.localChange("in", "Song.wav", h.now)
	song, other, loose := filepath.Join(inner.StoragePath, "Song.wav"), filepath.Join(outer.StoragePath, "other/x.wav"),
		filepath.Join(outer.StoragePath, "loose.txt")
	got, err := h.e.StatusForPaths([]string{song, other, loose})
	if err != nil {
		t.Fatal(err)
	}
	if got[song] != "syncing" || got[other] != "synced" || got[loose] != "none" {
		t.Fatalf("the innermost item that syncs a path decides: %v", got)
	}
}

func TestErrorReason(t *testing.T) {
	const missing = `error reading source root directory: Directory Not Found`
	for _, c := range []struct {
		state, reason, code, detail string
	}{
		{StateError, missing, "offline.cloudFolderMissing", missing},
		{StateError, "couldn't connect: 503 Service Unavailable", "offline.syncFailed", "couldn't connect: 503 Service Unavailable"},
		// The panic text stays in LastError but is not shown in the item row.
		{StateError, "panic received: runtime error: invalid memory address or nil pointer dereference", "offline.syncCrashed", ""},
		{StateError, "", "", ""},
		{StatePaused, pauserules.RuleBattery, "", ""},
		{StatePaused, ReasonLocationMissing, "", ""},
		{StateNeedsConfirmation, "too many deletes", "", ""},
	} {
		got := errorReason(store.OfflineItem{State: c.state, LastError: c.reason})
		if got.Code != c.code {
			t.Errorf("%s %q: code %q, want %q", c.state, c.reason, got.Code, c.code)
		}
		// The raw reason is never translated: it travels as the detail.
		if got.Detail() != c.detail {
			t.Errorf("%s %q: detail %q, want %q", c.state, c.reason, got.Detail(), c.detail)
		}
	}
}
