//go:build unix

package nfs

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nfs "github.com/willscott/go-nfs"
	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
)

// CloudWire patch (see docs/adr/0016): a client keeps using the handle of
// an object it renamed, so RENAME must not leave it stale.
func TestRenameKeepsHandle(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tmp, "dir"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "dir", "file.txt"), []byte("hello"), 0644))

	f, err := fs.NewFs(ctx, tmp)
	require.NoError(t, err)
	vfsOpt := vfscommon.Opt
	vfsOpt.CacheMode = vfscommon.CacheModeFull
	V := vfs.New(ctx, f, &vfsOpt)
	t.Cleanup(V.Shutdown)

	handler, err := NewHandler(ctx, V, &Options{HandleCache: cacheDisk, HandleCacheDir: t.TempDir()})
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = nfs.Serve(listener, handler) }()

	c, err := rpc.DialTCP(listener.Addr().Network(), listener.Addr().String(), false)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	mounter := nfsc.Mount{Client: c}
	target, err := mounter.Mount("/", rpc.AuthNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mounter.Unmount() })

	// (a) a renamed file keeps its handle
	_, fh, err := target.Lookup("/dir/file.txt")
	require.NoError(t, err)
	require.NoError(t, target.Rename("/dir/file.txt", "/dir/moved.txt"))
	attr, err := target.GetAttr(fh)
	require.NoError(t, err, "renamed file's handle went stale")
	assert.Equal(t, uint64(5), attr.Filesize)

	// (b) a renamed directory keeps its handle
	_, dfh, err := target.Lookup("/dir")
	require.NoError(t, err)
	require.NoError(t, target.Rename("/dir", "/dir2"))
	attr, err = target.GetAttr(dfh)
	require.NoError(t, err, "renamed directory's handle went stale")
	assert.Equal(t, uint32(nfsc.NF3Dir), attr.Type)

	// (c) remove still invalidates the handle
	_, fh2, err := target.Lookup("/dir2/moved.txt")
	require.NoError(t, err)
	require.NoError(t, target.Remove("/dir2/moved.txt"))
	_, err = target.GetAttr(fh2)
	assert.Error(t, err)
}
