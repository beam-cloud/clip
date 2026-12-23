//go:build linux

package clip

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/hanwen/go-fuse/v2/splice"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Files of every size around the ones that fill a pipe (a power of two of
// pages, and the page of the header) at offsets that are not page-aligned, as
// in a tar. A pipe that is one page too small once cut them off for every
// container on the worker.
func TestRealFuseReadsEveryByte(t *testing.T) {
	requireRealFuse(t)
	source := t.TempDir()
	files := map[string][]byte{}
	for pages := 8; pages <= 512; pages *= 2 {
		for _, size := range []int{(pages-2)*4096 + 1, (pages-1)*4096 - 230, (pages - 1) * 4096, (pages - 1) * 4096 * 3, pages*4096 - 1} {
			data := make([]byte, size)
			_, _ = rand.Read(data)
			name := fmt.Sprintf("%04d-pages-%08d", pages, size)
			files[name] = data
			require.NoError(t, os.WriteFile(filepath.Join(source, name), data, 0644))
		}
	}
	archive := filepath.Join(t.TempDir(), "image.clip")
	require.NoError(t, NewClipArchiver().Create(ClipArchiverOptions{SourcePath: source, OutputFile: archive, ArchivePath: archive}))

	for name, data := range files {
		splice.ClearSplicePool() // as in a worker that has just started
		mount := t.TempDir()
		start, _, server, err := MountArchive(MountOptions{ArchivePath: archive, MountPoint: mount, Stateless: true})
		require.NoError(t, err)
		require.NoError(t, start())
		require.NoError(t, server.WaitMount())

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range cap(errs) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := os.ReadFile(filepath.Join(mount, name))
				if err != nil || !bytes.Equal(got, data) {
					errs <- fmt.Errorf("%s: read %d of %d bytes: %v", name, len(got), len(data), err)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		file, err := os.Open(filepath.Join(mount, name))
		require.NoError(t, err)
		mapped, err := unix.Mmap(int(file.Fd()), 0, len(data), unix.PROT_READ, unix.MAP_PRIVATE)
		require.NoError(t, err)
		if fault := readMapped(mapped, data); fault != nil {
			t.Errorf("%s: %v", name, fault)
		}
		require.NoError(t, unix.Munmap(mapped))
		require.NoError(t, file.Close())
		require.NoError(t, server.Unmount())
	}
}

// FUSE can only lower the read-ahead that a mount starts with.
func TestRealFuseReadsAhead(t *testing.T) {
	requireRealFuse(t)
	source, mount := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), make([]byte, 100), 0644))
	archive := filepath.Join(t.TempDir(), "image.clip")
	require.NoError(t, NewClipArchiver().Create(ClipArchiverOptions{SourcePath: source, OutputFile: archive, ArchivePath: archive}))
	start, _, server, err := MountArchive(MountOptions{ArchivePath: archive, MountPoint: mount, Stateless: true})
	require.NoError(t, err)
	require.NoError(t, start())
	t.Cleanup(func() { _ = server.Unmount() })

	var stat unix.Stat_t
	require.NoError(t, unix.Stat(mount, &stat))
	kb, err := os.ReadFile(fmt.Sprintf("/sys/class/bdi/%d:%d/read_ahead_kb", unix.Major(stat.Dev), unix.Minor(stat.Dev)))
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(readAhead>>10), strings.TrimSpace(string(kb)))
}

// A process that gets signals all the time still reads its mapped files, and
// one that is killed does not wait for a slow read.
func TestRealFuseReadsThroughSignals(t *testing.T) {
	requireRealFuse(t)
	data := make([]byte, 5*4096+100)
	_, _ = rand.Read(data)
	reader, output := startMappedReader(t, mountSlowFS(t, data, 700*time.Millisecond))

	exited := make(chan error, 1)
	go func() { exited <- reader.Wait() }()
	deadline := time.After(time.Minute)
	for {
		select {
		case err := <-exited:
			require.NoError(t, err)
			require.True(t, bytes.Equal(data, output.Bytes()))
			return
		case <-deadline:
			_ = reader.Process.Kill()
			t.Fatal("the read never ended")
		case <-time.After(20 * time.Millisecond):
			_ = reader.Process.Signal(syscall.SIGURG) // the Go runtime handles and ignores it
		}
	}
}

func TestRealFuseKilledReaderDoesNotWait(t *testing.T) {
	requireRealFuse(t)
	reader, _ := startMappedReader(t, mountSlowFS(t, make([]byte, 8192), 30*time.Second))
	time.Sleep(2 * time.Second)
	started := time.Now()
	require.NoError(t, reader.Process.Kill())
	require.Error(t, reader.Wait())
	require.Less(t, time.Since(started), 5*time.Second)
}

const readMappedEnv = "CLIP_TEST_READ_MAPPED"

// The reader is a process of its own: one that waits for its own FUSE server
// cannot be killed. It reads page by page, on the thread that gets its signals.
func init() {
	path := os.Getenv(readMappedEnv)
	if path == "" {
		return
	}
	file, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	info, err := file.Stat()
	if err != nil {
		panic(err)
	}
	mapped, err := unix.Mmap(int(file.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	if err := unix.Madvise(mapped, unix.MADV_RANDOM); err != nil {
		panic(err)
	}
	_, _ = os.Stdout.Write(bytes.Clone(mapped))
	os.Exit(0)
}

func startMappedReader(t *testing.T, mount string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	output := &bytes.Buffer{}
	reader := exec.Command(os.Args[0])
	reader.Env = append(os.Environ(), readMappedEnv+"="+filepath.Join(mount, "file.txt"))
	reader.Stdout = output
	require.NoError(t, reader.Start())
	return reader, output
}

func requireRealFuse(t *testing.T) {
	t.Helper()
	if os.Getenv("CLIP_REAL_FUSE_TESTS") != "1" {
		t.Skip("requires privileged Linux FUSE")
	}
}

func mountSlowFS(t *testing.T, data []byte, delay time.Duration) string {
	t.Helper()
	node := newSlowFS(t, data, delay)
	root, err := node.filesystem.Root()
	require.NoError(t, err)
	mount := t.TempDir()
	server, err := fuse.NewServer(fs.NewNodeFS(root, immutableFilesystemOptions()), mount, &fuse.MountOptions{DirectMount: true, DisableSplice: true})
	require.NoError(t, err)
	go server.Serve()
	require.NoError(t, server.WaitMount())
	t.Cleanup(func() { require.NoError(t, server.Unmount()) })
	return mount
}

func readMapped(mapped, want []byte) (err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if fault := recover(); fault != nil {
			err = fmt.Errorf("mapped read faulted: %v", fault)
		}
	}()
	if !bytes.Equal(mapped, want) {
		return fmt.Errorf("mapped bytes differ")
	}
	return nil
}
