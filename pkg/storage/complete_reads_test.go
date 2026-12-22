package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/beam-cloud/clip/pkg/common"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/btree"
)

func init() {
	readRetryBudget = 0 // Failing tests stop after the first attempts.
}

type damagedLayerFixture struct {
	storage *OCIClipStorage
	node    *common.ClipNode
	data    []byte
	path    string
	fetches *atomic.Int32
}

// newDamagedLayerFixture has a one-file layer whose index says the file is
// indexed bytes long.
func newDamagedLayerFixture(t *testing.T, indexed int) *damagedLayerFixture {
	t.Helper()
	data := make([]byte, 64<<10)
	_, err := rand.Read(data)
	require.NoError(t, err)
	digest := v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(data[:32])}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	node := &common.ClipNode{Path: "/file", NodeType: common.FileNode, Remote: &common.RemoteRef{
		LayerDigest: digest.String(), ULength: int64(indexed),
	}}
	index := btree.New(func(a, b interface{}) bool { return a.(*common.ClipNode).Path < b.(*common.ClipNode).Path })
	index.Set(node)
	metadata := &common.ClipArchiveMetadata{Index: index, StorageInfo: &common.OCIStorageInfo{
		DecompressedHashByLayer: map[string]string{digest.String(): hash},
	}}

	fetches := &atomic.Int32{}
	compressed := createGzipData(t, data)
	original := fetchOCILayerByDigest
	fetchOCILayerByDigest = func(context.Context, *OCIClipStorage, string) (v1.Layer, error) {
		fetches.Add(1)
		return &mockLayer{digest: digest, compressedData: compressed}, nil
	}
	t.Cleanup(func() { fetchOCILayerByDigest = original })

	dir := t.TempDir()
	return &damagedLayerFixture{
		storage: &OCIClipStorage{
			metadata:     metadata,
			storageInfo:  metadata.StorageInfo.(*common.OCIStorageInfo),
			layerCache:   map[string]v1.Layer{},
			diskCacheDir: dir,
		},
		node: node, data: data, path: filepath.Join(dir, hash), fetches: fetches,
	}
}

func (f *damagedLayerFixture) requireRead(t *testing.T) {
	t.Helper()
	dest := make([]byte, len(f.data))
	n, err := f.storage.ReadFile(f.node, dest, 0)
	require.NoError(t, err)
	require.Equal(t, len(f.data), n)
	require.True(t, bytes.Equal(f.data, dest))
}

func TestReadReplacesALayerThatIsCutOffOnDisk(t *testing.T) {
	f := newDamagedLayerFixture(t, 64<<10)
	require.NoError(t, os.WriteFile(f.path, f.data[:61210], 0644))

	_, ok, err := f.storage.ClientLocalFileView(context.Background(), f.node, 0, int64(len(f.data)))
	require.NoError(t, err)
	require.False(t, ok, "a damaged layer must not be read directly")

	f.requireRead(t)
	stored, err := os.ReadFile(f.path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(f.data, stored), "the damaged layer is replaced")
	require.EqualValues(t, 1, f.fetches.Load())
}

func TestReadGoesOnWhenALayerIsEvicted(t *testing.T) {
	f := newDamagedLayerFixture(t, 64<<10)
	require.NoError(t, os.WriteFile(f.path, f.data, 0644))
	_, ok, err := f.storage.ClientLocalFileView(context.Background(), f.node, 0, 10)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, os.Remove(f.path))
	f.requireRead(t)
	require.EqualValues(t, 1, f.fetches.Load())
	f.requireRead(t)
	require.EqualValues(t, 1, f.fetches.Load(), "the layer is on disk again")
}

func TestReadGoesOnWhenALayerCannotBeRead(t *testing.T) {
	f := newDamagedLayerFixture(t, 64<<10)
	// A directory opens but cannot be read, like a file on a failing disk.
	require.NoError(t, os.Mkdir(f.path, 0755))
	_, err := f.storage.readFromDiskCache(f.path, 0, make([]byte, 10))
	require.Error(t, err)
	require.NoDirExists(t, f.path)
	f.requireRead(t)
}

func TestIndexPastTheEndOfALayerDoesNotFetchItForEveryRead(t *testing.T) {
	f := newDamagedLayerFixture(t, 100<<10)
	for range 5 {
		_, err := f.storage.ReadFile(f.node, make([]byte, 100<<10), 0)
		require.ErrorIs(t, err, io.EOF, "a read past the end fails instead of coming back short")
		n, err := f.storage.ReadFile(f.node, make([]byte, 1000), 0)
		require.NoError(t, err)
		require.Equal(t, 1000, n)
	}
	require.EqualValues(t, 1, f.fetches.Load())
	require.FileExists(t, f.path)
}

func TestRetryOutlastsAnOutageButNotARefusal(t *testing.T) {
	readRetryBudget = 6 * time.Second
	t.Cleanup(func() { readRetryBudget = 0 })

	started := time.Now()
	attempts := 0
	require.NoError(t, retryRead(context.Background(), "sha256:layer", func() error {
		attempts++
		if attempts <= readAttempts {
			return fmt.Errorf("read: %w", context.DeadlineExceeded) // a timeout of the registry's client
		}
		return nil
	}))
	require.Less(t, time.Since(started), 12*time.Second)

	attempts = 0
	refused := &transport.Error{StatusCode: http.StatusForbidden}
	err := retryRead(context.Background(), "sha256:layer", func() error {
		attempts++
		return fmt.Errorf("layer not found: %w", refused)
	})
	require.ErrorIs(t, err, refused)
	require.Equal(t, readAttempts, attempts)
}

func TestFailedLayerIsFetchedWithNewCredentials(t *testing.T) {
	f := newDamagedLayerFixture(t, 64<<10)
	for digest := range f.storage.storageInfo.DecompressedHashByLayer {
		f.storage.layerCache[digest] = &expiredLayer{}
	}
	f.requireRead(t)
	require.EqualValues(t, 1, f.fetches.Load())
}

type expiredLayer struct{ mockLayer }

func (*expiredLayer) Compressed() (io.ReadCloser, error) {
	return nil, errors.New("401 Unauthorized")
}

// A connection that breaks off mid-body must not pass for the end of the file.
func TestS3ReadResumesAfterAConnectionBreaksOff(t *testing.T) {
	archive := make([]byte, 200<<10)
	_, err := rand.Read(archive)
	require.NoError(t, err)

	var reads atomic.Int32
	var broken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			return
		}
		first, last, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
		start, _ := strconv.Atoi(first)
		end, _ := strconv.Atoi(last)
		body := archive[start : end+1]
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(archive)))
		w.WriteHeader(http.StatusPartialContent)
		if reads.Add(1) == 1 || broken.Load() {
			body = body[:len(body)/2]
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	storage, err := NewS3ClipStorage(&common.ClipArchiveMetadata{}, S3ClipStorageOpts{
		Bucket: "images", Key: "image.clip", Region: "us-east-1", Endpoint: server.URL,
		AccessKey: "key", SecretKey: "secret", ForcePathStyle: true,
	})
	require.NoError(t, err)

	node := &common.ClipNode{NodeType: common.FileNode, DataPos: 1536, DataLen: 61210}
	dest := make([]byte, node.DataLen)
	n, err := storage.ReadFile(node, dest, 0)
	require.NoError(t, err)
	require.EqualValues(t, node.DataLen, n)
	require.True(t, bytes.Equal(archive[1536:1536+61210], dest))
	require.EqualValues(t, 2, reads.Load())

	broken.Store(true)
	_, err = storage.ReadFile(node, dest, 0)
	require.Error(t, err, "what cannot be read in full is an error, not a shorter file")
}
