package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/beam-cloud/clip/pkg/common"
	"github.com/stretchr/testify/require"
)

type injectedRangePolicyForTest struct {
	inner      http.RoundTripper
	sourceHost string
	denyOther  bool
	calls      atomic.Int64
	ranges     atomic.Int64
	rejected   atomic.Int64
}

func (p *injectedRangePolicyForTest) RoundTrip(req *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	if req.Header.Get("Range") != "" {
		p.ranges.Add(1)
	}
	if req.URL.Host != p.sourceHost {
		if p.denyOther {
			p.rejected.Add(1)
			return nil, errors.New("caller registry policy blocked redirect")
		}
		req = req.Clone(req.Context())
		req.Header = req.Header.Clone()
		req.Header.Del("Authorization")
	}
	return p.inner.RoundTrip(req)
}

func TestInjectedRegistryTransportRetainedForParallelRangesAndFallback(t *testing.T) {
	for _, deny := range []bool{false, true} {
		t.Run(map[bool]string{false: "allowed_redirect", true: "blocked_redirect_falls_back_safely"}[deny], func(t *testing.T) {
			data := bytes.Repeat([]byte("guarded-range-fixture"), 4096)
			blobState := &rangeBlobServer{data: data}
			blob := httptest.NewServer(http.HandlerFunc(blobState.serve))
			defer blob.Close()
			state := &registryRedirectServer{data: data, redirectURL: blob.URL + "/signed"}
			source := httptest.NewServer(http.HandlerFunc(state.serve))
			defer source.Close()
			origin, err := url.Parse(source.URL)
			require.NoError(t, err)
			policy := &injectedRangePolicyForTest{inner: source.Client().Transport, sourceHost: origin.Host, denyOther: deny}
			info := &common.OCIStorageInfo{RegistryURL: origin.Host, Repository: "repo", Reference: "latest", ImageMetadata: &common.ImageMetadata{LayersData: []common.LayerMetadata{{Digest: parallelPullTestDigest, Size: parallelBlobPullThreshold}}}, GzipIdxByLayer: map[string]*common.GzipIndex{parallelPullTestDigest: {Checkpoints: []common.GzipCheckpoint{{UOff: 1}}}}}
			storage, err := NewOCIClipStorage(OCIClipStorageOpts{Metadata: &common.ClipArchiveMetadata{StorageInfo: info}, RegistryTransport: policy, DiskCacheDir: t.TempDir()})
			require.NoError(t, err)
			require.Equal(t, "public-only", storage.credProvider.Name(), "injected mode must not select an ambient provider")
			require.Same(t, policy, storage.httpClient.Transport)
			wrapper, ok := storage.parallelBlobTransport(parallelPullTestDigest).(*parallelBlobTransport)
			require.True(t, ok)
			require.Same(t, policy, wrapper.inner, "range acceleration must retain caller transport rather than the global range dialer")
			// Exercise real range/redirect/fallback behavior without allocating a32MiB
			// fixture; only existing performance thresholds are reduced for this test.
			wrapper.size = int64(len(data))
			wrapper.threshold = 1
			wrapper.partSize = 16 << 10
			wrapper.minimumFree = 1
			wrapper.availableBytes = func(string) (int64, error) { return math.MaxInt64, nil }
			wrapper.attempts = 1
			wrapper.stragglerGrace = 0
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, source.URL+"/v2/repo/blobs/"+parallelPullTestDigest, nil)
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer clip-test")
			response, err := (&http.Client{Transport: wrapper}).Do(request)
			require.NoError(t, err)
			actual, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, data, actual)
			require.Positive(t, policy.calls.Load())
			require.Positive(t, policy.ranges.Load())
			require.Zero(t, blobState.authLeaks.Load())
			if deny {
				require.Positive(t, policy.rejected.Load())
				require.Zero(t, blobState.requests.Load(), "a forbidden redirect must not bypass the supplied policy")
				require.Equal(t, int64(1), state.fullRequests.Load())
			} else {
				require.Greater(t, blobState.requests.Load(), int64(1))
				require.Zero(t, policy.rejected.Load())
			}
			requireNoParallelTemps(t, storage.diskCacheDir)
		})
	}
}

type refusingRegistryTransportForTest struct{ calls atomic.Int64 }

func (t *refusingRegistryTransportForTest) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, errors.New("registry policy denied fixture")
}
func TestInjectedRegistryTransportUsedForDirectLazyLayerFetch(t *testing.T) {
	policy := &refusingRegistryTransportForTest{}
	storage, err := NewOCIClipStorage(OCIClipStorageOpts{Metadata: &common.ClipArchiveMetadata{StorageInfo: &common.OCIStorageInfo{RegistryURL: "127.0.0.1:1", Repository: "repo", Reference: "latest"}}, RegistryTransport: policy, DiskCacheDir: t.TempDir()})
	require.NoError(t, err)
	_, err = storage.fetchLayerByDigest(context.Background(), "sha256:"+strings.Repeat("a", 64))
	require.ErrorContains(t, err, "registry policy denied fixture")
	require.Positive(t, policy.calls.Load())
}
