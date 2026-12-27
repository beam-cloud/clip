//go:build linux

package clip

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/beam-cloud/clip/pkg/common"
)

// A worker mounts images for as long as it runs. One that is unmounted must
// leave nothing behind: its index and inodes are 100 MB for a large image.
func TestRealFuseUnmountReleasesTheFileSystem(t *testing.T) {
	requireRealFuse(t)
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), []byte("data"), 0644))
	archive := filepath.Join(t.TempDir(), "image.clip")
	require.NoError(t, NewClipArchiver().Create(ClipArchiverOptions{SourcePath: source, OutputFile: archive, ArchivePath: archive}))

	released := make(chan struct{})
	func() {
		metadata, err := NewClipArchiver().ExtractMetadata(archive)
		require.NoError(t, err)
		runtime.SetFinalizer(metadata, func(*common.ClipArchiveMetadata) { close(released) })
		mount := t.TempDir()
		start, _, server, err := MountArchive(MountOptions{ArchivePath: archive, MountPoint: mount, Metadata: metadata, Stateless: true})
		require.NoError(t, err)
		require.NoError(t, start())
		data, err := os.ReadFile(filepath.Join(mount, "file"))
		require.NoError(t, err)
		require.Equal(t, "data", string(data))
		require.NoError(t, server.Unmount())
	}()
	for deadline := time.Now().Add(10 * time.Second); ; {
		runtime.GC()
		select {
		case <-released:
			return
		case <-time.After(50 * time.Millisecond):
			require.True(t, time.Now().Before(deadline), "the unmounted file system is still in memory")
		}
	}
}
