package storage

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/cri-o/cri-o/internal/storage/native"
)

const (
	nativeCRIOCertDir         = "/etc/crio/certs.d"
	nativeDockerCertDir       = "/etc/docker/certs.d"
	nativeRegistryClientLimit = 64
)

type nativeRegistryClientPool struct {
	mu      sync.Mutex
	clients map[nativeRegistryClientKey]*nativeRegistryClient
	used    uint64
	closed  bool
}

type nativeRegistryClientKey struct {
	host     string
	insecure bool
}

type nativeRegistryClient struct {
	client       *http.Client
	tokenClient  *http.Client
	transport    *http.Transport
	otherTLS     *http.Transport
	certificates []nativeCertificateIdentity
	lastUsed     uint64
}

func (c *nativeRegistryClient) closeIdleConnections() {
	c.transport.CloseIdleConnections()

	if c.otherTLS != nil {
		c.otherTLS.CloseIdleConnections()
	}
}

func (p *nativeRegistryClientPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.closed = true
	for _, client := range p.clients {
		client.closeIdleConnections()
	}

	p.clients = nil
}

func (p *nativeRegistryClientPool) client(
	logical, endpoint RegistryImageReference,
	sys *types.SystemContext,
	insecure bool,
) (*nativeRegistryClient, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return nil, os.ErrClosed
	}

	material, err := nativeRegistryCertificates(logical, endpoint, sys)
	if err != nil {
		return nil, err
	}

	identities := make([]nativeCertificateIdentity, 0, len(material))
	for _, data := range material {
		identities = append(identities, nativeCertificateIdentity{
			name: data.name,
			cert: sha256.Sum256(data.cert),
			key:  sha256.Sum256(data.key),
		})
	}

	key := nativeRegistryClientKey{host: endpoint.Registry(), insecure: insecure}
	previous, found := p.clients[key]
	p.used++

	if found && slices.Equal(previous.certificates, identities) {
		previous.lastUsed = p.used

		return previous, nil
	}

	tlsConfig, err := nativeRegistryTLSConfig(material, insecure)
	if err != nil {
		return nil, err
	}

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("native registry requires an HTTP transport")
	}

	transport := base.Clone()
	transport.TLSClientConfig = tlsConfig

	host := endpoint.Registry()
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}

	var otherTLS *http.Transport

	if tlsConfig.RootCAs != nil {
		// Bearer realms and redirects can use the registry's CA roots.
		// Client certificates and insecure settings stay at the registry.
		otherTLS = base.Clone()
		otherTLS.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    tlsConfig.RootCAs,
		}
	}

	client := newNativeRegistryHTTPClient(host, transport, base, otherTLS)
	tokenClient := client

	if otherTLS != nil {
		tokenClient = newNativeRegistryHTTPClient(host, transport, otherTLS, nil)
	}

	if found {
		previous.closeIdleConnections()
	} else if len(p.clients) >= nativeRegistryClientLimit {
		p.removeOldest()
	}

	if p.clients == nil {
		p.clients = make(map[nativeRegistryClientKey]*nativeRegistryClient)
	}

	entry := &nativeRegistryClient{
		client:       client,
		tokenClient:  tokenClient,
		transport:    transport,
		otherTLS:     otherTLS,
		certificates: identities,
		lastUsed:     p.used,
	}
	p.clients[key] = entry

	return entry, nil
}

type registryRedirectCAKey struct{}

func newNativeRegistryHTTPClient(
	host string,
	registry, other http.RoundTripper,
	redirectTLS *http.Transport,
) *http.Client {
	return &http.Client{
		Transport: retry.NewTransport(&nativeRegistryTransport{
			host: host, registry: registry, other: other, redirectTLS: redirectTLS,
		}),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 registry redirects")
			}

			if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("registry redirected an HTTPS request to an insecure endpoint")
			}

			if redirectTLS != nil && strings.EqualFold(host, via[0].URL.Host) &&
				!strings.EqualFold(host, req.URL.Host) {
				*req = *req.WithContext(context.WithValue(req.Context(), registryRedirectCAKey{}, true))
			}

			return nil
		},
	}
}

func (p *nativeRegistryClientPool) removeOldest() {
	var oldest nativeRegistryClientKey

	lastUsed := p.used
	for key, client := range p.clients {
		if client.lastUsed < lastUsed {
			oldest, lastUsed = key, client.lastUsed
		}
	}

	p.clients[oldest].closeIdleConnections()
	delete(p.clients, oldest)
}

type nativeRegistryTransport struct {
	host        string
	registry    http.RoundTripper
	other       http.RoundTripper
	redirectTLS *http.Transport
}

func (t *nativeRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Insecure TLS options and client certificates stay at the registry.
	// The alternate transport carries only CA roots off the registry origin.
	if strings.EqualFold(t.host, req.URL.Host) {
		return t.registry.RoundTrip(req)
	}

	if t.redirectTLS != nil && req.Context().Value(registryRedirectCAKey{}) != nil {
		return t.redirectTLS.RoundTrip(req)
	}

	return t.other.RoundTrip(req)
}

type nativeCertificateData struct {
	name string
	cert []byte
	key  []byte
}

type nativeCertificateIdentity struct {
	name string
	cert [sha256.Size]byte
	key  [sha256.Size]byte
}

func nativeRegistryCertificates(
	logical, endpoint RegistryImageReference,
	sys *types.SystemContext,
) ([]nativeCertificateData, error) {
	var paths []string

	explicitDirectory := false

	if sys != nil && logical.Registry() == endpoint.Registry() {
		switch {
		case sys.DockerCertPath != "":
			paths = []string{sys.DockerCertPath}
			explicitDirectory = true
		case sys.DockerPerHostCertDirPath != "":
			paths = []string{filepath.Join(sys.DockerPerHostCertDirPath, endpoint.Registry())}
		}
	}

	if len(paths) == 0 {
		paths = []string{
			filepath.Join(nativeCRIOCertDir, endpoint.Registry()),
			filepath.Join(nativeDockerCertDir, endpoint.Registry()),
		}
	}

	for _, path := range paths {
		entries, err := os.ReadDir(path)
		if !explicitDirectory && errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		return readNativeRegistryCertificates(path, entries)
	}

	return nil, nil
}

func readNativeRegistryCertificates(
	dir string,
	entries []os.DirEntry,
) ([]nativeCertificateData, error) {
	var material []nativeCertificateData

	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())

		extension := filepath.Ext(path)
		if extension != ".crt" && extension != ".cert" {
			continue
		}

		cert, err := native.ReadRegularFile(path)
		if err != nil {
			return nil, fmt.Errorf("read registry certificate %s: %w", path, err)
		}

		data := nativeCertificateData{name: path, cert: cert}
		if extension == ".cert" {
			keyPath := strings.TrimSuffix(path, extension) + ".key"

			data.key, err = native.ReadRegularFile(keyPath)
			if err != nil {
				return nil, fmt.Errorf("read registry client key %s: %w", keyPath, err)
			}
		}

		material = append(material, data)
	}

	return material, nil
}

func nativeRegistryTLSConfig(material []nativeCertificateData, insecure bool) (*tls.Config, error) {
	config := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecure, //nolint:gosec // Insecure registries are explicitly configured.
	}

	for _, data := range material {
		switch filepath.Ext(data.name) {
		case ".crt":
			if config.RootCAs == nil {
				pool, err := x509.SystemCertPool()
				if err != nil {
					return nil, fmt.Errorf("load system CA certificates: %w", err)
				}

				config.RootCAs = pool
			}

			if !config.RootCAs.AppendCertsFromPEM(data.cert) {
				return nil, fmt.Errorf("invalid registry CA certificate %s", data.name)
			}
		case ".cert":
			cert, err := tls.X509KeyPair(data.cert, data.key)
			if err != nil {
				return nil, fmt.Errorf("load registry client certificate %s: %w", data.name, err)
			}

			config.Certificates = append(config.Certificates, cert)
		}
	}

	return config, nil
}
