// Package worker is the job runner executed as "cloudwire-core worker". It
// reads its job from stdin, reports on stdout (JSON lines) and logs rclone
// JSON lines on stderr.
package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rclone/rclone/cmd/bisync"
	"github.com/rclone/rclone/fs"
	fslog "github.com/rclone/rclone/fs/log"

	"github.com/DonMikone/CloudWire/core/internal/identity"
	"github.com/DonMikone/CloudWire/core/internal/mounts"
	"github.com/DonMikone/CloudWire/core/internal/paths"
	"github.com/DonMikone/CloudWire/core/internal/platform"
	"github.com/DonMikone/CloudWire/core/internal/rcl"
	sv "github.com/DonMikone/CloudWire/core/internal/supervisor"
)

type emitter struct {
	mu sync.Mutex
	w  io.Writer
}

func (e *emitter) emit(m sv.Msg) {
	b, _ := json.Marshal(m)
	e.mu.Lock()
	defer e.mu.Unlock()
	_, _ = e.w.Write(append(b, '\n'))
}

// Run executes one job and returns the process exit code.
func Run(stdin io.Reader, stdout, stderr io.Writer, p paths.Paths) int {
	in := bufio.NewReaderSize(stdin, 64<<10)
	line, err := in.ReadBytes('\n')
	if err != nil {
		fmt.Fprintln(stderr, "worker: no job on stdin:", err)
		return 2
	}
	var start sv.Start
	if err := json.Unmarshal(line, &start); err != nil {
		fmt.Fprintln(stderr, "worker: bad job:", err)
		return 2
	}
	job := start.Job
	out := &emitter{w: stdout}
	fail := func(err error) int {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	if job.Background {
		if err := platform.SetBackgroundPriority(); err != nil {
			return fail(err)
		}
	}
	if err := rcl.Init(p.RcloneConf, start.Secrets.ConfigPass, rcl.Options{JSONLog: true, CacheDir: p.CacheDir}); err != nil {
		return fail(err)
	}
	setupLogging(stderr, job.LogLevel)

	cmds := make(chan sv.Command, 8)
	go func() {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			var c sv.Command
			if json.Unmarshal(sc.Bytes(), &c) == nil {
				cmds <- c
			}
		}
		// stdin EOF: the supervisor is gone or wants us to stop.
		cmds <- sv.Command{Cmd: "stop"}
		close(cmds)
	}()
	out.emit(sv.Msg{Type: "ready"})

	switch job.Type {
	case sv.JobMount:
		return runMount(job, cmds, out)
	case sv.JobBisync:
		return runBisync(job, cmds, out)
	case sv.JobVaultMigrate:
		return runMigrate(job, cmds, out)
	default:
		return fail(fmt.Errorf("unknown job type %q", job.Type))
	}
}

// setupLogging routes every rclone log record as a JSON line to stderr,
// including records bisync captures for its own report.
func setupLogging(stderr io.Writer, level string) {
	var mu sync.Mutex
	fslog.Handler.SetOutput(func(slog.Level, string) {})
	fslog.Handler.AddOutput(true, func(_ slog.Level, text string) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(stderr, text)
	})
	if level == "" {
		level = "INFO"
	}
	_, _ = rcl.Call("options/set", map[string]any{"main": map[string]any{"LogLevel": level}})
}

func applyBwLimit(rate string) {
	if rate == "" {
		return
	}
	if _, err := rcl.Call("core/bwlimit", map[string]any{"rate": rate}); err != nil {
		slog.Error("bwlimit", "rate", rate, "err", err)
	}
}

// ---- Mount ----

func runMount(job sv.Job, cmds <-chan sv.Command, out *emitter) int {
	if job.Mount == nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: "missing mount job"})
		return 1
	}
	params := job.Mount.Params
	if err := exactCase(params); err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	if job.Mount.Serve {
		return runNFSMount(job.Mount, cmds, out)
	}
	mountPoint, _ := params["mountPoint"].(string)
	if _, err := rcl.Call("mount/mount", params); err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	out.emit(sv.Msg{Type: "mounted", MountPoint: mountPoint})
	return serveMount(mountPoint, cmds, out, func() error {
		_, err := rcl.Call("mount/unmount", map[string]any{"mountPoint": mountPoint})
		return err
	}, func() bool { return mountListed(mountPoint) })
}

// exactCase makes the VFS look names up exactly when the cloud itself
// distinguishes case, unless the Mount sets the option (docs/adr/0017).
func exactCase(params map[string]any) error {
	if _, set := params["vfs_case_insensitive"]; set {
		return nil
	}
	var info struct{ Features map[string]bool }
	if err := rcl.CallInto("operations/fsinfo", map[string]any{"fs": params["fs"]}, &info); err != nil {
		return err
	}
	if !info.Features["CaseInsensitive"] {
		params["vfs_case_insensitive"] = false
	}
	return nil
}

// runNFSMount serves NFS on the fixed port and attaches the mount point
// unless the kernel mount from a previous worker is still there.
func runNFSMount(m *sv.MountJob, cmds <-chan sv.Command, out *emitter) int {
	params := map[string]any{}
	for k, v := range m.Params {
		params[k] = v
	}
	params["type"] = "nfs"
	params["addr"] = fmt.Sprintf("localhost:%d", m.Port)
	var started struct {
		ID string `json:"id"`
	}
	if err := rcl.CallInto("serve/start", params, &started); err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	stopServer := func() { _, _ = rcl.Call("serve/stop", map[string]any{"id": started.ID}) }
	// Finder names the volume's server after the host (ADR 0009). The record
	// lives as long as this worker, also when it only takes over an existing
	// kernel mount, in case the NFS client resolves the host again.
	host := mounts.NFSHost(m.MountPoint)
	release, regErr := platform.RegisterLoopbackHost(host)
	if regErr == nil {
		defer release()
	}
	var warning string
	if !mounts.IsMounted(m.MountPoint) {
		if regErr != nil {
			warning = regErr.Error()
			host = "localhost"
		}
		args := []string{"-t", "nfs", "-o", fmt.Sprintf("port=%d", m.Port), "-o", fmt.Sprintf("mountport=%d", m.Port), "-o", "tcp"}
		for _, o := range m.MountOptions {
			args = append(args, "-o", o)
		}
		args = append(args, host+":/", m.MountPoint)
		// Disclaimed: mount must not inherit our (missing) Network Volumes consent.
		if b, err := platform.RunDisclaimed(60*time.Second, "/sbin/mount", args...); err != nil {
			stopServer()
			out.emit(sv.Msg{Type: "result", Status: sv.StatusError,
				Error: fmt.Sprintf("mount failed: %v: %s", err, strings.TrimSpace(string(b)))})
			return 1
		}
	}
	out.emit(sv.Msg{Type: "mounted", MountPoint: m.MountPoint, Error: warning})
	return serveMount(m.MountPoint, cmds, out, func() error {
		// The server is still running, so the system NFS client detaches quickly.
		err := forceUnmount(m.MountPoint)
		stopServer()
		return err
	}, func() bool { return mounts.IsMounted(m.MountPoint) })
}

func forceUnmount(mountPoint string) error {
	if !mounts.IsMounted(mountPoint) {
		return nil
	}
	return mounts.ForceUnmount(mountPoint)
}

// vfsCall runs a VFS rc call of a Mount (replaced in tests).
var vfsCall = func(method string, in map[string]any) (json.RawMessage, error) {
	var out json.RawMessage
	err := rcl.CallInto(method, in, &out)
	return out, err
}

// serveMount answers commands until stop/EOF or until the volume is ejected.
// rclone holds a directory lock during cloud listings, so VFS calls never run
// on this loop: stop, eject detection and ping must stay responsive.
func serveMount(mountPoint string, cmds <-chan sv.Command, out *emitter, unmount func() error, attached func() bool) int {
	check := time.NewTicker(5 * time.Second)
	defer check.Stop()
	forgets := make(chan string, 64)
	defer close(forgets)
	go func() {
		for dir := range forgets {
			in := map[string]any{}
			if dir != "" {
				in["dir"] = dir
			}
			_, _ = vfsCall("vfs/forget", in)
		}
	}()
	var statsBusy atomic.Bool
	for {
		select {
		case c, ok := <-cmds:
			if !ok || c.Cmd == "stop" {
				if err := unmount(); err != nil {
					out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped, Error: err.Error()})
					return 1
				}
				out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped})
				return 0
			}
			switch c.Cmd {
			case "ping":
				out.emit(sv.Msg{Type: "pong"})
			case "stats":
				if !statsBusy.CompareAndSwap(false, true) {
					continue // a stats call is already running
				}
				go func() {
					defer statsBusy.Store(false)
					st, err := vfsCall("vfs/stats", nil)
					if err != nil {
						st, _ = json.Marshal(map[string]string{"error": err.Error()})
					}
					out.emit(sv.Msg{Type: "stats", VFS: st})
				}()
			case "forget":
				// A dropped hint only delays a listing refresh until it expires.
				select {
				case forgets <- c.Dir:
				default:
				}
			}
		case <-check.C:
			// Detect an unmount done outside CloudWire (Finder "Eject").
			if !attached() {
				out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped, Error: "ejected"})
				return 0
			}
		}
	}
}

func mountListed(mountPoint string) bool {
	var res struct {
		MountPoints []struct {
			MountPoint string `json:"MountPoint"`
		} `json:"mountPoints"`
	}
	if err := rcl.CallInto("mount/listmounts", nil, &res); err != nil {
		return true
	}
	for _, m := range res.MountPoints {
		if m.MountPoint == mountPoint {
			return true
		}
	}
	return false
}

// ---- Bisync ----

func runBisync(job sv.Job, cmds <-chan sv.Command, out *emitter) int {
	var params map[string]any
	if err := json.Unmarshal(job.Bisync, &params); err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: "bad bisync params: " + err.Error()})
		return 1
	}
	applyBwLimit(job.BwLimit)
	// Local files a sync replaces or deletes go to the Trash (docs/adr/0014).
	bisync.LocalTrash = platform.MoveToTrash
	id := job.Identity
	if id != nil {
		out.emit(sv.Msg{Type: "phase", Phase: sv.PhaseRenames})
		next, ok := runRenames(id, cmds, out)
		if !ok {
			return 0
		}
		if len(next.Bisync) > 0 {
			params = nil
			if err := json.Unmarshal(next.Bisync, &params); err != nil {
				out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: "bad bisync params: " + err.Error()})
				return 1
			}
		}
		if next.Identity != nil {
			id = next.Identity
		}
	}
	params["_async"] = true
	out.emit(sv.Msg{Type: "phase", Phase: sv.PhaseListing})
	jobID, err := startAsync("sync/bisync", params)
	if err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	st, err := waitJob(jobID, cmds, out, gracefulStop)
	if err != nil {
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: err.Error()})
		return 1
	}
	res := sv.Msg{Type: "result", Stats: st.stats}
	switch {
	case st.Success:
		res.Status = sv.StatusOK
		if id != nil {
			out.emit(sv.Msg{Type: "phase", Phase: sv.PhaseFinishing})
			workdir, _ := params["workdir"].(string)
			if err := captureIdentity(id, workdir); err != nil {
				fs.Infof(nil, "identity snapshot: %v", err)
			}
		}
	case IsMassDelete(st.Error):
		res.Status, res.Error = sv.StatusMassDelete, st.Error
	default:
		res.Status, res.Error = sv.StatusError, st.Error
	}
	out.emit(res)
	return 0
}

// runRenames detects and applies the renames of an Offline Item before its
// sync (package identity), reports them and waits for the engine's
// "continue", which may carry params changed by the renames. false means the
// job ended with its result already emitted.
func runRenames(id *sv.IdentityJob, cmds <-chan sv.Command, out *emitter) (sv.Command, bool) {
	ctx, cancel := context.WithCancel(jobContext())
	defer cancel()
	stop := make(chan struct{})
	type found struct {
		renames   []sv.Rename
		collision string
		err       error
	}
	done := make(chan found, 1)
	go func() {
		cloud, err := identity.NewCloud(ctx, id)
		if err != nil {
			done <- found{err: err}
			return
		}
		ops, renames, collision, err := identity.Detect(ctx, id, cloud)
		if err == nil && collision == "" {
			// A started move always completes; stop only acts between moves.
			err = identity.Apply(jobContext(), cloud, ops, stop)
		}
		done <- found{renames, collision, err}
	}()
	stopped := false
	var f found
	for waiting := true; waiting; {
		select {
		case c, ok := <-cmds:
			if !ok {
				cmds = nil
				continue
			}
			switch c.Cmd {
			case "stop":
				if !stopped {
					stopped = true
					close(stop)
					cancel()
				}
			case "bwlimit":
				applyBwLimit(c.Rate)
			case "stats":
				out.emit(sv.Msg{Type: "stats"})
			}
		case f = <-done:
			waiting = false
		}
	}
	switch {
	case stopped || errors.Is(f.err, identity.ErrStopped):
		// Moves done so far are found again (as renames on both sides) next run.
		out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped})
		return sv.Command{}, false
	case f.err != nil:
		out.emit(sv.Msg{Type: "result", Status: sv.StatusError, Error: f.err.Error()})
		return sv.Command{}, false
	case f.collision != "":
		out.emit(sv.Msg{Type: "result", Status: sv.StatusCollision, Error: f.collision})
		return sv.Command{}, false
	}
	out.emit(sv.Msg{Type: "renames", Renames: f.renames})
	for c := range cmds {
		switch c.Cmd {
		case "continue":
			return c, true
		case "stop":
			out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped})
			return sv.Command{}, false
		case "bwlimit":
			applyBwLimit(c.Rate)
		case "stats":
			out.emit(sv.Msg{Type: "stats"})
		}
	}
	out.emit(sv.Msg{Type: "result", Status: sv.StatusStopped})
	return sv.Command{}, false
}

// captureIdentity records the item's identities after a successful sync.
func captureIdentity(id *sv.IdentityJob, workdir string) error {
	ctx := jobContext()
	cloud, err := identity.NewCloud(ctx, id)
	if err != nil {
		return err
	}
	return identity.Capture(ctx, id, cloud, workdir)
}

// IsMassDelete reports whether a bisync error is one of its safety aborts that
// need the user's decision (rclone cmd/bisync/operations.go).
func IsMassDelete(errText string) bool {
	return strings.Contains(errText, "too many deletes") || strings.Contains(errText, "all files were changed")
}

// gracefulStop lets rclone's bisync shut down gracefully: it handles SIGINT
// through lib/atexit (cancel transfers in flight, keep the journal and the
// listings consistent; docs/adr/0014).
func gracefulStop() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
}

func startAsync(method string, params map[string]any) (int64, error) {
	var res struct {
		JobID int64 `json:"jobid"`
	}
	if err := rcl.CallInto(method, params, &res); err != nil {
		return 0, err
	}
	return res.JobID, nil
}

type jobState struct {
	Finished bool   `json:"finished"`
	Success  bool   `json:"success"`
	Error    string `json:"error"`
	stats    json.RawMessage
}

type coreStats struct {
	Bytes      int64    `json:"bytes"`
	TotalBytes int64    `json:"totalBytes"`
	Transfers  int64    `json:"transfers"`
	ETA        *float64 `json:"eta"`
}

// waitJob polls an async rc job every 2 s, reports progress and handles
// stdin commands until the job finishes.
func waitJob(jobID int64, cmds <-chan sv.Command, out *emitter, stop func()) (jobState, error) {
	group := fmt.Sprintf("job/%d", jobID)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	stopping := false
	for {
		select {
		case c, ok := <-cmds:
			if !ok {
				cmds = nil
				continue
			}
			switch c.Cmd {
			case "stop":
				if !stopping {
					stopping = true
					stop()
				}
			case "bwlimit":
				applyBwLimit(c.Rate)
			case "stats":
				var st json.RawMessage
				_ = rcl.CallInto("core/stats", map[string]any{"group": group}, &st)
				out.emit(sv.Msg{Type: "stats", Stats: st})
			}
		case <-tick.C:
			var js jobState
			if err := rcl.CallInto("job/status", map[string]any{"jobid": jobID}, &js); err != nil {
				return js, err
			}
			var raw json.RawMessage
			_ = rcl.CallInto("core/stats", map[string]any{"group": group}, &raw)
			var cs coreStats
			_ = json.Unmarshal(raw, &cs)
			if js.Finished {
				js.stats = raw
				return js, nil
			}
			out.emit(sv.Msg{Type: "progress", Bytes: cs.Bytes, TotalBytes: cs.TotalBytes, Transfers: cs.Transfers, ETA: cs.ETA})
		}
	}
}

// ---- helpers shared with vault migration ----

func jobContext() context.Context { return context.Background() }
