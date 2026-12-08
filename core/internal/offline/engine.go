package offline

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/cmd/bisync"
	"golang.org/x/sys/unix"

	"github.com/DonMikone/CloudWire/core/internal/activity"
	"github.com/DonMikone/CloudWire/core/internal/identity"
	"github.com/DonMikone/CloudWire/core/internal/msg"
	"github.com/DonMikone/CloudWire/core/internal/notify"
	"github.com/DonMikone/CloudWire/core/internal/paths"
	"github.com/DonMikone/CloudWire/core/internal/pauserules"
	"github.com/DonMikone/CloudWire/core/internal/selection"
	"github.com/DonMikone/CloudWire/core/internal/store"
	sv "github.com/DonMikone/CloudWire/core/internal/supervisor"
)

// Item states.
const (
	StatePending           = "pending"
	StateSyncing           = "syncing"
	StateIdle              = "idle"
	StatePaused            = "paused"
	StateError             = "error"
	StateNeedsConfirmation = "needsConfirmation"
)

// Pause reasons that are not Pause Rules.
const (
	ReasonLocationMissing = "location-missing"
	ReasonVaultLocked     = "vault-locked"
)

// Publisher pushes events.
type Publisher interface {
	Publish(eventType string, data any)
}

// Notifier queues notifications.
type Notifier interface {
	Notify(kind string, params any)
}

// Connections resolves Connections and their rclone config.
type Connections interface {
	Get(id string) (store.Connection, error)
	Config(c store.Connection) (map[string]string, error)
}

// Mounts refreshes Mount caches after a sync.
type Mounts interface {
	Forget(connID, remotePath string)
}

// Vaults reports whether a Vault pseudo-Connection is locked.
type Vaults interface {
	IsLocked(connID string) bool
}

// Job is a running worker (sv.Worker in production).
type Job interface {
	Done() <-chan struct{}
	Outcome() sv.Msg
	Stop(grace time.Duration)
	Send(sv.Command) error
}

// Runner starts workers.
type Runner func(job sv.Job, h sv.Handlers) (Job, error)

// Clock is replaceable in tests.
type Clock func() time.Time

// MigrationRequest is a queued Vault migration.
type MigrationRequest struct {
	JobID       string
	VaultID     string
	Job         sv.MigrateJob
	IgnorePause bool
	// OnResult receives the final worker result; never called for a job
	// ended by CancelMigration.
	OnResult func(sv.Msg)
	// OnStart is called when the job starts running.
	OnStart func()
	// OnProgress receives the worker's progress messages while it runs.
	OnProgress func(sv.Msg)
}

type queued struct {
	itemID      string // bisync
	migration   *MigrationRequest
	ignorePause bool
	force       bool
	// maintenance marks a Maintenance Run: it gives way to Change Runs (docs/adr/0015).
	maintenance bool
}

func (q queued) key() string {
	if q.migration != nil {
		return "m:" + q.migration.JobID
	}
	return "i:" + q.itemID
}

type running struct {
	q         queued
	job       Job
	runID     int64
	started   time.Time
	stopping  bool
	canceled  bool              // migration stopped by CancelMigration: no re-queue, no result
	files     map[string]string // path -> action
	resyncGen int               // item resync generation when the run started
	abort     string            // bisync safety abort log line (Mass-Delete Guard)
	// bisync reported unusable listings: the next run resyncs
	lostListings bool
	listingCache string // bisync's listingCache mode of this run ("" = off)
	// bisync left files for a later run (still being written or a transfer
	// failed, docs/adr/0014): schedule one after the Quiet Period
	leftForLater bool
	// bisync rolled back files it could not transfer: the run is reported
	// as failed (error state, retry backoff) with this text
	transferFailed string
	// phase is the run phase the bisync run is in since phaseAt; phaseMs
	// sums the milliseconds spent in each phase left (stored with the run).
	phase   string
	phaseAt time.Time
	phaseMs map[string]int64
}

type itemRT struct {
	due            time.Time // zero = not due
	quietUntil     time.Time // local changes postpone every run until this time
	nextRemote     time.Time
	nextSafety     time.Time
	retryAt        time.Time
	retryCount     int             // consecutive failed runs; scales the retry backoff
	pendingPaths   map[string]bool // absolute paths changed locally since the last ok run
	duringRun      map[string]bool // relative paths changed while syncing
	progress       *Progress
	resyncGen      int    // bumped whenever a resync is requested
	busy           bool   // relocation or removal in progress: never schedule
	seenETag       string // latest remote ETag observed by a check
	runETag        string // ETag observed before the running sync started
	watch          *watcher
	remote         *remoteWatch
	lastNotifiedEr bool
	// fullListing makes the next run list the cloud completely and renew
	// bisync's listing cache: for a new item and once the last complete
	// listing is older than FullListingInterval.
	fullListing bool
	// lastFullListing is when a run last listed the cloud completely.
	lastFullListing time.Time
	// rootRename is a cloud root rename the next run applies first: the
	// Storage Location of an item created before 0.3.0 was renamed.
	rootRename *sv.RootRename
	// maintenance: every trigger set since the item last joined the queue
	// was a Maintenance Run trigger (docs/adr/0015).
	maintenance bool
	// retryMaintenance is the class of the run whose retry is pending
	// (retryAt); set only by scheduleRetry.
	retryMaintenance bool
	// preempted counts the Maintenance Runs stopped for Change Runs since the
	// item's last successful run.
	preempted int
	// lastDuration is how long the last successful run took (0 = unknown).
	lastDuration time.Duration
}

// FullListingInterval is how long a Nextcloud item may reuse its listing
// cache before a run lists the cloud completely again (docs/adr/0015).
const FullListingInterval = 6 * time.Hour

// maxPreemptions is how often a Maintenance Run may be stopped for Change
// Runs before it runs uninterrupted (docs/adr/0015).
const maxPreemptions = 2

// dueChange makes the item due at t for a Change Run.
func (rt *itemRT) dueChange(t time.Time) {
	rt.due = minTime(rt.due, t)
	rt.maintenance = false
}

// dueMaintenance makes the item due at t for a Maintenance Run unless a
// Change Run is already due.
func (rt *itemRT) dueMaintenance(t time.Time) {
	if rt.due.IsZero() {
		rt.maintenance = true
	}
	rt.due = minTime(rt.due, t)
}

// scheduleRetry makes the item retry at t a run of the given class. A pending
// retry of a Change Run stays a Change Run.
func (rt *itemRT) scheduleRetry(t time.Time, maintenance bool) {
	rt.retryMaintenance = maintenance && (rt.retryAt.IsZero() || rt.retryMaintenance)
	rt.retryAt = t
}

// backoff returns the retry delay after consecutive failed runs:
// 1, 2, 5, 15, then 30 minutes. fails counts the failure that just happened.
// The success path resets the count, so a single flaky failure retries in a
// minute while a stubborn failure (e.g. a bisync resync loop) backs off
// instead of hammering the Connection every minute.
func (e *Engine) backoff(fails int) time.Duration {
	steps := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}
	i := fails - 1
	if i < 0 {
		i = 0
	}
	if i >= len(steps) {
		i = len(steps) - 1
	}
	return steps[i]
}

// Progress is the offline.progress event payload.
type Progress struct {
	ID         string   `json:"id"`
	Bytes      int64    `json:"bytes"`
	TotalBytes int64    `json:"totalBytes"`
	Transfers  int64    `json:"transfers"`
	ETA        *float64 `json:"eta"`
	// Phase is the run phase (sv.Phase*): what the run does before bytes move.
	Phase string `json:"phase"`
}

// Engine runs the Offline Items.
type Engine struct {
	st         *store.Store
	log        *activity.Logger
	notify     Notifier
	pub        Publisher
	paths      paths.Paths
	configPass string
	logLevel   func() string

	Conns  Connections
	Mounts Mounts
	Vaults Vaults
	Eval   *pauserules.Evaluator
	Run    Runner
	Now    Clock
	// Watch enables FSEvents and remote change detection (off in unit tests).
	Watch bool

	mu          sync.Mutex
	rt          map[string]*itemRT
	queue       []queued
	cur         *running
	manualUntil *time.Time // nil = none; zero time = until resumed
	lastRules   []pauserules.ActiveRule
	nextCPU     time.Time
	nextPause   time.Time
	wake        chan struct{}
	quit        chan struct{}
	done        chan struct{}
	closed      bool
	started     bool
	// asleepUntil holds new jobs back after Sleep until Wake (or this time,
	// should the wake never be reported).
	asleepUntil time.Time
	// restartHeld holds new jobs back: the Core stops for an update.
	restartHeld bool

	// preflightCancel cancels the running size measurement (Preflight).
	preflightMu     sync.Mutex
	preflightCancel context.CancelFunc
}

// New creates the engine. Start launches its loop.
func New(st *store.Store, log *activity.Logger, n Notifier, pub Publisher, p paths.Paths, configPass string, logLevel func() string) *Engine {
	return &Engine{st: st, log: log, notify: n, pub: pub, paths: p, configPass: configPass, logLevel: logLevel,
		rt: map[string]*itemRT{}, wake: make(chan struct{}, 1), quit: make(chan struct{}), done: make(chan struct{}),
		Now: time.Now,
		Run: func(job sv.Job, h sv.Handlers) (Job, error) {
			return sv.Spawn(job, sv.Secrets{ConfigPass: configPass}, h)
		}}
}

func (e *Engine) settings() store.Settings {
	s, err := e.st.Settings()
	if err != nil {
		return store.DefaultSettings()
	}
	return s
}

func (e *Engine) label() string {
	if l := e.settings().ConflictLabel; l != "" {
		return l
	}
	return "conflict"
}

// settleTime is how long a local file must stay unchanged before a run
// uploads it: the Quiet Period (docs/adr/0014).
func (e *Engine) settleTime() time.Duration {
	return time.Duration(e.settings().QuietPeriodSeconds) * time.Second
}

// Start loads the items, starts watchers and the scheduler loop. Every item
// gets a Maintenance Run at start (catch up with changes made while the Core
// was off).
func (e *Engine) Start() error {
	items, err := e.st.OfflineItems()
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.startItemsLocked(items, e.Now())
	e.mu.Unlock()
	if e.Watch {
		for _, it := range items {
			e.startWatching(it)
		}
	}
	e.mu.Lock()
	e.started = true
	e.mu.Unlock()
	go e.loop()
	return nil
}

// startItemsLocked prepares the items at Core start: each is due for a
// Maintenance Run, knows how long its last successful run took and lists the
// cloud completely only if its last complete listing is older than
// FullListingInterval (docs/adr/0015).
func (e *Engine) startItemsLocked(items []store.OfflineItem, now time.Time) {
	durations, err := e.st.LastRunDurations()
	if err != nil {
		slog.Error("offline: last run durations", "err", err)
	}
	listings, err := e.st.OfflineFullListings()
	if err != nil {
		slog.Error("offline: full listings", "err", err)
	}
	for _, it := range items {
		rt := e.itemRT(it.ID)
		rt.lastDuration = time.Duration(durations[it.ID]) * time.Millisecond
		if ms, ok := listings[it.ID]; ok {
			rt.lastFullListing = time.UnixMilli(ms)
			rt.fullListing = now.Sub(rt.lastFullListing) >= FullListingInterval
		}
		if it.State != StateNeedsConfirmation {
			rt.dueMaintenance(now)
		}
		if it.State == StateSyncing {
			it.State = StatePending
			_ = e.st.UpdateOfflineItem(it)
		}
		e.scheduleChecks(it, rt, now)
	}
}

func (e *Engine) itemRT(id string) *itemRT {
	rt := e.rt[id]
	if rt == nil {
		rt = &itemRT{pendingPaths: map[string]bool{}, duringRun: map[string]bool{}, fullListing: true}
		e.rt[id] = rt
	}
	return rt
}

func (e *Engine) scheduleChecks(it store.OfflineItem, rt *itemRT, now time.Time) {
	st := e.settings()
	rt.nextSafety = now.Add(time.Duration(st.SafetyFullSyncMinutes) * time.Minute)
	rt.nextRemote = now.Add(time.Duration(e.remoteInterval(it, st)) * time.Second)
}

// remoteInterval is the polling interval for remote changes of an item: the
// Nextcloud ETag interval, or the generic full-run interval. Items with
// ChangeNotify are notified and only need the safety run.
func (e *Engine) remoteInterval(it store.OfflineItem, st store.Settings) int {
	if rt := e.rt[it.ID]; rt != nil && rt.remote != nil {
		switch rt.remote.kind {
		case remoteNotify:
			return 0
		case remoteETag:
			return st.NextcloudEtagSeconds
		}
	}
	return st.GenericCheckSeconds
}

// listingCacheLocked picks bisync's listingCache mode for the next run of an
// item. Only Nextcloud reports the folder ETags the cache relies on. The cloud
// is listed completely once the last complete listing is older than
// FullListingInterval (checked at Core start and on safety runs), after a
// failed run and when a Mass-Delete Guard stop was confirmed; every other run
// reuses unchanged folders (docs/adr/0015).
func (e *Engine) listingCacheLocked(it store.OfflineItem, force bool) string {
	rt := e.rt[it.ID]
	if rt == nil || rt.remote == nil || rt.remote.kind != remoteETag {
		return ""
	}
	if rt.fullListing || rt.retryCount > 0 || force || it.NeedsResync {
		return ListingCacheRefresh
	}
	return ListingCacheUse
}

func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) loop() {
	defer close(e.done)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		next := e.step(e.Now())
		d := time.Until(next)
		if d < 100*time.Millisecond {
			d = 100 * time.Millisecond
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
		select {
		case <-e.quit:
			return
		case <-e.wake:
		case <-timer.C:
		}
	}
}

// step performs all due scheduling work at now and returns when it wants to
// run again.
func (e *Engine) step(now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return now.Add(time.Hour)
	}
	next := now.Add(time.Hour)
	earliest := func(t time.Time) {
		if !t.IsZero() && t.Before(next) {
			next = t
		}
	}
	items, err := e.st.OfflineItems()
	if err != nil {
		slog.Error("offline: list items", "err", err)
		return now.Add(time.Minute)
	}
	st := e.settings()
	for _, it := range items {
		rt := e.itemRT(it.ID)
		if rt.busy {
			continue
		}
		// Periodic triggers: Maintenance Runs (docs/adr/0015).
		if !rt.nextSafety.IsZero() && !rt.nextSafety.After(now) {
			rt.dueMaintenance(now)
			if now.Sub(rt.lastFullListing) >= FullListingInterval {
				rt.fullListing = true
			}
			rt.nextSafety = now.Add(time.Duration(st.SafetyFullSyncMinutes) * time.Minute)
		}
		if iv := e.remoteInterval(it, st); iv > 0 && !rt.nextRemote.IsZero() && !rt.nextRemote.After(now) {
			rt.nextRemote = now.Add(time.Duration(iv) * time.Second)
			if rt.remote != nil && rt.remote.kind == remoteETag {
				go e.checkETag(it)
			} else {
				rt.dueMaintenance(now)
			}
		}
		if !rt.retryAt.IsZero() && !rt.retryAt.After(now) {
			rt.retryAt = time.Time{}
			if rt.retryMaintenance {
				rt.dueMaintenance(now)
			} else {
				rt.dueChange(now)
			}
		}
		earliest(rt.nextSafety)
		if e.remoteInterval(it, st) > 0 {
			earliest(rt.nextRemote)
		}
		earliest(rt.retryAt)
		// Due items join the queue.
		if !rt.due.IsZero() {
			ready := rt.due
			if rt.quietUntil.After(ready) {
				ready = rt.quietUntil
			}
			if ready.After(now) {
				earliest(ready)
			} else if it.State != StateNeedsConfirmation && !e.isQueuedOrRunning("i:"+it.ID) {
				e.queue = append(e.queue, queued{itemID: it.ID, maintenance: rt.maintenance})
				rt.due, rt.maintenance = time.Time{}, false
			} else if it.State == StateNeedsConfirmation {
				rt.due, rt.maintenance = time.Time{}, false
			} else if !rt.maintenance {
				// A Change Run became due while the item waits for a
				// Maintenance Run: it waits as a Change Run. due stays set
				// for one more run afterwards.
				for i := range e.queue {
					if e.queue[i].key() == "i:"+it.ID {
						e.queue[i].maintenance = false
					}
				}
			}
		}
	}
	// CPU sampling only while something is pending or running.
	if len(e.queue) > 0 || e.cur != nil {
		if !e.nextCPU.After(now) {
			e.Eval.SampleCPU()
			e.nextCPU = now.Add(10 * time.Second)
		}
		earliest(e.nextCPU)
	} else if !e.nextCPU.IsZero() {
		e.Eval.ResetCPU()
		e.nextCPU = time.Time{}
	}
	// A running job is re-checked against the Pause Rules every few seconds,
	// so a starting DAW stops it promptly.
	if e.cur != nil {
		if !e.cur.q.ignorePause && !e.cur.stopping && !e.nextPause.After(now) {
			e.nextPause = now.Add(pauseCheckInterval)
			if reason, paused := e.pausedLocked(now); paused {
				e.stopCurrentLocked(reason)
			}
		}
		// A waiting Change Run stops a Maintenance Run (docs/adr/0015).
		if !e.cur.stopping && e.preemptibleLocked(e.cur) && e.changeWaitingLocked() {
			e.itemRT(e.cur.q.itemID).preempted++
			e.requeueCurrentLocked(StatePending, "", stopGrace)
		}
		earliest(e.nextPause)
		return next
	}
	// Start the next job (one at a time, Change Runs first), except while the
	// Mac goes to sleep or the Core stops for an update.
	if e.restartHeld || now.Before(e.asleepUntil) {
		earliest(e.asleepUntil)
		return next
	}
	for len(e.queue) > 0 {
		i := e.nextLocked(false)
		if !e.queue[i].ignorePause {
			if reason, paused := e.pausedLocked(now); paused {
				if i = e.nextLocked(true); i < 0 {
					e.markQueuedPausedLocked(reason)
					earliest(now.Add(30 * time.Second))
					return next
				}
			}
		}
		q := e.queue[i]
		if q.migration == nil {
			it, err := e.st.OfflineItem(q.itemID)
			if err != nil {
				e.queue = slices.Delete(e.queue, i, i+1)
				continue
			}
			e.followRootLocked(&it)
			if reason := e.blockedReason(it); reason != "" {
				e.queue = slices.Delete(e.queue, i, i+1)
				e.setStateLocked(it, StatePaused, reason)
				rt := e.itemRT(it.ID)
				rt.scheduleRetry(now.Add(60*time.Second), q.maintenance)
				earliest(now.Add(60 * time.Second))
				continue
			}
		}
		e.queue = slices.Delete(e.queue, i, i+1)
		if err := e.startLocked(q, now); err != nil {
			slog.Error("offline: start job", "err", err)
			continue
		}
		e.nextPause = now.Add(pauseCheckInterval)
		earliest(e.nextPause)
		break
	}
	return next
}

func minTime(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// nextLocked returns the index of the queue entry to start next, -1 if none:
// the first Change Run in queue order, else the Maintenance Run whose item's
// last successful run was shortest (unknown duration first, ties in queue
// order). onlyIgnorePause limits the choice to entries that bypass Pause Rules.
func (e *Engine) nextLocked(onlyIgnorePause bool) int {
	best := -1
	var bestDur time.Duration
	for i, q := range e.queue {
		if onlyIgnorePause && !q.ignorePause {
			continue
		}
		if !q.maintenance {
			return i
		}
		var d time.Duration
		if rt := e.rt[q.itemID]; rt != nil {
			d = rt.lastDuration
		}
		if best < 0 || d < bestDur {
			best, bestDur = i, d
		}
	}
	return best
}

// preemptibleLocked reports whether a waiting Change Run may stop run: a
// Maintenance Run not yet stopped maxPreemptions times, of an item without a
// Change Run due (that one would follow the stopped run at once, ahead of the
// Change Run it was stopped for).
func (e *Engine) preemptibleLocked(r *running) bool {
	if r.q.migration != nil || !r.q.maintenance {
		return false
	}
	rt := e.itemRT(r.q.itemID)
	return rt.preempted < maxPreemptions && (rt.due.IsZero() || rt.maintenance)
}

// changeWaitingLocked reports whether a Change Run of another item (or a
// migration) waits in the queue and could start.
func (e *Engine) changeWaitingLocked() bool {
	for _, q := range e.queue {
		if q.maintenance {
			continue
		}
		if q.migration != nil {
			return true
		}
		if e.cur != nil && q.itemID == e.cur.q.itemID {
			continue // a run of the same item: it follows the current one
		}
		if it, err := e.st.OfflineItem(q.itemID); err == nil && e.blockedReason(it) == "" {
			return true
		}
	}
	return false
}

func (e *Engine) isQueuedOrRunning(key string) bool {
	if e.cur != nil && e.cur.q.key() == key {
		return true
	}
	for _, q := range e.queue {
		if q.key() == key {
			return true
		}
	}
	return false
}

// blockedReason reports item-specific blockers: missing storage location or
// locked Vault.
func (e *Engine) blockedReason(it store.OfflineItem) string {
	if e.Vaults != nil && e.Vaults.IsLocked(it.ConnectionID) {
		return ReasonVaultLocked
	}
	if rt := e.rt[it.ID]; rt != nil && rt.rootRename != nil {
		return "" // the Storage Location moved; the run renames the cloud root first
	}
	if fi, err := os.Stat(it.StoragePath); err != nil || !fi.IsDir() {
		// The Storage Location of a new item is created at its first sync. An
		// item that synced before, or whose external volume is absent, pauses.
		if it.LastSyncAt == nil && volumePresent(it.StoragePath) {
			if err := os.MkdirAll(it.StoragePath, 0o755); err == nil {
				return ""
			}
		}
		return ReasonLocationMissing
	}
	return ""
}

// volumePresent reports whether the volume holding p is mounted: paths below
// /Volumes/<name> need that volume; everything else is on the startup disk.
func volumePresent(p string) bool {
	if !strings.HasPrefix(p, "/Volumes/") {
		return true
	}
	name := strings.SplitN(strings.TrimPrefix(p, "/Volumes/"), "/", 2)[0]
	if name == "" {
		return false
	}
	vol := filepath.Join("/Volumes", name)
	fi, err := os.Stat(vol)
	if err != nil || !fi.IsDir() {
		return false
	}
	// A mounted volume has a different device than /Volumes itself.
	var a, b unix.Stat_t
	if unix.Stat(vol, &a) != nil || unix.Stat("/Volumes", &b) != nil {
		return false
	}
	return a.Dev != b.Dev
}

// pausedLocked evaluates manual pause and Pause Rules.
func (e *Engine) pausedLocked(now time.Time) (string, bool) {
	if e.manualUntil != nil {
		if e.manualUntil.IsZero() || now.Before(*e.manualUntil) {
			return pauserules.RuleManual, true
		}
		e.manualUntil = nil
		e.publishPauseLocked()
	}
	rules := e.Eval.Evaluate()
	changed := !sameRules(rules, e.lastRules)
	e.lastRules = rules
	if changed {
		if len(rules) > 0 {
			e.log.Info("offline", "", msg.New("offline.pausedByRule").Because(rules[0].Text), rules)
		} else {
			e.log.Info("offline", "", msg.New("offline.rulesInactive"), nil)
		}
		e.publishPauseLocked()
	}
	if len(rules) > 0 {
		return rules[0].ID, true
	}
	return "", false
}

func sameRules(a, b []pauserules.ActiveRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func (e *Engine) markQueuedPausedLocked(reason string) {
	for _, q := range e.queue {
		if q.migration != nil {
			continue
		}
		it, err := e.st.OfflineItem(q.itemID)
		if err == nil && (it.State != StatePaused || it.LastError != reason) {
			e.setStateLocked(it, StatePaused, reason)
		}
	}
}

// requestResyncLocked marks an item for a resync (filters, location or
// restore changed) so a run in progress cannot clear the request.
func (e *Engine) requestResyncLocked(it *store.OfflineItem) {
	it.NeedsResync = true
	e.itemRT(it.ID).resyncGen++
}

func (e *Engine) setStateLocked(it store.OfflineItem, state, reason string) {
	it.State, it.LastError = state, reason
	if err := e.st.UpdateOfflineItem(it); err != nil {
		slog.Error("offline: update item", "err", err)
	}
	e.publishItemLocked(it)
}

// DTO is the contract's OfflineItem object.
type DTO struct {
	store.OfflineItem
	// ReasonCode and ReasonParams translate the reason of an item in
	// StateError (package msg); pause reasons stay ids.
	ReasonCode   string          `json:"reasonCode,omitempty"`
	ReasonParams msg.Params      `json:"reasonParams,omitempty"`
	Progress     *Progress       `json:"progress"`
	IsVault      bool            `json:"isVault"`
	MassDelete   *MassDeleteInfo `json:"massDelete,omitempty"`
}

func (e *Engine) dtoLocked(it store.OfflineItem) DTO {
	d := DTO{OfflineItem: it}
	t := errorReason(it)
	d.ReasonCode, d.ReasonParams = t.Code, t.Params
	if rt := e.rt[it.ID]; rt != nil && it.State == StateSyncing {
		d.Progress = rt.progress
	}
	if c, err := e.st.Connection(it.ConnectionID); err == nil {
		d.IsVault = c.Kind == "vault"
	}
	if it.State == StateNeedsConfirmation {
		d.MassDelete = ParseMassDelete(it.LastError)
	}
	return d
}

// errorReason is the translatable text of a failed item's raw reason; zero
// for items in any other state.
func errorReason(it store.OfflineItem) msg.Text {
	if it.State != StateError || it.LastError == "" {
		return msg.Text{}
	}
	if path, ok := strings.CutPrefix(it.LastError, renameCollisionPrefix); ok {
		return msg.New("offline.renameCollision", "path", path)
	}
	if syncPanicked(it.LastError) {
		return msg.New("offline.syncCrashed")
	}
	if strings.Contains(strings.ToLower(it.LastError), "directory not found") {
		return msg.New("offline.cloudFolderMissing", "detail", it.LastError)
	}
	return msg.New("offline.syncFailed", "detail", it.LastError)
}

func (e *Engine) publishItemLocked(it store.OfflineItem) {
	e.pub.Publish("offline.status", e.dtoLocked(it))
}

// PauseStatus is the pause.status result.
type PauseStatus struct {
	ManualUntil *int64                  `json:"manualUntil"`
	ActiveRules []pauserules.ActiveRule `json:"activeRules"`
	Effective   bool                    `json:"effective"`
}

func (e *Engine) pauseStatusLocked() PauseStatus {
	ps := PauseStatus{ActiveRules: e.lastRules}
	if ps.ActiveRules == nil {
		ps.ActiveRules = []pauserules.ActiveRule{}
	}
	if e.manualUntil != nil {
		v := int64(-1)
		if !e.manualUntil.IsZero() {
			v = e.manualUntil.UnixMilli()
		}
		ps.ManualUntil = &v
	}
	ps.Effective = ps.ManualUntil != nil || len(ps.ActiveRules) > 0
	return ps
}

func (e *Engine) publishPauseLocked() {
	e.pub.Publish("pause.status", e.pauseStatusLocked())
}

// ---- running jobs ----

func (e *Engine) logLevelRclone() string {
	if e.logLevel != nil && e.logLevel() == "debug" {
		return "DEBUG"
	}
	return "INFO"
}

func (e *Engine) startLocked(q queued, now time.Time) error {
	st := e.settings()
	job := sv.Job{Background: true, LogLevel: e.logLevelRclone(), BwLimit: pauserules.BwLimit(st.Bandwidth)}
	r := &running{q: q, started: now, files: map[string]string{}}
	if q.migration != nil {
		job.Type, job.ID = sv.JobVaultMigrate, q.migration.JobID
		m := q.migration.Job
		job.Migrate = &m
		runID, _ := e.st.StartRun(q.migration.JobID, "vault-migrate")
		r.runID = runID
	} else {
		it, err := e.st.OfflineItem(q.itemID)
		if err != nil {
			return err
		}
		conn, err := e.Conns.Get(it.ConnectionID)
		if err != nil {
			return err
		}
		f := e.paths.FiltersFile(it.ID)
		before, _ := os.ReadFile(f)
		if err := WriteFilters(e.paths, it); err != nil {
			return err
		}
		if !it.NeedsResync && len(before) > 0 && string(before) != filtersContent(it) {
			// Only an update changes the rules of an unchanged Selection (e.g. the
			// spelling-tolerant rules, new default excludes), so bisync's hash is
			// renewed instead of demanding a resync. Newly excluded paths leave the
			// listings: bisync then ignores them on both sides instead of seeing
			// them deleted on both.
			if err := identity.ForgetExcluded(e.paths.BisyncWorkdir(it.ID), func(p string) bool {
				return selection.Excluded(p, it.Excludes)
			}); err != nil {
				return err
			}
			if err := identity.WriteFiltersHash(f); err != nil {
				return err
			}
		}
		// The Storage Location's inode finds it again after a rename or move.
		var st unix.Stat_t
		if unix.Stat(it.StoragePath, &st) == nil && st.Ino != it.RootIno {
			it.RootIno = st.Ino
			if err := e.st.UpdateOfflineItem(it); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(e.paths.BisyncWorkdir(it.ID), 0o700); err != nil {
			return err
		}
		r.listingCache = e.listingCacheLocked(it, q.force)
		b, err := json.Marshal(BisyncParams(it, conn.RcloneRemote, e.paths, e.label(), q.force, r.listingCache, e.settleTime()))
		if err != nil {
			return err
		}
		items, err := e.st.OfflineItems()
		if err != nil {
			return err
		}
		others := slices.DeleteFunc(items, func(x store.OfflineItem) bool { return x.ID == it.ID })
		rt := e.itemRT(it.ID)
		job.Type, job.ID, job.Bisync = sv.JobBisync, it.ID, b
		job.Identity = e.identityJob(it, conn, others, rt.rootRename)
		runID, _ := e.st.StartRun(it.ID, "bisync")
		r.runID = runID
		r.resyncGen = rt.resyncGen
		rt.progress = &Progress{ID: it.ID, Phase: sv.PhaseStarting}
		r.phase, r.phaseAt, r.phaseMs = sv.PhaseStarting, now, map[string]int64{}
		rt.duringRun = map[string]bool{}
		// A remote change after this point must still be noticed, so the run
		// is recorded against the ETag seen before it started.
		rt.runETag = rt.seenETag
		e.setStateLocked(it, StateSyncing, "")
	}
	label := e.label()
	w, err := e.Run(job, sv.Handlers{
		OnMsg: func(m sv.Msg) { e.onMsg(r, m) },
		OnLog: func(l sv.LogLine) { e.onLog(r, l, label) },
	})
	if err != nil {
		e.finishLocked(r, sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return err
	}
	r.job = w
	e.cur = r
	if q.migration != nil && q.migration.OnStart != nil {
		go q.migration.OnStart()
	}
	go func() {
		<-w.Done()
		out := w.Outcome()
		e.mu.Lock()
		if e.cur == r {
			e.cur = nil
		}
		e.finishLocked(r, out)
		e.mu.Unlock()
		e.poke()
	}()
	return nil
}

func (e *Engine) onMsg(r *running, m sv.Msg) {
	if m.Type == "renames" && r.q.migration == nil {
		e.onRenames(r, m.Renames)
		return
	}
	if m.Type == "phase" {
		e.advancePhase(r, m.Phase)
		return
	}
	if m.Type != "progress" {
		return
	}
	if mr := r.q.migration; mr != nil {
		if mr.OnProgress != nil {
			mr.OnProgress(m)
		}
		return
	}
	e.mu.Lock()
	p := &Progress{ID: r.q.itemID, Bytes: m.Bytes, TotalBytes: m.TotalBytes, Transfers: m.Transfers, ETA: m.ETA, Phase: r.phase}
	e.itemRT(r.q.itemID).progress = p
	e.mu.Unlock()
	e.pub.Publish("offline.progress", p)
}

// runPhases are the bisync run phases in order.
var runPhases = []string{sv.PhaseStarting, sv.PhaseRenames, sv.PhaseListing, sv.PhaseTransferring, sv.PhaseFinishing}

// advancePhase moves a bisync run to phase if that lies after its current
// one (stdout messages and stderr log lines are not ordered with each other),
// adds the elapsed time to the phase left, and publishes the progress.
func (e *Engine) advancePhase(r *running, phase string) {
	to := slices.Index(runPhases, phase)
	if r.q.migration != nil || to < 0 {
		return
	}
	e.mu.Lock()
	if r.phaseMs == nil || to <= slices.Index(runPhases, r.phase) {
		e.mu.Unlock()
		return
	}
	now := e.Now()
	r.phaseMs[r.phase] += now.Sub(r.phaseAt).Milliseconds()
	r.phase, r.phaseAt = phase, now
	var p *Progress
	if rt := e.rt[r.q.itemID]; e.cur == r && rt != nil && rt.progress != nil {
		c := *rt.progress
		c.Phase = phase
		p = &c
		rt.progress = p
	}
	e.mu.Unlock()
	if p != nil {
		e.pub.Publish("offline.progress", p)
	}
}

// transferStarted reports bisync's log line that ends its listing: "Applying
// changes" (operations.go) or, in a resync, "Copying Path2 files to Path1"
// (resync.go).
func transferStarted(l sv.LogLine) bool {
	m := strings.TrimSpace(l.Msg)
	return m == "Applying changes" || m == "Copying Path2 files to Path1"
}

// ClassifyLog maps an rclone log line to a sync file action ("" = none).
func ClassifyLog(l sv.LogLine, label string) string {
	if l.Object == "" {
		return ""
	}
	if strings.Contains(l.Object, ConflictMarker(label)) && (strings.HasPrefix(l.Msg, "Copied") || strings.HasPrefix(l.Msg, "Moved")) {
		return "conflict"
	}
	switch {
	case strings.HasPrefix(l.Msg, "Copied"):
		return "transferred"
	case strings.HasPrefix(l.Msg, "Deleted"):
		return "deleted"
	}
	return ""
}

func (e *Engine) onLog(r *running, l sv.LogLine, label string) {
	subject := r.q.itemID
	if r.q.migration != nil {
		subject = r.q.migration.JobID
	}
	if action := ClassifyLog(l, label); action != "" {
		e.mu.Lock()
		if prev := r.files[l.Object]; prev != "conflict" {
			r.files[l.Object] = action
		}
		e.mu.Unlock()
	}
	switch l.Level {
	case "error", "critical":
		if r.q.migration == nil {
			if text := safetyAbort(l); text != "" {
				e.mu.Lock()
				if r.abort == "" {
					r.abort = text
				}
				e.mu.Unlock()
			}
			if lostListings(l.Msg) {
				e.mu.Lock()
				r.lostListings = true
				e.mu.Unlock()
			}
		}
		e.log.Error("sync", subject, msg.New("rclone.error", "detail", l.Msg), map[string]string{"object": l.Object})
	default:
		if r.q.migration == nil && transferStarted(l) {
			e.advancePhase(r, sv.PhaseTransferring)
		}
		if strings.Contains(l.Msg, bisync.LeftForLaterRun) {
			e.mu.Lock()
			r.leftForLater = true
			e.mu.Unlock()
		}
		if strings.Contains(l.Msg, bisync.TransfersFailed) {
			e.mu.Lock()
			r.transferFailed = l.Msg
			e.mu.Unlock()
		}
		if e.log.Enabled("debug") {
			e.log.Debug("sync", subject, msg.Detail(l.Msg), map[string]string{"object": l.Object, "level": l.Level})
		}
	}
}

// safetyAbort returns the text of a bisync safety abort log line ("" for any
// other line). rclone logs "too many deletes" with the object "Safety abort".
func safetyAbort(l sv.LogLine) string {
	text := l.Msg
	if l.Object != "" {
		text = l.Object + ": " + text
	}
	if ParseMassDelete(text) == nil {
		return ""
	}
	return text
}

// pauseCheckInterval is how often a running job is checked against the
// Pause Rules.
const pauseCheckInterval = 5 * time.Second

// stopGrace is how long a stopped job may take to end cleanly before its
// worker is killed. bisync cancels its transfers at once, records the
// completed ones and saves its listings, normally within seconds.
const stopGrace = 30 * time.Second

// stopCurrentLocked stops the running job cleanly (stopGrace, then SIGKILL)
// and puts it back at the head of the queue.
func (e *Engine) stopCurrentLocked(reason string) {
	e.requeueCurrentLocked(StatePaused, reason, stopGrace)
}

// interruptCurrentLocked stops the running job gracefully so it runs again
// at once: the Storage Location itself moved (followRoot). Changes inside it
// never interrupt a run (ADR 0014).
func (e *Engine) interruptCurrentLocked() {
	e.requeueCurrentLocked(StatePending, "", stopGrace)
}

// requeueCurrentLocked stops the running job cleanly (grace, then SIGKILL)
// and puts it back at the head of the queue in state.
func (e *Engine) requeueCurrentLocked(state, reason string, grace time.Duration) {
	r := e.cur
	if r == nil || r.stopping {
		return
	}
	r.stopping = true
	e.queue = append([]queued{r.q}, e.queue...)
	if r.q.migration == nil {
		if it, err := e.st.OfflineItem(r.q.itemID); err == nil {
			e.setStateLocked(it, state, reason)
		}
	}
	go r.job.Stop(grace)
}

func (e *Engine) finishLocked(r *running, out sv.Msg) {
	status := out.Status
	if status == "" {
		status = sv.StatusError
	}
	if status == sv.StatusError && r.stopping {
		// A job we stopped may end with the interruption as its error; it
		// was re-queued and is no failure.
		status = sv.StatusStopped
	}
	if status == sv.StatusOK && r.transferFailed != "" {
		// The listings are consistent, but files were left untransferred: a
		// failure the user must see, retried with backoff (docs/adr/0014).
		status, out.Error = sv.StatusError, r.transferFailed
	}
	var files []store.SyncRunFile
	counts := map[string]int{}
	for p, a := range r.files {
		files = append(files, store.SyncRunFile{Action: a, Path: p})
		counts[a]++
	}
	var stats struct {
		Bytes int64 `json:"bytes"`
	}
	_ = json.Unmarshal(out.Stats, &stats)
	var phases *store.RunPhases
	if r.q.migration == nil && r.phaseMs != nil {
		r.phaseMs[r.phase] += e.Now().Sub(r.phaseAt).Milliseconds()
		phases = &store.RunPhases{Start: r.phaseMs[sv.PhaseStarting], Renames: r.phaseMs[sv.PhaseRenames],
			Listing: r.phaseMs[sv.PhaseListing], Transfer: r.phaseMs[sv.PhaseTransferring], Finish: r.phaseMs[sv.PhaseFinishing]}
		r.phaseMs = nil // late phase messages change nothing
	}
	if r.runID != 0 {
		if err := e.st.FinishRun(store.SyncRun{ID: r.runID, Status: status, Transferred: counts["transferred"],
			Deleted: counts["deleted"], Conflicts: counts["conflict"], Bytes: stats.Bytes, Error: out.Error, Phases: phases}, files); err != nil {
			slog.Error("offline: finish run", "err", err)
		}
	}
	if r.q.migration != nil {
		if r.canceled {
			return // CancelMigration already settled the job
		}
		if r.stopping && status == sv.StatusStopped {
			return // re-queued
		}
		if cb := r.q.migration.OnResult; cb != nil {
			go cb(out)
		}
		return
	}
	it, err := e.st.OfflineItem(r.q.itemID)
	if err != nil {
		return // removed meanwhile
	}
	rt := e.itemRT(it.ID)
	rt.progress = nil
	name := ItemName(it)
	now := e.Now()
	switch status {
	case sv.StatusOK:
		ts := now.UnixMilli()
		it.LastSyncAt, it.State, it.LastError = &ts, StateIdle, ""
		if r.resyncGen == rt.resyncGen {
			// Only clear the flag if no new resync was requested during the run
			// (e.g. filters changed); otherwise the next run must resync.
			it.NeedsResync = false
		}
		rt.pendingPaths = map[string]bool{}
		rt.retryAt = time.Time{}
		rt.retryCount = 0
		rt.preempted = 0
		rt.lastDuration = now.Sub(r.started)
		if r.listingCache == ListingCacheRefresh {
			rt.fullListing = false
			rt.lastFullListing = now
			if err := e.st.SetOfflineFullListing(it.ID, now.UnixMilli()); err != nil {
				slog.Error("offline: store full listing", "err", err)
			}
		}
		rt.lastNotifiedEr = false
		// Local changes during the run that were not caused by the sync itself.
		leftover := foreignChanges(rt.duringRun, r.files)
		if len(leftover) > 0 || r.leftForLater {
			for _, rel := range leftover {
				rt.pendingPaths[filepath.Join(it.StoragePath, rel)] = true
			}
			rt.dueChange(now.Add(time.Duration(e.settings().QuietPeriodSeconds) * time.Second))
		}
		rt.duringRun = map[string]bool{}
		// Prune deleted entries only when nothing changed locally during the
		// run and the Selection did not change meanwhile (a new entry is not
		// downloaded yet): only then does the local tree mirror the cloud.
		if e.adjustSelectionLocked(&it, len(leftover) == 0 && !r.leftForLater && r.resyncGen == rt.resyncGen) {
			rt.dueChange(now)
		}
		if err := e.st.UpdateOfflineItem(it); err != nil {
			slog.Error("offline: update item", "err", err)
		}
		if e.Watch && rt.watch == nil {
			// The Storage Location exists now (e.g. the external volume came back).
			go e.startFSEvents(it)
		}
		if counts["transferred"]+counts["deleted"]+counts["conflict"] > 0 {
			e.log.Info("sync", it.ID, msg.New("sync.done", "name", name, "transferred", counts["transferred"],
				"deleted", counts["deleted"], "conflicts", counts["conflict"]), map[string]any{"runId": r.runID})
		} else {
			e.log.Debug("sync", it.ID, msg.New("sync.noChanges", "name", name), map[string]any{"runId": r.runID})
		}
		if counts["conflict"] > 0 {
			var cf []string
			for p, a := range r.files {
				if a == "conflict" {
					cf = append(cf, p)
				}
			}
			e.log.Warn("sync", it.ID, msg.New("sync.conflicts", "count", len(cf), "name", name), cf)
			e.notify.Notify(notify.KindConflict, map[string]any{"itemId": it.ID, "itemName": name, "files": cf})
		}
		if e.Mounts != nil {
			go func(connID string, dirs []string) {
				for _, d := range dirs {
					e.Mounts.Forget(connID, d)
				}
			}(it.ConnectionID, changedDirs(it))
		}
		if rt.runETag != "" {
			if err := e.st.SetOfflineETag(it.ID, rt.runETag); err != nil {
				slog.Error("offline: store etag", "err", err)
			}
		}
		e.publishItemLocked(it)
	case sv.StatusMassDelete:
		// The logged abort names the side and counts; it is kept as the reason
		// so the banner survives a Core restart.
		reason := r.abort
		if reason == "" {
			reason = out.Error
		}
		it.State, it.LastError = StateNeedsConfirmation, reason
		_ = e.st.UpdateOfflineItem(it)
		e.log.Warn("sync", it.ID, msg.New("sync.massDelete", "name", name, "detail", reason), map[string]any{"runId": r.runID})
		params := map[string]any{"itemId": it.ID, "itemName": name, "message": reason}
		if md := ParseMassDelete(reason); md != nil {
			params["reason"], params["side"], params["deletes"], params["total"] = md.Reason, md.Side, md.Deletes, md.Total
		}
		e.notify.Notify(notify.KindMassDelete, params)
		e.publishItemLocked(it)
	case sv.StatusCollision:
		it.State, it.LastError = StateError, renameCollisionPrefix+out.Error
		_ = e.st.UpdateOfflineItem(it)
		rt.retryCount++
		rt.scheduleRetry(now.Add(e.backoff(rt.retryCount)), r.q.maintenance)
		t := msg.New("offline.renameCollision", "path", out.Error)
		e.log.Error("sync", it.ID, t, map[string]any{"runId": r.runID})
		if !rt.lastNotifiedEr {
			rt.lastNotifiedEr = true
			e.notify.Notify(notify.KindError, notify.ErrorParams(name, it.ID, t))
		}
		e.publishItemLocked(it)
	case sv.StatusStopped:
		if !r.stopping {
			// Stopped without our request: retry soon, escalating if it
			// keeps happening.
			rt.retryCount++
			rt.scheduleRetry(now.Add(e.backoff(rt.retryCount)), r.q.maintenance)
		}
		if it.State == StateSyncing {
			it.State = StatePending
			_ = e.st.UpdateOfflineItem(it)
			e.publishItemLocked(it)
		}
	default:
		if r.lostListings && !it.NeedsResync {
			// rclone cannot recover these listings itself; a resync rebuilds them.
			e.requestResyncLocked(&it)
			it.State, it.LastError = StatePending, ""
			_ = e.st.UpdateOfflineItem(it)
			rt.scheduleRetry(now, r.q.maintenance)
			e.log.Warn("sync", it.ID, msg.New("sync.listingsLost", "name", name), map[string]any{"runId": r.runID})
			e.publishItemLocked(it)
			return
		}
		it.State, it.LastError = StateError, out.Error
		_ = e.st.UpdateOfflineItem(it)
		rt.retryCount++
		rt.scheduleRetry(now.Add(e.backoff(rt.retryCount)), r.q.maintenance)
		t := msg.New("sync.failed", "name", name, "detail", out.Error)
		if syncPanicked(out.Error) {
			t = msg.New("sync.crashed", "name", name)
		}
		e.log.Error("sync", it.ID, t, map[string]any{"runId": r.runID})
		if !rt.lastNotifiedEr {
			rt.lastNotifiedEr = true
			e.notify.Notify(notify.KindError, notify.ErrorParams(name, it.ID, t))
		}
		e.publishItemLocked(it)
	}
}

// foreignChanges returns the relative paths changed during a run that the
// run itself did not touch (and that are not parent folders of touched files).
func foreignChanges(during map[string]bool, touched map[string]string) []string {
	var out []string
	for rel := range during {
		if _, ok := touched[rel]; ok {
			continue
		}
		parent := false
		for t := range touched {
			if strings.HasPrefix(t, rel+"/") {
				parent = true
				break
			}
		}
		if !parent {
			out = append(out, rel)
		}
	}
	return out
}
