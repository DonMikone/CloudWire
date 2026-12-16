# Vendored go-nfs fork

This is go-nfs **v0.0.4** (source from `github.com/willscott/go-nfs`,
license Apache-2.0, see `LICENSE`), vendored as an unpruned subtree and
patched locally by CloudWire (see `docs/adr/0016-go-nfs-fork.md`).
rclone's NFS server, which serves CloudWire's NFS Mounts, is built on it.

## Local patches

1. **`nfs_oncreate.go`, `nfs_exclusive.go` — NFSv3 EXCLUSIVE CREATE
   (RFC 1813 §3.3.8).** Upstream answers every EXCLUSIVE CREATE with
   NFS3ERR_NOTSUPP; the macOS client then falls back to an unchecked
   create, so `O_EXCL` no longer protects an existing file from being
   truncated. The patch creates the file, remembers the client's
   verifier in memory for two minutes, answers a retransmission with the
   same verifier as success (without truncating) and any other create
   of an existing name with NFS3ERR_EXIST.
   Upstream issue: https://github.com/willscott/go-nfs/issues/XXXX
   (filed by CloudWire; number recorded when the fork is published).

2. **`handler.go`, `nfs_onrename.go` — optional `HandleRenamer`.**
   RENAME invalidated the renamed object's handle, so the client kept a
   stale handle for an item it had just moved. A handler implementing
   the new optional `HandleRenamer` interface now points the old handle
   at the new path; other handlers keep the invalidate behavior.
   Upstream issue: https://github.com/willscott/go-nfs/issues/XXXX
   (filed by CloudWire; number recorded when the fork is published).

All patches carry a `// CloudWire patch (see docs/adr/0016):` comment
marker so an upstream upgrade can reapply them mechanically.

## Upgrading

Replace the tree with the new upstream release, reapply the patches
(marked with `// CloudWire patch (see docs/adr/0016):`), update this
README, and keep both `replace` directives pointing here: the one in
`core/go.mod` and the one in `core/third_party/rclone/go.mod`.
