package storage

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func TestNativeRegistryCredentialsUseEndpointScope(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "auth.json")
	data := `{"auths":{
		"mirror.example":{"username":"mirror"},
		"mirror.example/team":{"identitytoken":"namespaced"},
		"mirror.example/team/exact":{"auth":"cmVwbzpzZWNyZXQ="}
	}}`

	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	logical := mustNativeReference(t, "primary.example/namespace/app:tag")
	sys := &types.SystemContext{
		AuthFilePath:     path,
		DockerAuthConfig: &types.DockerAuthConfig{Username: "original", Password: "only-here"},
	}

	for _, test := range []struct {
		endpoint string
		want     auth.Credential
	}{
		{"primary.example/different/path:tag", auth.Credential{Username: "original", Password: "only-here"}},
		{"mirror.example/team/exact:tag", auth.Credential{Username: "repo", Password: "secret"}},
		{"mirror.example/team/other:tag", auth.Credential{RefreshToken: "namespaced"}},
		{"mirror.example/teammate/other:tag", auth.Credential{Username: "mirror"}},
		{"mirror.example:5000/team/other:tag", auth.EmptyCredential},
		{"unrelated.example/team/other:tag", auth.EmptyCredential},
	} {
		endpoint := mustNativeReference(t, test.endpoint)

		credentials, err := nativeRegistryCredentials(t.Context(), logical, endpoint, sys)
		if err != nil {
			t.Fatal(err)
		}

		if credentials != test.want {
			t.Errorf("incorrect credentials for endpoint %q", test.endpoint)
		}
	}
}

func TestNativeRegistryClientReusesTLSConnectionsAndReloadsCA(t *testing.T) {
	t.Parallel()

	var connections atomic.Int32

	server := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
	)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}

	server.StartTLS()
	defer server.Close()

	certsDir := t.TempDir()
	path := filepath.Join(certsDir, "local.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	endpoint := mustNativeReference(t, strings.TrimPrefix(server.URL, "https://")+"/test/image:tag")

	var clients nativeRegistryClientPool

	t.Cleanup(clients.close)

	sys := &types.SystemContext{DockerCertPath: certsDir}
	pull := func() {
		t.Helper()

		client, err := clients.client(endpoint, endpoint, sys, false)
		if err != nil {
			t.Fatal(err)
		}

		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL,
			http.NoBody,
		)
		if err != nil {
			t.Fatal(err)
		}

		response, err := client.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()

		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("unexpected status: %s", response.Status)
		}
	}

	pull()
	pull()

	if got := connections.Load(); got != 1 {
		t.Fatalf("successive requests used %d connections, want one", got)
	}

	if err := os.WriteFile(path, []byte("invalid CA"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := clients.client(endpoint, endpoint, sys, false); err == nil {
		t.Fatal("invalid CA must not reuse an earlier transport")
	}

	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	pull()
	pull()

	if got := connections.Load(); got != 2 {
		t.Fatalf("changed CA material used %d connections, want one new connection", got)
	}
}

func TestNativeRegistryTokenClientUsesRegistryCAWithoutClientCertificate(t *testing.T) {
	t.Parallel()

	token := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !checkNativeTestCredentials(t, w, r, "registry-user") {
				return
			}

			if len(r.TLS.PeerCertificates) != 0 {
				t.Error("bearer realm received the TLS client certificate")
			}

			w.Header().Set("Content-Type", "application/json")

			if _, err := w.Write([]byte(`{"token":"test-token"}`)); err != nil {
				t.Error(err)
			}
		}),
	)

	token.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}

	token.StartTLS()
	defer token.Close()

	registry := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.TLS.PeerCertificates) != 1 {
				t.Error("registry did not receive its TLS client certificate")
			}

			switch r.Header.Get("Authorization") {
			case "Bearer test-token":
				w.WriteHeader(http.StatusNoContent)
			case "":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q`, token.URL))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				t.Error("registry received unexpected Authorization")
				w.WriteHeader(http.StatusForbidden)
			}
		}),
	)

	registry.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}

	registry.StartTLS()
	defer registry.Close()

	certsDir := nativeRegistryClientCertificate(t, registry)
	endpoint := mustNativeReference(
		t,
		strings.TrimPrefix(registry.URL, "https://")+"/test/image:tag",
	)

	var clients nativeRegistryClientPool

	t.Cleanup(clients.close)

	entry, err := clients.client(
		endpoint,
		endpoint,
		&types.SystemContext{DockerCertPath: certsDir},
		false,
	)
	if err != nil {
		t.Fatal(err)
	}

	client := &auth.Client{
		Client:      entry.client,
		TokenClient: entry.tokenClient,
		Credential: auth.StaticCredential(endpoint.Registry(), auth.Credential{
			Username: "registry-user",
			Password: "registry-user",
		}),
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, registry.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unexpected registry status: %s", resp.Status)
	}

	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, token.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err = entry.client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("ordinary off-origin downloads must use system CA roots")
	}
}

func TestNativeRegistryBlobRedirectUsesRegistryCAOnly(t *testing.T) {
	t.Parallel()

	blob := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" || len(r.TLS.PeerCertificates) != 0 {
				t.Error("blob endpoint received registry credentials or a TLS client certificate")
			}

			w.WriteHeader(http.StatusNoContent)
		}),
	)
	blob.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}

	blob.StartTLS()
	t.Cleanup(blob.Close)

	registry := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !checkNativeTestCredentials(t, w, r, "registry-user") {
				return
			}

			if len(r.TLS.PeerCertificates) != 1 {
				t.Error("registry did not receive its TLS client certificate")
			}

			target := blob.URL
			switch r.URL.Path {
			case "/v2/test/image/blobs/wrong-hostname":
				target = strings.Replace(target, "127.0.0.1", "localhost", 1)
			case "/v2/test/image/blobs/plaintext":
				target = strings.Replace(target, "https://", "http://", 1)
			}

			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		}),
	)
	registry.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}

	registry.StartTLS()
	t.Cleanup(registry.Close)

	endpoint := mustNativeReference(
		t,
		strings.TrimPrefix(registry.URL, "https://")+"/test/image:tag",
	)
	certsDir := nativeRegistryClientCertificate(t, registry)

	var clients nativeRegistryClientPool

	t.Cleanup(clients.close)

	for _, tt := range []struct {
		name        string
		insecure    bool
		hostnameErr bool
		downgrade   bool
	}{
		{name: "verified"},
		{name: "wrong-hostname", insecure: true, hostnameErr: true},
		{name: "plaintext", downgrade: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			entry, err := clients.client(
				endpoint, endpoint, &types.SystemContext{DockerCertPath: certsDir}, tt.insecure,
			)
			if err != nil {
				t.Fatal(err)
			}

			client := auth.Client{Client: entry.client}

			req, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodGet,
				registry.URL+"/v2/test/image/blobs/"+tt.name,
				http.NoBody,
			)
			if err != nil {
				t.Fatal(err)
			}

			req.SetBasicAuth("registry-user", "registry-user")

			resp, err := client.Do(req)
			if err == nil {
				defer resp.Body.Close()
			}

			switch {
			case tt.hostnameErr:
				if _, ok := errors.AsType[x509.HostnameError](err); !ok {
					t.Fatalf("off-origin TLS must still verify the hostname, got %v", err)
				}
			case tt.downgrade:
				if err == nil ||
					!strings.Contains(
						err.Error(),
						"redirected an HTTPS request to an insecure endpoint",
					) {
					t.Fatalf("expected the HTTPS downgrade to be rejected, got %v", err)
				}
			default:
				if err != nil || resp.StatusCode != http.StatusNoContent {
					t.Fatalf("private CA redirect failed, response %v, error %v", resp, err)
				}
			}
		})
	}
}

func nativeRegistryClientCertificate(t *testing.T, registry *httptest.Server) string {
	t.Helper()

	privateKey, err := x509.MarshalPKCS8PrivateKey(registry.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}

	certsDir := t.TempDir()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registry.Certificate().Raw})

	for name, content := range map[string][]byte{
		"local.crt":  cert,
		"local.cert": cert,
		"local.key":  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}),
	} {
		if err := os.WriteFile(filepath.Join(certsDir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return certsDir
}

func TestNativePullKeepsPrimaryCredentialsOutOfMirrorFallback(t *testing.T) {
	t.Parallel()

	config, configData := nativeRegistryFixture(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers"},
	})
	manifest, manifestData := nativeRegistryFixture(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
	})

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkNativeTestCredentials(t, w, r, "primary") {
			return
		}

		switch r.URL.Path {
		case "/v2/test/image/manifests/fixture",
			"/v2/test/image/manifests/" + manifest.Digest.String():
			serveNativeRegistryFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/image/blobs/" + config.Digest.String():
			serveNativeRegistryFixture(t, w, r, &config, configData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	var contactedMirror atomic.Bool

	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkNativeTestCredentials(t, w, r, "mirror") {
			return
		}

		contactedMirror.Store(true)
		http.NotFound(w, r)
	}))
	defer mirror.Close()

	primaryHost := strings.TrimPrefix(primary.URL, "http://")
	mirrorHost := strings.TrimPrefix(mirror.URL, "http://")
	dir := t.TempDir()
	registries := filepath.Join(dir, "registries.conf")
	data := fmt.Sprintf(`
[[registry]]
location = %q
insecure = true
  [[registry.mirror]]
  location = %q
  insecure = true
`, primaryHost+"/test", mirrorHost+"/rewritten")

	if err := os.WriteFile(registries, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	authFile := filepath.Join(dir, "auth.json")
	data = fmt.Sprintf(
		`{"auths":{%q:{"username":"mirror","password":"mirror"}}}`,
		mirrorHost+"/rewritten",
	)

	if err := os.WriteFile(authFile, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	volume, err := native.Open(filepath.Join(dir, "store"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer volume.Close()

	logical := mustNativeReference(t, primaryHost+"/test/image:fixture")
	images := &nativeImages{ctx: t.Context(), store: volume}

	sys := &types.SystemContext{
		SystemRegistriesConfPath:    registries,
		SystemRegistriesConfDirPath: filepath.Join(dir, "drop-ins"),
		AuthFilePath:                authFile,
		DockerAuthConfig: &types.DockerAuthConfig{
			Username: "primary",
			Password: "primary",
		},
	}

	sources, err := images.registrySources(t.Context(), logical, sys)
	if err != nil {
		t.Fatal(err)
	}

	ref, err := images.pullFromRegistry(
		t.Context(),
		logical,
		&ImageCopyOptions{SourceCtx: sys},
		nil,
		"",
		sources,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !contactedMirror.Load() {
		t.Fatal("pull did not try the mirror with its own credentials")
	}

	if want := primaryHost + "/test/image@" + manifest.Digest.String(); ref != want {
		t.Fatalf("native pull returned %q, want %q", ref, want)
	}
}

func mustNativeReference(t *testing.T, ref string) RegistryImageReference {
	t.Helper()

	image, err := nativeRegistryReference(ref)
	if err != nil {
		t.Fatal(err)
	}

	return image
}

func nativeRegistryFixture(
	t *testing.T,
	mediaType string,
	value any,
) (desc oci.Descriptor, encoded []byte) {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return oci.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(encoded),
		Size:      int64(len(encoded)),
	}, encoded
}

func checkNativeTestCredentials(
	t *testing.T,
	w http.ResponseWriter,
	r *http.Request,
	user string,
) bool {
	t.Helper()

	username, password, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
		w.WriteHeader(http.StatusUnauthorized)

		return false
	}

	if username != user || password != user {
		t.Error("registry received credentials belonging to a different endpoint")
		w.WriteHeader(http.StatusForbidden)

		return false
	}

	return true
}

func serveNativeRegistryFixture(
	t *testing.T,
	w http.ResponseWriter,
	r *http.Request,
	desc *oci.Descriptor,
	body []byte,
) {
	t.Helper()

	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())

	if r.Method != http.MethodHead {
		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
	}
}

func TestNativeUnqualifiedNamesWithEffectiveRegistryConfiguration(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		label   string
		main    string
		dropIn  string
		wantErr string
	}{
		{label: "initially absent registry file"},
		{label: "Docker Hub search", main: "unqualified-search-registries = ['docker.io']"},
		{
			label:   "explicitly empty search",
			main:    "unqualified-search-registries = []",
			wantErr: "explicitly empty",
		},
		{
			label:   "drop-in disables search",
			main:    "unqualified-search-registries = ['docker.io']",
			dropIn:  "unqualified-search-registries = []",
			wantErr: "explicitly empty",
		},
		{
			label:   "changed drop-in search",
			main:    "unqualified-search-registries = ['docker.io']",
			dropIn:  "unqualified-search-registries = ['registry.test']",
			wantErr: "search registries",
		},
		{
			label:   "aliases",
			dropIn:  "[aliases]\nnginx = 'registry.test/alternate'",
			wantErr: "registry aliases",
		},
		{
			label:  "drop-in clears aliases",
			main:   "[aliases]\nnginx = 'registry.test/alternate'",
			dropIn: "[aliases]\nnginx = ''",
		},
	} {
		t.Run(tt.label, func(t *testing.T) {
			t.Parallel()

			images := &nativeImages{ctx: t.Context()}
			sys := &types.SystemContext{
				SystemRegistriesConfPath:    filepath.Join(t.TempDir(), "registries.conf"),
				SystemRegistriesConfDirPath: t.TempDir(),
			}

			if tt.main != "" {
				if err := os.WriteFile(
					sys.SystemRegistriesConfPath,
					[]byte(tt.main),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
			}

			if tt.dropIn != "" {
				if err := os.WriteFile(
					filepath.Join(sys.SystemRegistriesConfDirPath, "10-test.conf"),
					[]byte(tt.dropIn),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
			}

			for _, input := range []string{"nginx", "library/nginx"} {
				names, err := images.CandidatesForPotentiallyShortImageName(sys, input)
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Errorf("%s: expected %q, got %v", input, tt.wantErr, err)
					}

					continue
				}

				if err != nil || len(names) != 1 ||
					names[0].StringForOutOfProcessConsumptionOnly() != "docker.io/library/nginx:latest" {
					t.Errorf(
						"%s: expected the default Docker Hub reference, got %v and %v",
						input,
						names,
						err,
					)
				}
			}

			if _, err := images.CandidatesForPotentiallyShortImageName(
				sys,
				"registry.test/other:tag",
			); err != nil {
				t.Fatalf("qualified reference: %v", err)
			}
		})
	}
}
