package clip

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/btree"

	"github.com/beam-cloud/clip/pkg/common"
)

// storeFuncCache is a content cache with the given StoreContent.
type storeFuncCache func(chunks chan []byte, hash string) (string, error)

func (f storeFuncCache) StoreContent(chunks chan []byte, hash string, _ struct{ RoutingKey string }) (string, error) {
	return f(chunks, hash)
}

func (f storeFuncCache) GetContent(string, int64, int64, struct{ RoutingKey string }) ([]byte, error) {
	return nil, errors.New("not cached")
}

// endlessStorage has every file, at any size.
type endlessStorage struct{ mockRemoteClipStorage }

func (s *endlessStorage) ReadFile(_ *common.ClipNode, dest []byte, _ int64) (int, error) {
	return len(dest), nil
}

func newEndlessStorage() *endlessStorage {
	index := btree.New(func(a, b any) bool { return a.(*common.ClipNode).Path < b.(*common.ClipNode).Path })
	index.Set(&common.ClipNode{Path: "/", NodeType: common.DirNode, Attr: fuse.Attr{Ino: 1, Mode: fuse.S_IFDIR | 0755}})
	return &endlessStorage{mockRemoteClipStorage{metadata: &common.ClipArchiveMetadata{Index: index}}}
}

func cacheTestFile(cfs *ClipFileSystem, name string, size int64) {
	cfs.CacheFile(&FSNode{filesystem: cfs, clipNode: &common.ClipNode{Path: "/" + name, NodeType: common.FileNode, ContentHash: name, DataLen: size}})
}

// A container may end, and its image be unmounted, before the files it read
// are stored for the next one.
func TestFilesQueuedAtCloseAreStored(t *testing.T) {
	const files = 50
	var mu sync.Mutex
	stored := map[string]int{}
	storing, unmounted := make(chan struct{}, files), make(chan struct{})
	cfs, err := NewFileSystem(newEndlessStorage(), ClipFileSystemOpts{ContentCacheAvailable: true, ContentCache: storeFuncCache(func(chunks chan []byte, hash string) (string, error) {
		storing <- struct{}{}
		<-unmounted
		size := 0
		for chunk := range chunks {
			size += len(chunk)
		}
		mu.Lock()
		defer mu.Unlock()
		stored[hash] = size
		return hash, nil
	})})
	require.NoError(t, err)
	for i := range files {
		cacheTestFile(cfs, fmt.Sprint(i), 10)
	}
	<-storing
	require.NoError(t, cfs.Close())
	close(unmounted)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(stored) == files
	}, 10*time.Second, 5*time.Millisecond, "files queued when the image was unmounted were dropped")
	for name, size := range stored {
		require.Equal(t, 10, size, name)
	}
}

// A store that fails or has no use for the file leaves chunks behind. The
// goroutine that reads them must end, or it keeps the file system in memory.
func TestStoreThatReturnsEarlyReleasesTheFileSystem(t *testing.T) {
	const size = 5 << 25 // five chunks
	for name, store := range map[string]storeFuncCache{
		"fails": func(chan []byte, string) (string, error) {
			return "", errors.New("the cache host is gone")
		},
		"fails after a chunk": func(chunks chan []byte, _ string) (string, error) {
			<-chunks
			return "", errors.New("the cache host is gone")
		},
	} {
		t.Run(name, func(t *testing.T) {
			released := make(chan struct{})
			func() {
				storage := newEndlessStorage()
				runtime.SetFinalizer(storage, func(*endlessStorage) { close(released) })
				cfs, err := NewFileSystem(storage, ClipFileSystemOpts{ContentCacheAvailable: true, ContentCache: store})
				require.NoError(t, err)
				cacheTestFile(cfs, "large", size)
				require.NoError(t, cfs.Close())
			}()
			requireReleased(t, released)
		})
	}

	// A store may also return at once and leave a goroutine to empty chunks,
	// which ends when they are closed.
	t.Run("skips", func(t *testing.T) {
		drained := make(chan struct{})
		cfs, err := NewFileSystem(newEndlessStorage(), ClipFileSystemOpts{ContentCacheAvailable: true, ContentCache: storeFuncCache(func(chunks chan []byte, hash string) (string, error) {
			go func() {
				defer close(drained)
				for range chunks {
				}
			}()
			return hash, nil
		})})
		require.NoError(t, err)
		cacheTestFile(cfs, "large", size)
		require.NoError(t, cfs.Close())
		select {
		case <-drained:
		case <-time.After(10 * time.Second):
			t.Fatal("chunks were never closed")
		}
	})
}

// requireReleased waits for a finalizer to close released.
func requireReleased(t *testing.T, released <-chan struct{}) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		runtime.GC()
		select {
		case <-released:
			return
		case <-time.After(50 * time.Millisecond):
			require.True(t, time.Now().Before(deadline), "the file system is still in memory")
		}
	}
}
