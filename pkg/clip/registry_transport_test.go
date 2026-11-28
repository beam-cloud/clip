package clip

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/beam-cloud/clip/pkg/common"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/require"
)

type registryPolicyForTest struct {
	inner    http.RoundTripper
	mu       sync.Mutex
	denied   bool
	requests int
	headers  []string
}

func (p *registryPolicyForTest) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.requests++
	p.headers = append(p.headers, r.Header.Get("Authorization"))
	denied := p.denied
	p.mu.Unlock()
	if denied {
		return nil, errors.New("injected registry policy rejected request")
	}
	return p.inner.RoundTrip(r)
}
func (p *registryPolicyForTest) state() (int, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests, append([]string(nil), p.headers...)
}

func localRegistryTransportFixture(t *testing.T) (name.Reference, *registryPolicyForTest) {
	t.Helper()
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	ref, err := name.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/test/injected:latest")
	require.NoError(t, err)
	compressed := buildLayer(t, []tarEntry{{name: "app/message.txt", typeflag: tar.TypeReg, content: "transport fixture"}})
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(compressed)), nil })
	require.NoError(t, err)
	image, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	cfg, err := image.ConfigFile()
	require.NoError(t, err)
	cfg.OS = "linux"
	cfg.Architecture = runtime.GOARCH
	image, err = mutate.ConfigFile(image, cfg)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, image, remote.WithTransport(server.Client().Transport), remote.WithAuth(authn.Anonymous)))
	// Only synthetic ambient credentials exist for this registry. Injected mode
	// must not consult them, including when an explicit provider has no match.
	home := t.TempDir()
	docker := filepath.Join(home, ".docker")
	require.NoError(t, os.Mkdir(docker, 0700))
	authJSON, err := json.Marshal(map[string]any{"auths": map[string]any{ref.Context().RegistryStr(): map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("ambient-user:ambient-fixture-secret"))}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(docker, "config.json"), authJSON, 0600))
	t.Setenv("HOME", home)
	t.Setenv("DOCKER_CONFIG", docker)
	t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(home, "absent-auth"))
	ambient, err := json.Marshal(map[string]any{ref.Context().RegistryStr(): map[string]string{"username": "ambient-env", "password": "ambient-env-fixture"}})
	require.NoError(t, err)
	t.Setenv("CLIP_OCI_AUTH", string(ambient))
	return ref, &registryPolicyForTest{inner: server.Client().Transport}
}

func TestRegistryTransportCreateAndMountPropagationWithoutAmbientAuth(t *testing.T) {
	ref, policy := localRegistryTransportFixture(t)
	output := filepath.Join(t.TempDir(), "image.clip")
	require.NoError(t, CreateFromOCIImage(t.Context(), CreateFromOCIImageOptions{ImageRef: ref.Name(), OutputPath: output, RegistryTransport: policy, CheckpointMiB: 2}))
	before, headers := policy.state()
	require.Positive(t, before)
	for _, header := range headers {
		require.Empty(t, header, "nil provider with an injected transport must remain anonymous")
	}
	metadata, err := NewClipArchiver().ExtractMetadata(output)
	require.NoError(t, err)
	require.NoError(t, PrepareArchiveContent(MountOptions{Context: t.Context(), Metadata: metadata, CachePath: t.TempDir(), RegistryTransport: policy, PrepareConcurrency: 1}))
	after, headers := policy.state()
	require.Greater(t, after, before, "mount preparation must retain the same caller policy for layer reads")
	for _, header := range headers {
		require.Empty(t, header, "lazy storage must not fall back to ambient auth")
	}
}

func TestRegistryTransportUsesExplicitProviderAndPreservesLegacyFallback(t *testing.T) {
	ref, policy := localRegistryTransportFixture(t)
	provider := common.NewStaticProvider(map[string]*authn.AuthConfig{ref.Context().RegistryStr(): {Username: "explicit-user", Password: "explicit-fixture-secret"}})
	image, err := loadOCIImage(t.Context(), IndexOCIImageOptions{ImageRef: ref.Name(), RegistryTransport: policy, CredProvider: provider}, v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	require.NoError(t, err)
	_, err = image.ConfigFile()
	require.NoError(t, err)
	_, headers := policy.state()
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte("explicit-user:explicit-fixture-secret"))
	found := false
	for _, header := range headers {
		if header == expected {
			found = true
		}
		require.NotContains(t, header, base64.StdEncoding.EncodeToString([]byte("ambient-user:ambient-fixture-secret")))
	}
	require.True(t, found, "only the explicit provider credentials may be used")
	// A nil transport deliberately retains existing keychain behavior. Use an
	// explicit empty provider so the legacy keychain reads the synthetic config.
	image, err = loadOCIImage(t.Context(), IndexOCIImageOptions{ImageRef: ref.Name(), CredProvider: common.NewPublicOnlyProvider()}, v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	require.NoError(t, err)
	_, err = image.ConfigFile()
	require.NoError(t, err)
}

func TestRegistryTransportRejectionCannotFallBackDuringIndexOrMount(t *testing.T) {
	ref, policy := localRegistryTransportFixture(t)
	output := filepath.Join(t.TempDir(), "image.clip")
	require.NoError(t, CreateFromOCIImage(t.Context(), CreateFromOCIImageOptions{ImageRef: ref.Name(), OutputPath: output, RegistryTransport: policy, CheckpointMiB: 2}))
	metadata, err := NewClipArchiver().ExtractMetadata(output)
	require.NoError(t, err)
	policy.mu.Lock()
	policy.denied = true
	policy.mu.Unlock()
	before, _ := policy.state()
	_, err = loadOCIImage(context.Background(), IndexOCIImageOptions{ImageRef: ref.Name(), RegistryTransport: policy}, v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	require.ErrorContains(t, err, "injected registry policy rejected")
	err = PrepareArchiveContent(MountOptions{Context: t.Context(), Metadata: metadata, CachePath: t.TempDir(), RegistryTransport: policy, PrepareConcurrency: 1})
	require.ErrorContains(t, err, "injected registry policy rejected")
	after, _ := policy.state()
	require.Greater(t, after, before)
}
