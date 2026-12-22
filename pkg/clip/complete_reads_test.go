package clip

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/beam-cloud/clip/pkg/common"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stretchr/testify/require"
)

func TestReadsShareViewFilesUpToALimit(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	for _, name := range []string{"a", "b", "c"} {
		require.NoError(t, os.WriteFile(path(name), bytes.Repeat([]byte(name), 8192), 0644))
	}
	files := newViewFiles(2)
	read := func(name string) *viewFile {
		dest := make([]byte, 8192)
		require.NoError(t, files.ReadAt(path(name), dest, 0))
		require.Equal(t, bytes.Repeat([]byte(name), 8192), dest)
		file, err := files.open(path(name))
		require.NoError(t, err)
		return file
	}

	a, b := read("a"), read("b")
	require.Same(t, a, read("a"))
	read("c")
	require.Len(t, files.files, 2)
	_, err := b.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "the file read longest ago makes room")
	require.Same(t, a, read("a"))

	// Files are evicted and closed while others read them.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dest := make([]byte, 4096)
			for n := range 500 {
				name := []string{"a", "b", "c"}[(i+n)%3]
				if err := files.ReadAt(path(name), dest, 4096); err != nil {
					require.ErrorIs(t, err, os.ErrClosed)
				} else {
					require.Equal(t, bytes.Repeat([]byte(name), 4096), dest)
				}
			}
		}()
	}
	wg.Wait()
	require.LessOrEqual(t, len(files.files), 2)
	require.NoError(t, files.Close())
	require.Empty(t, files.files)
}

func TestViewFileThatIsTooShortIsReopened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "layer")
	require.NoError(t, os.WriteFile(path, []byte("cut o"), 0644))
	files := newViewFiles(2)
	dest := make([]byte, 7)
	require.Error(t, files.ReadAt(path, dest, 0))

	replaced := path + ".new"
	require.NoError(t, os.WriteFile(replaced, []byte("cut off"), 0644))
	require.NoError(t, os.Rename(replaced, path))
	require.NoError(t, files.ReadAt(path, dest, 0))
	require.Equal(t, "cut off", string(dest))
}

// No source may pass a short answer on: the kernel takes one for the end of
// the file, for every container on the worker.
func TestShortReadIsAnError(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	_, node, _, _ := newLegacyLocalCacheTestFS(t, data)
	node.filesystem.contentCacheAvailable = false
	node.filesystem.storage = &mockRemoteClipStorage{metadata: node.filesystem.storage.Metadata(), data: data[:600]}

	result, errno := node.Read(context.Background(), newClipFileHandle(node), make([]byte, 1000), 0)
	require.Equal(t, syscall.EIO, errno)
	require.Nil(t, result)

	result, errno = node.Read(context.Background(), newClipFileHandle(node), make([]byte, 4096), 0)
	require.Equal(t, syscall.EIO, errno)
	require.Nil(t, result)
}

type slowStorage struct {
	mockRemoteClipStorage
	delay time.Duration
}

func (s *slowStorage) ReadFileContext(ctx context.Context, node *common.ClipNode, dest []byte, offset int64) (int, error) {
	select {
	case <-time.After(s.delay):
		return s.ReadFile(node, dest, offset)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func newSlowFS(t *testing.T, data []byte, delay time.Duration) *FSNode {
	t.Helper()
	_, node, _, _ := newLegacyLocalCacheTestFS(t, data)
	node.clipNode.Remote = &common.RemoteRef{ULength: int64(len(data))}
	node.filesystem.storage = &slowStorage{
		mockRemoteClipStorage: mockRemoteClipStorage{metadata: node.filesystem.storage.Metadata(), data: data},
		delay:                 delay,
	}
	return node
}

func TestSignalDoesNotFailARead(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("requires /proc")
	}
	data := []byte("read in full")
	node := newSlowFS(t, data, 600*time.Millisecond)

	cancelled := make(chan struct{})
	close(cancelled)
	ctx := &fuse.Context{Caller: fuse.Caller{Pid: uint32(os.Getpid())}, Cancel: cancelled}
	result, errno := node.Read(ctx, newClipFileHandle(node), make([]byte, 4096), 0)
	require.Equal(t, fs.OK, errno)
	read, _ := result.Bytes(nil)
	require.Equal(t, data, read)

	exited := exec.Command("true")
	require.NoError(t, exited.Run())
	node = newSlowFS(t, data, time.Minute)
	started := time.Now()
	ctx.Pid = uint32(exited.Process.Pid)
	_, errno = node.Read(ctx, newClipFileHandle(node), make([]byte, 4096), 0)
	require.Equal(t, syscall.EIO, errno)
	require.Less(t, time.Since(started), 10*time.Second, "nobody waits for this read any more")
}
