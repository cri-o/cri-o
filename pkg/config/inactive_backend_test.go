package config_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cri-o/cri-o/pkg/config"
)

func TestInactiveBackendOptions(t *testing.T) {
	for _, tt := range []struct {
		name        string
		config      string
		dropIn      string
		explicitCLI []string
		want        []string
	}{
		{
			name: "legacy startup warns for staged native overrides",
			config: `
[crio]
root = "/active-legacy"
[crio.store]
root = "/staged-native"
runroot = "/staged-native-run"
imagestore = "/staged-native-images"
[crio.image]
registries_conf_dir = "/staged-native-config"
pause_image = "registry.example/pause:latest"
`,
			want: []string{"crio.store.runroot", "crio.store.imagestore", "crio.image.registries_conf_dir"},
		},
		{
			name: "native startup warns once for effective staged legacy overrides",
			config: `
[crio]
image_backend = "native"
root = "/staged-legacy"
[crio.store]
root = "/active-native"
[crio.image]
short_name_mode = "disabled"
default_transport = "dir:"
[crio.runtime]
uid_mappings = "0:100000:65536"
`,
			dropIn: `
[crio]
internal_repair = false
[crio.image]
default_transport = "docker://"
`,
			explicitCLI: []string{"root", "runroot", "pause-image", "registries-conf"},
			want: []string{
				"--root", "--runroot", "crio.internal_repair", "crio.image.short_name_mode", "crio.runtime.uid_mappings",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.DefaultConfigWithoutStorage()
			if err != nil {
				t.Fatal(err)
			}

			loadInactiveBackendConfig(t, cfg, tt.config)

			if tt.dropIn != "" {
				loadInactiveBackendConfig(t, cfg, tt.dropIn)
			}

			options := cfg.InactiveBackendOptions(func(flag string) bool {
				return slices.Contains(tt.explicitCLI, flag)
			})
			if !slices.Equal(options, tt.want) {
				t.Errorf("ignored options = %v, want %v", options, tt.want)
			}
		})
	}
}

func TestInactiveBackendOptionsWithDefaultTemplate(t *testing.T) {
	defaults, err := config.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}

	var data bytes.Buffer
	if err := defaults.WriteTemplate(true, &data); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfigWithoutStorage()
	if err != nil {
		t.Fatal(err)
	}

	loadInactiveBackendConfig(t, cfg, data.String())

	for _, backend := range []config.ImageBackend{config.ImageBackendLegacy, config.ImageBackendNative} {
		cfg.ImageBackend = backend
		if options := cfg.InactiveBackendOptions(nil); len(options) != 0 {
			t.Errorf("%s startup warned for default options: %v", backend, options)
		}
	}
}

func loadInactiveBackendConfig(t *testing.T, cfg *config.Config, data string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "crio.conf")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cfg.UpdateFromDropInFile(t.Context(), path); err != nil {
		t.Fatal(err)
	}
}
