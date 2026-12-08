package offline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/operations"

	"github.com/DonMikone/CloudWire/core/internal/api"
	"github.com/DonMikone/CloudWire/core/internal/msg"
	"github.com/DonMikone/CloudWire/core/internal/paths"
	"github.com/DonMikone/CloudWire/core/internal/pauserules"
	"github.com/DonMikone/CloudWire/core/internal/platform"
	"github.com/DonMikone/CloudWire/core/internal/selection"
	"github.com/DonMikone/CloudWire/core/internal/sharing/nextcloud"
	"github.com/DonMikone/CloudWire/core/internal/store"
	sv "github.com/DonMikone/CloudWire/core/internal/supervisor"
)

// Get returns an item or offline.notFound.
func (e *Engine) Get(id string) (store.OfflineItem, error) {
	it, err := e.st.OfflineItem(id)
	if errors.Is(err, store.ErrNotFound) {
		return it, api.Fail("offline.notFound", msg.New("offline.notFound", "id", id))
	}
	return it, err
}

// List returns all items.
func (e *Engine) List() ([]DTO, error) {
	items, err := e.st.OfflineItems()
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]DTO, 0, len(items))
	for _, it := range items {
		out = append(out, e.dtoLocked(it))
	}
	return out, nil
}

// PreflightParams are offline.preflight params.
type PreflightParams struct {
	ConnectionID string   `json:"connectionId"`
	Kind         string   `json:"kind"`
	RemotePath   string   `json:"remotePath"`
	Files        []string `json:"files"`
	StoragePath  string   `json:"storagePath"`
}

// PreflightResult is offline.preflight's result.
type PreflightResult struct {
	RemoteBytes     int64  `json:"remoteBytes"`
	FreeBytes       uint64 `json:"freeBytes"`
	TotalBytes      uint64 `json:"totalBytes"` // capacity of the volume
	Fits            bool   `json:"fits"`
	LowSpace        bool   `json:"lowSpace"`
	StorageNonEmpty bool   `json:"storageNonEmpty"`
	StoragePath     string `json:"storagePath"`
	// Space explains why the Selection does not fit or cuts into the Free
	// Space Reserve (nil when neither).
	Space *msg.Text `json:"space,omitempty"`
}

func (e *Engine) resolveStorage(conn store.Connection, remotePath, given string) (string, error) {
	if given == "" {
		return DefaultStoragePath(e.paths.Expand(e.settings().BaseFolder), conn.Name, remotePath), nil
	}
	p := filepath.Clean(e.paths.Expand(given))
	if !filepath.IsAbs(p) {
		return "", api.Invalid("storage location must be an absolute path")
	}
	return p, nil
}

// Preflight measures the remote size and the local free space and judges
// whether the Selection fits. The App measures one Selection at a time, so a
// new measurement cancels the previous one.
func (e *Engine) Preflight(ctx context.Context, p PreflightParams) (PreflightResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	e.preflightMu.Lock()
	if e.preflightCancel != nil {
		e.preflightCancel()
	}
	e.preflightCancel = cancel
	e.preflightMu.Unlock()
	defer cancel()
	conn, err := e.Conns.Get(p.ConnectionID)
	if err != nil {
		return PreflightResult{}, err
	}
	if e.Vaults != nil && e.Vaults.IsLocked(conn.ID) {
		return PreflightResult{}, api.Fail("offline.vaultLocked", msg.New("vault.unlockFirst"))
	}
	remotePath := strings.Trim(p.RemotePath, "/")
	sp, err := e.resolveStorage(conn, remotePath, p.StoragePath)
	if err != nil {
		return PreflightResult{}, err
	}
	res := PreflightResult{StoragePath: sp}
	res.RemoteBytes, err = e.remoteSize(ctx, conn, p.Kind, remotePath, p.Files)
	if err != nil {
		if ctx.Err() != nil {
			return PreflightResult{}, ctx.Err()
		}
		return res, api.Wrap("connection.testFailed", err)
	}
	res.FreeBytes, res.TotalBytes = spaceNear(sp)
	res.Fits, res.LowSpace, res.Space = spaceVerdict(res.RemoteBytes, res.FreeBytes, res.TotalBytes, e.settings().FreeSpaceReservePercent)
	res.StorageNonEmpty = storageNonEmpty(sp, p.Kind, p.Files)
	return res, nil
}

// remoteSize measures a Selection in the cloud: Nextcloud and ownCloud tell
// a folder's size in one request, other providers are listed by rclone.
func (e *Engine) remoteSize(ctx context.Context, conn store.Connection, kind, remotePath string, files []string) (int64, error) {
	entries := []string{remotePath}
	if kind != "folder" {
		entries = make([]string, 0, len(files))
		for _, f := range files {
			entries = append(entries, selection.Join(remotePath, f))
		}
	}
	dav, root, ok := e.nextcloudDAV(conn)
	var total int64
	for _, p := range entries {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if ok {
			n, err := dav.Size(ctx, nextcloud.JoinPath(root, p))
			switch {
			case errors.Is(err, nextcloud.ErrNotFound):
				continue
			case err == nil:
				total += n
				continue
			case ctx.Err() != nil:
				return 0, ctx.Err()
			}
		}
		n, err := rcloneSize(ctx, conn.RcloneRemote, p)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// rcloneSize measures a file or folder with rclone (a full listing).
func rcloneSize(ctx context.Context, remote, p string) (int64, error) {
	f, err := cache.Get(ctx, remote+":"+p)
	if errors.Is(err, fs.ErrorIsFile) {
		// f is the parent folder.
		o, err := f.NewObject(ctx, path.Base(p))
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		return max(o.Size(), 0), nil
	}
	if err != nil {
		return 0, err
	}
	_, n, _, err := operations.Count(ctx, f)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return max(n, 0), nil
}

// spaceVerdict judges a Selection's cloud size against its volume: it does
// not fit when larger than the free space; it cuts into the Free Space
// Reserve when less than reservePercent of the capacity would stay free.
func spaceVerdict(remote int64, free, total uint64, reservePercent int) (fits, low bool, text *msg.Text) {
	need := uint64(max(remote, 0))
	if need > free {
		t := msg.New("offline.insufficientSpace", "neededBytes", need, "freeBytes", free)
		return false, false, &t
	}
	after := free - need
	if total > 0 && reservePercent > 0 && after*100 < total*uint64(reservePercent) {
		t := msg.New("offline.lowSpace", "freeAfterBytes", after, "reservePercent", reservePercent)
		return true, true, &t
	}
	return true, false, nil
}

// spaceNear returns the free space and capacity of the volume of p or of its
// nearest existing parent.
func spaceNear(p string) (free, total uint64) {
	for d := p; ; d = filepath.Dir(d) {
		if free, total, err := platform.DiskSpace(d); err == nil {
			return free, total
		}
		if d == "/" || d == "." {
			return 0, 0
		}
	}
}

func storageNonEmpty(p, kind string, files []string) bool {
	if kind == "files" {
		for _, f := range files {
			if _, err := os.Lstat(filepath.Join(p, f)); err == nil {
				return true
			}
		}
		return false
	}
	d, err := os.Open(p)
	if err != nil {
		return false
	}
	defer d.Close()
	for {
		names, err := d.Readdirnames(32)
		for _, n := range names {
			if n != ".DS_Store" && n != ".localized" {
				return true
			}
		}
		if err != nil {
			return false
		}
	}
}

// CreateParams are offline.create params.
type CreateParams struct {
	ConnectionID  string    `json:"connectionId"`
	Kind          string    `json:"kind"`
	RemotePath    string    `json:"remotePath"`
	Files         []string  `json:"files"`
	StoragePath   string    `json:"storagePath"`
	Excludes      *[]string `json:"excludes"`
	MergeExisting bool      `json:"mergeExisting"`
}

// MountPoints lists the Mount points (storage locations must not overlap them).
func (e *Engine) mountPoints() []string {
	ms, _ := e.st.Mounts()
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.MountPoint)
	}
	return out
}

// Create adds an Offline Item (or merges its Selection into an existing item
// with the same root and Storage Location).
func (e *Engine) Create(ctx context.Context, p CreateParams) (DTO, error) {
	conn, err := e.Conns.Get(p.ConnectionID)
	if err != nil {
		return DTO{}, err
	}
	if e.Vaults != nil && e.Vaults.IsLocked(conn.ID) {
		return DTO{}, api.Fail("offline.vaultLocked", msg.New("vault.unlockFirst"))
	}
	it := store.OfflineItem{ID: store.NewID(), ConnectionID: conn.ID, Kind: p.Kind, RemotePath: strings.Trim(p.RemotePath, "/"),
		NeedsResync: true, State: StatePending, CreatedAt: store.Now(), Advanced: map[string]any{}}
	entries, err := selectionFromParams(p.Kind, p.Files)
	if err != nil {
		return DTO{}, err
	}
	applySelection(&it, entries)
	if it.StoragePath, err = e.resolveStorage(conn, it.RemotePath, p.StoragePath); err != nil {
		return DTO{}, err
	}
	existing, err := e.st.OfflineItems()
	if err != nil {
		return DTO{}, err
	}
	v, err := validateNew(it, existing, e.mountPoints(), e.paths)
	if err != nil {
		return DTO{}, err
	}
	if v.mergeInto != nil {
		return e.mergeSelection(*v.mergeInto, selectionOf(it))
	}
	if storageNonEmpty(it.StoragePath, it.Kind, it.Files) && !p.MergeExisting {
		return DTO{}, api.Fail("offline.storageNotEmpty", msg.New("folder.notEmpty", "path", it.StoragePath))
	}
	if p.Excludes != nil {
		it.Excludes = *p.Excludes
	} else {
		it.Excludes = e.settings().DefaultExcludes
	}
	if err := os.MkdirAll(it.StoragePath, 0o755); err != nil {
		return DTO{}, api.Fail("offline.locationMissing", msg.New("path.createFailed", "path", it.StoragePath, "detail", err))
	}
	if err := e.st.InsertOfflineItem(it); err != nil {
		return DTO{}, err
	}
	if err := WriteFilters(e.paths, it); err != nil {
		return DTO{}, err
	}
	e.log.Info("offline", it.ID, msg.New("offline.added", "name", ItemName(it), "path", it.StoragePath), nil)
	now := e.Now()
	e.mu.Lock()
	rt := e.itemRT(it.ID)
	rt.dueChange(now)
	e.scheduleChecks(it, rt, now)
	d := e.dtoLocked(it)
	e.mu.Unlock()
	if e.Watch {
		e.startWatching(it)
	}
	e.pub.Publish("offline.status", d)
	e.poke()
	return d, nil
}

func (e *Engine) mergeSelection(snapshot store.OfflineItem, entries []string) (DTO, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ex, err := e.Get(snapshot.ID)
	if err != nil {
		return DTO{}, err
	}
	old := selectionOf(ex)
	merged := selection.Merge(old, entries)
	if slices.Equal(merged, old) {
		return e.dtoLocked(ex), nil
	}
	added := selection.Uncovered(entries, old)
	applySelection(&ex, merged)
	e.requestResyncLocked(&ex)
	if err := e.st.UpdateOfflineItem(ex); err != nil {
		return DTO{}, err
	}
	if err := WriteFilters(e.paths, ex); err != nil {
		return DTO{}, err
	}
	e.itemRT(ex.ID).dueChange(e.Now())
	e.log.Info("offline", ex.ID, msg.New("offline.filesAdded", "count", len(added), "name", ItemName(ex)), added)
	d := e.dtoLocked(ex)
	e.pub.Publish("offline.status", d)
	e.poke()
	return d, nil
}

// UpdateParams are offline.update params.
type UpdateParams struct {
	ID       string          `json:"id"`
	Excludes *[]string       `json:"excludes"`
	Advanced *map[string]any `json:"advanced"`
}

// Update changes excludes or advanced options; bisync then needs a resync.
func (e *Engine) Update(ctx context.Context, p UpdateParams) (DTO, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, err := e.Get(p.ID)
	if err != nil {
		return DTO{}, err
	}
	changed := false
	if p.Excludes != nil && !slices.Equal(*p.Excludes, it.Excludes) {
		it.Excludes, changed = *p.Excludes, true
	}
	if p.Advanced != nil {
		it.Advanced, changed = *p.Advanced, true
	}
	if changed {
		e.requestResyncLocked(&it)
		if err := e.st.UpdateOfflineItem(it); err != nil {
			return DTO{}, err
		}
		if err := WriteFilters(e.paths, it); err != nil {
			return DTO{}, err
		}
		e.itemRT(it.ID).dueChange(e.Now())
		e.log.Info("offline", it.ID, msg.New("offline.settingsChanged", "name", ItemName(it)), nil)
		e.poke()
	}
	d := e.dtoLocked(it)
	e.pub.Publish("offline.status", d)
	return d, nil
}

// stopItem removes an item from the queue and stops its running job.
func (e *Engine) stopItem(id string) {
	e.mu.Lock()
	e.queue = slices.DeleteFunc(e.queue, func(q queued) bool { return q.itemID == id })
	e.itemRT(id).busy = true // until restartItem or removal
	var job Job
	if e.cur != nil && e.cur.q.itemID == id {
		e.cur.stopping = true
		job = e.cur.job
	}
	e.stopWatchingLocked(id)
	e.mu.Unlock()
	if job != nil {
		job.Stop(stopGrace)
		<-job.Done()
		// The finisher may have re-queued it.
		e.mu.Lock()
		e.queue = slices.DeleteFunc(e.queue, func(q queued) bool { return q.itemID == id })
		e.mu.Unlock()
	}
}

// Relocate moves an item's local files to newPath.
func (e *Engine) Relocate(ctx context.Context, id, newPath string) (DTO, error) {
	it, err := e.Get(id)
	if err != nil {
		return DTO{}, err
	}
	dst := filepath.Clean(e.paths.Expand(newPath))
	if dst == it.StoragePath {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.dtoLocked(it), nil
	}
	existing, err := e.st.OfflineItems()
	if err != nil {
		return DTO{}, err
	}
	others := slices.DeleteFunc(slices.Clone(existing), func(x store.OfflineItem) bool { return x.ID == id })
	probe := it
	probe.StoragePath = dst
	if _, err := validateNew(probe, others, e.mountPoints(), e.paths); err != nil {
		return DTO{}, err
	}
	if storageNonEmpty(dst, it.Kind, it.Files) {
		return DTO{}, api.Fail("offline.storageNotEmpty", msg.New("folder.notEmpty", "path", dst))
	}
	e.stopItem(id)
	leftovers, err := moveItem(it, dst, storageRoots(others))
	if err != nil {
		e.restartItem(it)
		return DTO{}, api.Fail("offline.locationMissing", msg.New("offline.moveFailed", "detail", err))
	}
	if len(leftovers) > 0 {
		// The data is complete at dst; the item must point there even if
		// cleaning up the old location failed.
		e.log.Warn("offline", it.ID, msg.New("offline.movedWithLeftovers", "name", ItemName(it), "path", it.StoragePath),
			errorStrings(leftovers))
	}
	e.mu.Lock()
	fresh, err := e.Get(id)
	if err != nil {
		e.mu.Unlock()
		return DTO{}, err
	}
	fresh.StoragePath = dst
	e.requestResyncLocked(&fresh)
	if fresh.State == StatePaused && fresh.LastError == ReasonLocationMissing {
		fresh.State, fresh.LastError = StatePending, ""
	}
	err = e.st.UpdateOfflineItem(fresh)
	e.mu.Unlock()
	if err != nil {
		return DTO{}, err
	}
	it = fresh
	e.log.Info("offline", it.ID, msg.New("offline.moved", "name", ItemName(it), "path", dst), nil)
	return e.restartItem(it), nil
}

// SelectionParams are offline.setSelection params. Base is the Selection the
// App showed when editing started.
type SelectionParams struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	Files     []string `json:"files"`
	BaseKind  string   `json:"baseKind"`
	BaseFiles []string `json:"baseFiles"`
}

// moveToTrash moves a path into the user's Trash (replaced in tests).
var moveToTrash = platform.MoveToTrash

// editedSelection applies an edit from base to requested to the stored
// Selection: entries that joined it since (local additions, merges) were
// never shown to the user and stay.
func editedSelection(requested, stored, base []string) []string {
	return selection.Merge(requested, selection.Uncovered(stored, base))
}

// SetSelection applies the user's edit of an item's Selection (from base to
// the requested one; entries that joined it meanwhile stay) and moves the
// deselected local parts to the Trash: kept in a partially selected folder,
// they would join the Selection again. The cloud is never touched: the new
// filters exclude the deselected paths before the next run, so their local
// removal is not synced.
func (e *Engine) SetSelection(ctx context.Context, p SelectionParams) (DTO, error) {
	it, err := e.Get(p.ID)
	if err != nil {
		return DTO{}, err
	}
	requested, err := selectionFromParams(p.Kind, p.Files)
	if err != nil {
		return DTO{}, err
	}
	base, err := selectionFromParams(p.BaseKind, p.BaseFiles)
	if err != nil {
		return DTO{}, err
	}
	old := selectionOf(it)
	next := editedSelection(requested, old, base)
	if slices.Equal(old, next) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.dtoLocked(it), nil
	}
	gone := selection.Uncovered(old, next)
	existing, err := e.st.OfflineItems()
	if err != nil {
		return DTO{}, err
	}
	others := slices.DeleteFunc(slices.Clone(existing), func(x store.OfflineItem) bool { return x.ID == it.ID })
	probe := it
	applySelection(&probe, next)
	if _, err := validateNew(probe, others, e.mountPoints(), e.paths); err != nil {
		return DTO{}, err
	}
	targets, err := deselectedLocal(it.StoragePath, gone, next)
	if err != nil {
		return DTO{}, api.Fail("offline.locationMissing", msg.New("offline.trashFailed", "detail", err))
	}
	e.stopItem(it.ID)
	e.mu.Lock()
	fresh, err := e.Get(it.ID)
	if err == nil {
		// Entries may have joined while the run stopped.
		next = editedSelection(requested, selectionOf(fresh), base)
		applySelection(&fresh, next)
		e.requestResyncLocked(&fresh)
		if err = e.st.UpdateOfflineItem(fresh); err == nil {
			err = WriteFilters(e.paths, fresh)
		}
	}
	e.mu.Unlock()
	if err != nil {
		e.restartItem(it)
		return DTO{}, err
	}
	var errs []error
	for _, t := range targets {
		if err := moveToTrash(t); err != nil {
			errs = append(errs, err)
			continue
		}
		removeEmptyParents(fresh.StoragePath, t, next, storageRoots(others))
	}
	if len(errs) > 0 {
		e.log.Warn("offline", it.ID, msg.New("offline.trashFailed", "detail", errs[0]), errorStrings(errs))
	}
	e.log.Info("offline", it.ID, msg.New("offline.selectionChanged", "name", ItemName(fresh)), gone)
	return e.restartItem(fresh), nil
}

// adjustSelectionLocked runs after a successful sync of a files item: what
// was created locally in a partially selected folder joins the Selection, and
// with prune, entries that no longer exist (on either side) leave it. It
// stores the new filters, requests a resync and reports whether it changed it.
func (e *Engine) adjustSelectionLocked(it *store.OfflineItem, prune bool) bool {
	if it.Kind != "files" {
		return false
	}
	existing, err := e.st.OfflineItems()
	if err != nil {
		return false
	}
	others := slices.DeleteFunc(existing, func(x store.OfflineItem) bool { return x.ID == it.ID })
	found, err := localAdditions(*it, ConflictMarker(e.label()), storageRoots(others))
	if err != nil {
		slog.Warn("offline: scan local additions", "item", it.ID, "err", err)
	}
	var added []string
	for _, rel := range found {
		probe := *it
		applySelection(&probe, []string{rel})
		if !slices.ContainsFunc(others, func(o store.OfflineItem) bool { return remoteOverlap(probe, o) }) {
			added = append(added, rel)
		}
	}
	var removed []string
	if prune {
		removed = missingLocal(it.StoragePath, it.Files)
	}
	kept := slices.DeleteFunc(slices.Clone(it.Files), func(f string) bool { return slices.Contains(removed, f) })
	if len(kept) == 0 && len(added) == 0 {
		removed = nil // a Selection is never empty
		kept = it.Files
	}
	if len(added) == 0 && len(removed) == 0 {
		return false
	}
	next := kept
	if len(added) > 0 {
		next = selection.Merge(kept, added)
	}
	probe := *it
	applySelection(&probe, next)
	if err := WriteFilters(e.paths, probe); err != nil {
		slog.Error("offline: write filters", "item", it.ID, "err", err)
		return false
	}
	*it = probe
	e.requestResyncLocked(it)
	name := ItemName(*it)
	if len(added) > 0 {
		e.log.Info("offline", it.ID, msg.New("offline.filesAdded", "count", len(added), "name", name), added)
	}
	if len(removed) > 0 {
		e.log.Info("offline", it.ID, msg.New("offline.selectionPruned", "count", len(removed), "name", name), removed)
	}
	return true
}

func (e *Engine) restartItem(it store.OfflineItem) DTO {
	e.mu.Lock()
	rt := e.itemRT(it.ID)
	rt.busy = false
	rt.dueChange(e.Now())
	rt.pendingPaths = map[string]bool{}
	d := e.dtoLocked(it)
	e.mu.Unlock()
	if e.Watch {
		e.startWatching(it)
	}
	e.pub.Publish("offline.status", d)
	e.poke()
	return d
}

// moveItem moves the local files: the whole folder, or each listed file. err
// means the data is not (completely) at dst; leftovers are sources that were
// copied but could not be deleted afterwards.
// roots are the Storage Locations of the other items; they are never removed.
func moveItem(it store.OfflineItem, dst string, roots []string) (leftovers []error, err error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	if it.Kind == "files" {
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return nil, err
		}
		for _, f := range it.Files {
			src := filepath.Join(it.StoragePath, f)
			if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
				continue
			}
			target := filepath.Join(dst, f)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return leftovers, err
			}
			left, err := movePath(src, target)
			if err != nil {
				return leftovers, err
			}
			if left != nil {
				leftovers = append(leftovers, left)
			}
			removeEmptyParents(it.StoragePath, src, nil, roots)
		}
		return leftovers, nil
	}
	if _, err := os.Lstat(dst); err == nil {
		// An empty target directory exists: replace it.
		if err := os.Remove(dst); err != nil {
			return nil, err
		}
	}
	left, err := movePath(it.StoragePath, dst)
	if left != nil {
		leftovers = append(leftovers, left)
	}
	return leftovers, err
}

// movePath renames, or copies (preserving modification times) and then
// deletes the source when the target is on another volume. A failure to
// delete the source is returned as leftover, not as err.
func movePath(src, dst string) (leftover, err error) {
	err = os.Rename(src, dst)
	if err == nil {
		return nil, nil
	}
	var le *os.LinkError
	if !errors.As(err, &le) || !isCrossDevice(le.Err) {
		return nil, err
	}
	if err := copyTree(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return nil, err
	}
	if err := os.RemoveAll(src); err != nil {
		return fmt.Errorf("remove %s: %w", src, err), nil
	}
	return nil, nil
}

func errorStrings(errs []error) []string {
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		out = append(out, e.Error())
	}
	return out
}

// storageRoots returns the Storage Locations of items.
func storageRoots(items []store.OfflineItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.StoragePath)
	}
	return out
}

func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func copyTree(src, dst string) error {
	var dirs []string
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case fi.IsDir():
			dirs = append(dirs, p)
			return os.MkdirAll(target, fi.Mode().Perm()|0o700)
		default:
			return copyFile(p, target, fi)
		}
	})
	if err != nil {
		return err
	}
	// Directory times last, after their contents were written.
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil {
			rel, _ := filepath.Rel(src, d)
			_ = os.Chtimes(filepath.Join(dst, rel), fi.ModTime(), fi.ModTime())
		}
	}
	return nil
}

func copyFile(src, dst string, fi os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

// Remove deletes an item. The cloud is never touched; the local copy goes to
// the Trash or stays.
func (e *Engine) Remove(ctx context.Context, id, localCopy string) error {
	it, err := e.Get(id)
	if err != nil {
		return err
	}
	if localCopy != "trash" && localCopy != "keep" {
		return api.Invalid("localCopy must be trash or keep")
	}
	e.stopItem(id)
	if localCopy == "trash" {
		existing, err := e.st.OfflineItems()
		if err != nil {
			e.restartItem(it)
			return err
		}
		roots := storageRoots(slices.DeleteFunc(existing, func(x store.OfflineItem) bool { return x.ID == id }))
		targets := []string{it.StoragePath}
		if it.Kind == "files" {
			targets = nil
			for _, f := range it.Files {
				targets = append(targets, filepath.Join(it.StoragePath, f))
			}
		}
		for _, t := range targets {
			if _, err := os.Lstat(t); err != nil {
				continue
			}
			if err := moveToTrash(t); err != nil {
				e.restartItem(it)
				return api.Fail("offline.locationMissing", msg.New("offline.trashFailed", "detail", err))
			}
			removeEmptyParents(it.StoragePath, t, nil, roots)
		}
	}
	_ = os.RemoveAll(e.paths.BisyncWorkdir(id))
	_ = os.Remove(e.paths.FiltersFile(id))
	if err := e.st.DeleteOfflineItem(id); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.rt, id)
	e.mu.Unlock()
	code := "offline.removedKept"
	if localCopy == "trash" {
		code = "offline.removedTrash"
	}
	e.log.Info("offline", id, msg.New(code, "name", ItemName(it)), nil)
	it.State = "removed"
	e.pub.Publish("offline.status", DTO{OfflineItem: it})
	return nil
}

// SyncNow queues a run that ignores the Pause Rules (keeps background
// priority and the bandwidth limit). An empty id means every item.
func (e *Engine) SyncNow(id string) error {
	items, err := e.st.OfflineItems()
	if err != nil {
		return err
	}
	found := false
	e.mu.Lock()
	for _, it := range items {
		if id != "" && it.ID != id {
			continue
		}
		found = true
		e.enqueueLocked(queued{itemID: it.ID, ignorePause: true})
	}
	e.mu.Unlock()
	if id != "" && !found {
		return api.Fail("offline.notFound", msg.New("offline.notFound", "id", id))
	}
	e.poke()
	return nil
}

// enqueueLocked adds or upgrades a queued run of an item.
func (e *Engine) enqueueLocked(q queued) {
	if q.migration == nil && e.itemRT(q.itemID).busy {
		return
	}
	for i := range e.queue {
		if e.queue[i].key() == q.key() {
			e.queue[i].ignorePause = e.queue[i].ignorePause || q.ignorePause
			e.queue[i].force = e.queue[i].force || q.force
			e.queue[i].maintenance = e.queue[i].maintenance && q.maintenance
			return
		}
	}
	if e.cur != nil && e.cur.q.key() == q.key() {
		// Running now: queue one more run afterwards.
		e.queue = append(e.queue, q)
		return
	}
	e.queue = append(e.queue, q)
}

// ConfirmMassDelete resolves a Mass-Delete Guard stop.
func (e *Engine) ConfirmMassDelete(ctx context.Context, id, action string) (DTO, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, err := e.Get(id)
	if err != nil {
		return DTO{}, err
	}
	switch action {
	case "delete":
		it.State, it.LastError = StatePending, ""
		if err := e.st.UpdateOfflineItem(it); err != nil {
			return DTO{}, err
		}
		e.enqueueLocked(queued{itemID: id, ignorePause: true, force: true})
		e.log.Info("offline", id, msg.New("offline.deletionsConfirmed", "name", ItemName(it)), nil)
	case "restore":
		it.State, it.LastError = StatePending, ""
		e.requestResyncLocked(&it)
		if err := e.st.UpdateOfflineItem(it); err != nil {
			return DTO{}, err
		}
		e.enqueueLocked(queued{itemID: id, ignorePause: true})
		e.log.Info("offline", id, msg.New("offline.deletionsRestored", "name", ItemName(it)), nil)
	default:
		return DTO{}, api.Invalid("action must be delete or restore")
	}
	d := e.dtoLocked(it)
	e.pub.Publish("offline.status", d)
	e.poke()
	return d, nil
}

// StatusForPaths returns Finder badge states.
func (e *Engine) StatusForPaths(pathsIn []string) (map[string]string, error) {
	items, err := e.st.OfflineItems()
	if err != nil {
		return nil, err
	}
	label := e.label()
	marker := ConflictMarker(label)
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]string, len(pathsIn))
	for _, p := range pathsIn {
		cp := filepath.Clean(p)
		// Storage Locations may nest (at their cloud path): the innermost
		// item that syncs the path decides.
		var it *store.OfflineItem
		for i := range items {
			sp := items[i].StoragePath
			if !paths.IsWithin(cp, sp) || (it != nil && len(sp) <= len(it.StoragePath)) {
				continue
			}
			rel := strings.TrimPrefix(cp, sp+"/")
			if cp == sp || Includes(items[i], rel) || strings.Contains(filepath.Base(rel), marker) {
				it = &items[i]
			}
		}
		if it == nil {
			out[p] = "none"
			continue
		}
		rt := e.rt[it.ID]
		pending := rt != nil && rt.pendingPaths[cp]
		root := cp == it.StoragePath
		switch {
		case strings.Contains(filepath.Base(cp), marker):
			out[p] = "conflict"
		case it.State == StateError && (root || pending):
			out[p] = "error"
		case pending || (it.State == StateSyncing && root):
			out[p] = "syncing"
		default:
			out[p] = "synced"
		}
	}
	return out, nil
}

// Runs lists the sync runs of an item.
func (e *Engine) Runs(itemID string, limit int) ([]store.SyncRun, error) {
	return e.st.Runs(itemID, limit)
}

// RunFiles lists the files of a run.
func (e *Engine) RunFiles(runID int64) ([]store.SyncRunFile, error) {
	return e.st.RunFiles(runID)
}

// PauseStatus returns the manual pause and the currently active rules.
// It evaluates the rules fresh without recording them, so the scheduler still
// notices (logs and publishes) the transition itself.
func (e *Engine) PauseStatus() PauseStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	ps := e.pauseStatusLocked()
	if rules := e.Eval.Evaluate(); rules != nil {
		ps.ActiveRules = rules
	} else {
		ps.ActiveRules = []pauserules.ActiveRule{}
	}
	ps.Effective = ps.ManualUntil != nil || len(ps.ActiveRules) > 0
	return ps
}

// SetPause sets (until/indefinite) or clears the manual pause.
func (e *Engine) SetPause(until *int64, indefinite bool) PauseStatus {
	e.mu.Lock()
	switch {
	case indefinite:
		t := time.Time{}
		e.manualUntil = &t
		e.log.Info("offline", "", msg.New("offline.pausedManually"), nil)
	case until != nil && *until > e.Now().UnixMilli():
		t := time.UnixMilli(*until)
		e.manualUntil = &t
		e.log.Info("offline", "", msg.New("offline.pausedUntil", "untilMs", *until), nil)
	default:
		e.manualUntil = nil
		e.log.Info("offline", "", msg.New("offline.resumed"), nil)
	}
	if e.manualUntil != nil && e.cur != nil && !e.cur.q.ignorePause {
		e.stopCurrentLocked(pauserules.RuleManual)
	}
	ps := e.pauseStatusLocked()
	e.publishPauseLocked()
	e.mu.Unlock()
	e.poke()
	return ps
}

// EnqueueMigration queues a Vault migration job (runs like a sync job).
func (e *Engine) EnqueueMigration(req *MigrationRequest) {
	e.mu.Lock()
	e.queue = append(e.queue, queued{migration: req, ignorePause: req.IgnorePause})
	e.mu.Unlock()
	e.poke()
}

// CancelMigration drops a queued migration or stops the running one without
// re-queuing it; its OnResult is not called. It reports whether the job was
// queued or running.
func (e *Engine) CancelMigration(jobID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := "m:" + jobID
	found := false
	e.queue = slices.DeleteFunc(e.queue, func(q queued) bool {
		if q.key() == key {
			found = true
			return true
		}
		return false
	})
	if r := e.cur; r != nil && r.q.key() == key && !r.canceled {
		r.canceled, found = true, true
		if !r.stopping { // a Pause Rule stop is already underway otherwise
			r.stopping = true
			go r.job.Stop(stopGrace)
		}
	}
	return found
}

// PauseForConnection pauses the items of a (locked) Vault connection.
func (e *Engine) PauseForConnection(connID, reason string) {
	items, _ := e.st.OfflineItems()
	for _, it := range items {
		if it.ConnectionID == connID {
			e.stopItem(it.ID)
			e.mu.Lock()
			if fresh, err := e.st.OfflineItem(it.ID); err == nil {
				e.setStateLocked(fresh, StatePaused, reason)
			}
			e.mu.Unlock()
		}
	}
}

// ResumeForConnection re-activates the items of an unlocked Vault.
func (e *Engine) ResumeForConnection(connID string) {
	items, _ := e.st.OfflineItems()
	for _, it := range items {
		if it.ConnectionID == connID {
			e.restartItem(it)
		}
	}
}

// sleepStopGrace bounds the clean stop before sleep so the worker is killed,
// if it must be, before macOS stops waiting for the acknowledgement.
const sleepStopGrace = platform.MaxSleepDelay - 5*time.Second

// sleepHold holds new jobs back after Sleep should the wake go unreported.
const sleepHold = 2 * time.Minute

// Sleep stops the running job cleanly before the Mac sleeps and returns once
// it ended (the caller holds the sleep back meanwhile). No job starts until
// Wake; the stopped one runs again first unless a Change Run waits (docs/adr/0015).
func (e *Engine) Sleep() {
	e.mu.Lock()
	e.asleepUntil = e.Now().Add(sleepHold)
	r := e.cur
	e.requeueCurrentLocked(StatePending, "", sleepStopGrace)
	e.mu.Unlock()
	if r == nil {
		return
	}
	select {
	case <-r.job.Done():
	case <-time.After(sleepStopGrace):
		r.job.Stop(0) // a stop with a longer grace was underway
	}
}

// HoldForRestart reports what keeps the Core from restarting for an update
// now: a running job or a running Studio Mode app (also with Studio Mode
// off). When nothing does, no further job starts, so the Core can stop.
func (e *Engine) HoldForRestart() (msg.Text, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur != nil {
		return msg.New("update.waitingForSync"), true
	}
	if app := e.Eval.StudioAppRunning(); app != "" {
		return msg.New("update.waitingForStudioApp", "app", app), true
	}
	e.restartHeld = true
	return msg.Text{}, false
}

// Wake marks every item for a remote check (wake, network regained).
func (e *Engine) Wake() {
	now := e.Now()
	items, _ := e.st.OfflineItems()
	e.mu.Lock()
	e.asleepUntil = time.Time{}
	for _, it := range items {
		rt := e.itemRT(it.ID)
		if rt.remote != nil && rt.remote.kind == remoteETag {
			rt.nextRemote = now
		} else {
			rt.dueMaintenance(now)
		}
	}
	e.mu.Unlock()
	e.poke()
}

// Stop ends the scheduler and stops the running job gracefully.
func (e *Engine) Stop() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	r := e.cur
	if r != nil {
		r.stopping = true
	}
	for id := range e.rt {
		e.stopWatchingLocked(id)
	}
	started := e.started
	e.mu.Unlock()
	close(e.quit)
	if r != nil {
		r.job.Stop(stopGrace)
	}
	if started {
		<-e.done
	}
}

// BandwidthChanged applies a new bandwidth limit to the running job.
func (e *Engine) BandwidthChanged() {
	rate := pauserules.BwLimit(e.settings().Bandwidth)
	e.mu.Lock()
	r := e.cur
	e.mu.Unlock()
	if r != nil && r.job != nil {
		_ = r.job.Send(sv.Command{Cmd: "bwlimit", Rate: rate})
	}
}
