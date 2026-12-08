package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	dockercredentials "github.com/docker/docker-credential-helpers/credentials"
	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/auth"
)

type nativeAuthFile struct {
	Auths       map[string]nativeAuthEntry `json:"auths"`
	CredHelpers map[string]string          `json:"credHelpers"`
	CredsStore  string                     `json:"credsStore"`
}

type nativeAuthEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
	RegistryToken string `json:"registrytoken"`
}

const dockerAuthFileKey = "https://index.docker.io/v1/"

type nativeAuthLocation struct {
	path   string
	legacy bool
}

func nativeAuthLocations(sys *types.SystemContext) ([]nativeAuthLocation, error) {
	if sys != nil {
		switch {
		case sys.AuthFilePath != "" && sys.DockerCompatAuthFilePath != "":
			return nil, errors.New("both native and Docker-compatible registry auth paths are set")
		case sys.AuthFilePath != "":
			return []nativeAuthLocation{{path: sys.AuthFilePath}}, nil
		case sys.DockerCompatAuthFilePath != "":
			return []nativeAuthLocation{{path: sys.DockerCompatAuthFilePath}}, nil
		case sys.LegacyFormatAuthFilePath != "":
			return []nativeAuthLocation{{path: sys.LegacyFormatAuthFilePath, legacy: true}}, nil
		}
	}

	const (
		authFile        = "containers/auth.json"
		defaultAuthPath = "/run/containers/%d/auth.json"
	)

	runtimeAuth := fmt.Sprintf(defaultAuthPath, os.Getuid())
	if sys != nil && sys.RootForImplicitAbsolutePaths != "" {
		runtimeAuth = filepath.Join(sys.RootForImplicitAbsolutePaths, runtimeAuth)
	} else if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		runtimeAuth = filepath.Join(dir, authFile)
	}

	paths := []nativeAuthLocation{{path: runtimeAuth}}

	userDir, err := os.UserHomeDir()
	if err != nil {
		userDir = ""
	}

	configDir := os.Getenv("XDG_CONFIG_HOME")

	if configDir == "" && userDir != "" {
		configDir = filepath.Join(userDir, ".config")
	}

	if configDir != "" {
		paths = append(paths, nativeAuthLocation{path: filepath.Join(configDir, authFile)})
	}

	dockerDir := os.Getenv("DOCKER_CONFIG")
	if dockerDir == "" && userDir != "" {
		dockerDir = filepath.Join(userDir, ".docker")
	}

	if dockerDir != "" {
		paths = append(paths, nativeAuthLocation{path: filepath.Join(dockerDir, "config.json")})
	}

	if userDir != "" {
		paths = append(paths, nativeAuthLocation{
			path:   filepath.Join(userDir, ".dockercfg"),
			legacy: true,
		})
	}

	return paths, nil
}

func nativeAuthCredentials(
	ctx context.Context,
	sys *types.SystemContext,
	endpoint RegistryImageReference,
) (auth.Credential, error) {
	paths, err := nativeAuthLocations(sys)
	if err != nil {
		return auth.EmptyCredential, err
	}

	for _, path := range paths {
		credential, err := nativeAuthFileCredentials(ctx, path, endpoint)
		if err != nil || credential != auth.EmptyCredential {
			return credential, err
		}
	}

	return auth.EmptyCredential, nil
}

func nativeAuthFileCredentials(
	ctx context.Context,
	location nativeAuthLocation,
	endpoint RegistryImageReference,
) (auth.Credential, error) {
	path := location.path

	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return auth.EmptyCredential, nil
	}

	if err != nil {
		return auth.EmptyCredential, err
	}

	var config nativeAuthFile

	var data any = &config
	if location.legacy {
		data = &config.Auths
	}

	if err := json.Unmarshal(raw, data); err != nil {
		return auth.EmptyCredential, fmt.Errorf("parse registry auth file %q: %w", path, err)
	}

	registry := endpoint.Registry()
	key := registry

	helper := config.CredHelpers[key]
	if registry == "docker.io" && helper == "" {
		if aliasHelper := config.CredHelpers[dockerAuthFileKey]; aliasHelper != "" {
			helper = aliasHelper
			key = dockerAuthFileKey
		}
	}

	if helper != "" {
		return nativeCredentialHelper(ctx, helper, key)
	}

	if config.CredsStore != "" {
		if registry == "docker.io" {
			key = dockerAuthFileKey
		}

		credential, err := nativeCredentialHelper(ctx, config.CredsStore, key)
		if err != nil || credential != auth.EmptyCredential {
			return credential, err
		}
	}

	// Auth files may contain entries scoped to a repository or a namespace.
	// Match path components, starting with the actual endpoint repository.
	scope := endpoint.Raw().Name()
	if location.legacy {
		scope = registry
	}

	for {
		if entry, ok := config.Auths[scope]; ok {
			return entry.credentials(scope)
		}

		lastSlash := strings.LastIndexByte(scope, '/')
		if lastSlash == -1 {
			break
		}

		scope = scope[:lastSlash]
	}

	if registry == "docker.io" {
		if entry, ok := config.Auths[dockerAuthFileKey]; ok {
			return entry.credentials(registry)
		}
	}

	for _, prefix := range []string{"https://", "http://"} {
		if entry, ok := config.Auths[prefix+registry]; ok {
			return entry.credentials(registry)
		}

		if entry, ok := config.Auths[prefix+registry+"/v1/"]; ok {
			return entry.credentials(registry)
		}
	}

	for _, key := range slices.Sorted(maps.Keys(config.Auths)) {
		stripped := strings.TrimPrefix(strings.TrimPrefix(key, "http://"), "https://")
		if !location.legacy && stripped == key {
			continue
		}

		host, _, _ := strings.Cut(stripped, "/")
		if host == registry ||
			registry == "docker.io" &&
				(host == "index.docker.io" || host == "registry-1.docker.io") {
			entry := config.Auths[key]

			return entry.credentials(registry)
		}
	}

	return auth.EmptyCredential, nil
}

func (entry *nativeAuthEntry) credentials(scope string) (auth.Credential, error) {
	if entry.RegistryToken != "" {
		return auth.Credential{AccessToken: entry.RegistryToken}, nil
	}

	if entry.IdentityToken != "" {
		return auth.Credential{RefreshToken: entry.IdentityToken}, nil
	}

	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
		if err != nil {
			return auth.EmptyCredential, fmt.Errorf(
				"invalid basic authentication in auth entry %q",
				scope,
			)
		}

		username, password, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return auth.EmptyCredential, fmt.Errorf(
				"invalid basic authentication in auth entry %q",
				scope,
			)
		}

		return auth.Credential{Username: username, Password: strings.Trim(password, "\x00")}, nil
	}

	return auth.Credential{Username: entry.Username, Password: entry.Password}, nil
}

func nativeCredentialHelper(ctx context.Context, helper, key string) (auth.Credential, error) {
	if strings.ContainsFunc(helper, func(char rune) bool {
		const helperChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"

		return !strings.ContainsRune(helperChars, char)
	}) {
		return auth.EmptyCredential, fmt.Errorf("invalid registry credential helper %q", helper)
	}

	program := "docker-credential-" + helper
	//nolint:gosec // A configured helper is a trusted binary. No shell is used.
	command := exec.CommandContext(ctx, program, dockercredentials.ActionGet)
	command.Stdin = strings.NewReader(key)

	result, err := command.Output()
	if err != nil {
		if dockercredentials.IsErrCredentialsNotFoundMessage(string(result)) {
			return auth.EmptyCredential, nil
		}

		return auth.EmptyCredential, fmt.Errorf(
			"registry credential helper %q failed: %w",
			helper,
			err,
		)
	}

	var credential dockercredentials.Credentials
	if err := json.Unmarshal(result, &credential); err != nil {
		return auth.EmptyCredential, fmt.Errorf(
			"invalid output from registry credential helper %q",
			helper,
		)
	}

	if credential.Username == "<token>" {
		return auth.Credential{RefreshToken: credential.Secret}, nil
	}

	return auth.Credential{Username: credential.Username, Password: credential.Secret}, nil
}
