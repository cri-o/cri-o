package native

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/distribution/reference"
)

const (
	DefaultRegistriesConfigPath = "/etc/crio/registries.conf"
	DefaultRegistriesConfigDir  = "/etc/crio/registries.conf.d"
)

var ErrRegistryBlocked = errors.New("no permitted endpoint for native image registry")

// RegistrySource describes the rewritten reference to fetch for one attempt.
// Credentials must be picked for its actual host and repository.
type RegistrySource struct {
	Reference string `json:"reference"`
	Insecure  bool   `json:"insecure"`
	Primary   bool   `json:"primary"`
}

// RegistryConfig is the merged native registries.conf configuration.
type RegistryConfig struct {
	rules          []registryRule
	search         []string
	hasAliases     bool
	mainPresent    bool
	dropInsPresent bool
	files          []registryFileIdentity
}

// Prefixes returns the registry scopes that can affect source selection.
func (c *RegistryConfig) Prefixes() []string {
	prefixes := make([]string, 0, len(c.rules))
	for i := range c.rules {
		prefixes = append(prefixes, c.rules[i].Prefix)
	}

	return prefixes
}

// CheckUnqualifiedName permits the Docker Hub default only when it would
// agree with the effective short-name configuration.
func (c *RegistryConfig) CheckUnqualifiedName() error {
	if c.hasAliases {
		return errors.New(
			"native storage requires a registry-qualified image name when registry aliases are configured",
		)
	}

	if c.search != nil && len(c.search) == 0 {
		return errors.New(
			"native storage requires a registry-qualified image name when unqualified-search-registries is explicitly empty",
		)
	}

	if c.search != nil && !slices.Equal(c.search, []string{"docker.io"}) {
		return errors.New(
			"native storage requires a registry-qualified image name when search registries other than docker.io are configured",
		)
	}

	return nil
}

type registryEndpoint struct {
	Location       string `toml:"location"`
	PullFromMirror string `toml:"pull-from-mirror"`
	Insecure       bool   `toml:"insecure"`
}

type registryRule struct {
	registryEndpoint

	Prefix             string             `toml:"prefix"`
	Mirrors            []registryEndpoint `toml:"mirror"`
	Blocked            bool               `toml:"blocked"`
	MirrorByDigestOnly bool               `toml:"mirror-by-digest-only"`
}

type registryFile struct {
	Rules              []registryRule    `toml:"registry"`
	UnqualifiedSearch  []string          `toml:"unqualified-search-registries"`
	ShortNameMode      string            `toml:"short-name-mode"`
	Aliases            map[string]string `toml:"aliases"`
	CredentialHelpers  []string          `toml:"credential-helpers"`
	LayerStoreAuthTool string            `toml:"additional-layer-store-auth-helper"`
}

// LoadRegistryConfig reads the main v2 configuration followed by the .conf
// drop-ins in lexical order. A drop-in replaces each matching prefix entirely.
func LoadRegistryConfig(path, dropinDir string) (*RegistryConfig, error) {
	return loadRegistryConfig(registryPaths(path, dropinDir), nil)
}

type registryConfigPaths struct {
	main    string
	dropIns string
}

func registryPaths(path, dropinDir string) registryConfigPaths {
	if path == "" {
		path = DefaultRegistriesConfigPath
	}

	if dropinDir == "" {
		dropinDir = DefaultRegistriesConfigDir
	}

	return registryConfigPaths{main: path, dropIns: dropinDir}
}

func loadRegistryConfig(
	paths registryConfigPaths,
	previous *RegistryConfig,
) (*RegistryConfig, error) {
	mainData, mainErr := os.ReadFile(paths.main)
	if mainErr != nil &&
		(!errors.Is(mainErr, fs.ErrNotExist) || previous != nil && previous.mainPresent) {
		return nil, fmt.Errorf("read native registry config %s: %w", paths.main, mainErr)
	}

	dropins, err := os.ReadDir(paths.dropIns)
	if err != nil &&
		(!errors.Is(err, fs.ErrNotExist) || previous != nil && previous.dropInsPresent) {
		return nil, fmt.Errorf("read native registry drop-ins %s: %w", paths.dropIns, err)
	}

	files := make([]registryFileContent, 0, len(dropins)+1)
	if mainErr == nil {
		files = append(files, registryFileContent{path: paths.main, data: mainData})
	}

	for _, entry := range dropins {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".conf" {
			path := filepath.Join(paths.dropIns, entry.Name())

			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read native registry config %s: %w", path, err)
			}

			files = append(files, registryFileContent{path: path, data: data})
		}
	}

	identities := make([]registryFileIdentity, 0, len(files))
	for _, file := range files {
		identities = append(
			identities,
			registryFileIdentity{path: file.path, digest: sha256.Sum256(file.data)},
		)
	}

	if previous != nil && previous.mainPresent == (mainErr == nil) &&
		previous.dropInsPresent == (err == nil) && slices.Equal(previous.files, identities) {
		return previous, nil
	}

	byPrefix := make(map[string]registryRule)
	shortNames := registryFile{Aliases: make(map[string]string)}

	for _, file := range files {
		if err := mergeRegistryFile(file, byPrefix, &shortNames); err != nil {
			return nil, err
		}
	}

	config := &RegistryConfig{
		rules:          make([]registryRule, 0, len(byPrefix)),
		search:         shortNames.UnqualifiedSearch,
		hasAliases:     len(shortNames.Aliases) != 0,
		mainPresent:    mainErr == nil,
		dropInsPresent: err == nil,
		files:          identities,
	}

	for _, rule := range byPrefix {
		config.rules = append(config.rules, rule)
	}

	slices.SortFunc(config.rules, func(a, b registryRule) int {
		return strings.Compare(a.Prefix, b.Prefix)
	})

	return config, nil
}

type registryFileContent struct {
	path string
	data []byte
}

type registryFileIdentity struct {
	path   string
	digest [sha256.Size]byte
}

func mergeRegistryFile(
	file registryFileContent,
	byPrefix map[string]registryRule,
	shortNames *registryFile,
) error {
	var config registryFile

	path := file.path

	metadata, err := toml.Decode(string(file.data), &config)
	if err != nil {
		return fmt.Errorf("parse native registry config %s: %w", path, err)
	}

	if metadata.IsDefined("registries") {
		return fmt.Errorf("native registry config %s must use registries.conf v2", path)
	}

	if keys := metadata.Undecoded(); len(keys) != 0 {
		return fmt.Errorf("unsupported native registry config keys in %s: %v", path, keys)
	}

	if len(config.CredentialHelpers) > 0 &&
		!slices.Equal(config.CredentialHelpers, []string{"containers-auth.json"}) {
		return fmt.Errorf("unsupported credential-helpers in native registry config %s", path)
	}

	switch config.ShortNameMode {
	case "", "disabled", "permissive", "enforcing":
	default:
		return fmt.Errorf("invalid short-name-mode %q in %s", config.ShortNameMode, path)
	}

	for i, entry := range config.UnqualifiedSearch {
		host := strings.TrimRight(entry, "/")
		if !validRegistryHost(host) {
			return fmt.Errorf("invalid unqualified search registry %q in %s", entry, path)
		}

		config.UnqualifiedSearch[i] = host
	}

	if config.UnqualifiedSearch != nil {
		shortNames.UnqualifiedSearch = config.UnqualifiedSearch
	}

	for name, alias := range config.Aliases {
		if alias == "" {
			delete(shortNames.Aliases, name)
		} else {
			shortNames.Aliases[name] = alias
		}
	}

	seen := make(map[string]bool)
	locations := make(map[string]registryRule)

	for i := range config.Rules {
		rule := &config.Rules[i]
		if err := rule.normalize(); err != nil {
			return fmt.Errorf("invalid registry rule in %s: %w", path, err)
		}

		location := rule.Location
		if location == "" {
			location = rule.Prefix
		}

		if other, ok := locations[location]; ok &&
			(other.Blocked != rule.Blocked || other.Insecure != rule.Insecure) {
			return fmt.Errorf("conflicting settings for registry %q in %s", location, path)
		}

		locations[location] = *rule

		if !seen[rule.Prefix] {
			seen[rule.Prefix] = true
			byPrefix[rule.Prefix] = *rule
		}
	}

	return nil
}

func (r *registryRule) normalize() error {
	r.Location = strings.TrimRight(r.Location, "/")
	r.Prefix = strings.TrimRight(r.Prefix, "/")

	if r.Prefix == "" {
		r.Prefix = r.Location
	}

	if suffix, wildcard := strings.CutPrefix(r.Prefix, "*."); wildcard {
		if strings.Contains(suffix, ":") || !validRegistryHost("registry."+suffix) {
			return fmt.Errorf("invalid wildcard registry prefix %q", r.Prefix)
		}
	} else if !validRegistryLocation(r.Prefix) || r.Location == "" {
		return fmt.Errorf("invalid registry prefix %q or missing location", r.Prefix)
	}

	if r.Location != "" && !validRegistryLocation(r.Location) {
		return fmt.Errorf("invalid registry location %q", r.Location)
	}

	if r.PullFromMirror != "" {
		return fmt.Errorf("pull-from-mirror is only valid for a mirror of %q", r.Prefix)
	}

	for i := range r.Mirrors {
		mirror := &r.Mirrors[i]
		mirror.Location = strings.TrimRight(mirror.Location, "/")

		if !validRegistryLocation(mirror.Location) {
			return fmt.Errorf(
				"invalid mirror location %q for registry prefix %q",
				mirror.Location,
				r.Prefix,
			)
		}

		if r.MirrorByDigestOnly && mirror.PullFromMirror != "" {
			return fmt.Errorf(
				"registry %q combines mirror-by-digest-only and pull-from-mirror",
				r.Prefix,
			)
		}

		switch mirror.PullFromMirror {
		case "", "all", "digest-only", "tag-only":
		default:
			return fmt.Errorf(
				"invalid pull-from-mirror setting %q for %q",
				mirror.PullFromMirror,
				mirror.Location,
			)
		}
	}

	return nil
}

func validRegistryHost(host string) bool {
	if host == "" || strings.ContainsAny(host, "/@") {
		return false
	}

	ref, err := reference.Parse(host + "/registry-validation")
	if err != nil {
		return false
	}

	named, ok := ref.(reference.Named)

	return ok && reference.Domain(named) == host &&
		(host == "localhost" || strings.ContainsAny(host, ".:"))
}

func validRegistryLocation(location string) bool {
	if !strings.Contains(location, "/") {
		return validRegistryHost(location)
	}

	ref, err := reference.Parse(location)
	if err != nil {
		return false
	}

	named, ok := ref.(reference.Named)

	return ok && named.Name() == location && validRegistryHost(reference.Domain(named))
}

// Sources returns the eligible mirrors in configuration order, followed by
// the primary when allowed. An attempt gets every blob from the source that
// provided its manifest.
func (c *RegistryConfig) Sources(ref string) ([]RegistrySource, error) {
	named, err := reference.ParseNamed(ref)
	if err != nil {
		return nil, fmt.Errorf("invalid native registry reference %q: %w", ref, err)
	}

	named = reference.TagNameOnly(named)
	ref = named.String()
	// Match repository scopes and preserve the original tag or digest on rewrite.
	rule, matched := c.match(named.Name())

	if rule == nil {
		return []RegistrySource{{Reference: ref, Primary: true}}, nil
	}

	_, byDigest := named.(reference.Canonical)
	sources := make([]RegistrySource, 0, len(rule.Mirrors)+1)

	var mirrorError error

	for _, mirror := range rule.Mirrors {
		if !mirror.matches(byDigest, rule.MirrorByDigestOnly) {
			continue
		}

		source, err := c.source(mirror, ref, matched, false)
		if err != nil {
			mirrorError = errors.Join(mirrorError, err)

			continue
		}

		if source.Reference != "" {
			sources = append(sources, source)
		}
	}

	if !rule.Blocked {
		source, err := c.source(rule.registryEndpoint, ref, matched, true)
		if err != nil {
			return nil, err
		}

		if source.Reference != "" {
			sources = append(sources, source)
		}
	}

	if len(sources) == 0 {
		if mirrorError != nil {
			return nil, mirrorError
		}

		return nil, fmt.Errorf("%w: %s", ErrRegistryBlocked, ref)
	}

	return sources, nil
}

func (e registryEndpoint) matches(digest, digestOnly bool) bool {
	if digestOnly || e.PullFromMirror == "digest-only" {
		return digest
	}

	return e.PullFromMirror != "tag-only" || !digest
}

func (c *RegistryConfig) source(
	e registryEndpoint,
	logical string,
	matched int,
	primary bool,
) (RegistrySource, error) {
	physical := logical
	if e.Location != "" {
		physical = e.Location + logical[matched:]
	}

	named, err := reference.ParseNamed(physical)
	if err != nil {
		return RegistrySource{}, fmt.Errorf(
			"rewrite native registry reference %q to %q: %w",
			logical,
			physical,
			err,
		)
	}

	if rule, _ := c.match(named.Name()); rule != nil && rule.Blocked {
		return RegistrySource{}, nil
	}

	return RegistrySource{Reference: physical, Insecure: e.Insecure, Primary: primary}, nil
}

func (c *RegistryConfig) match(ref string) (selected *registryRule, matchedBytes int) {
	var rule *registryRule

	length := 0

	for i := range c.rules {
		candidate := &c.rules[i]
		if matched := registryPrefixLength(ref, candidate.Prefix); matched != 0 &&
			(rule == nil || len(candidate.Prefix) > len(rule.Prefix)) {
			rule, length = candidate, matched
		}
	}

	return rule, length
}

func registryPrefixLength(ref, prefix string) int {
	length := len(prefix)

	if suffix, wildcard := strings.CutPrefix(prefix, "*"); wildcard {
		host, _, _ := strings.Cut(ref, "/")

		host, _, _ = strings.Cut(host, ":")
		if len(host) <= len(suffix) || !strings.HasSuffix(host, suffix) {
			return 0
		}

		return len(host)
	} else if !strings.HasPrefix(ref, prefix) {
		return 0
	}

	if length < len(ref) && !strings.ContainsRune(":/@", rune(ref[length])) {
		return 0
	}

	return length
}
