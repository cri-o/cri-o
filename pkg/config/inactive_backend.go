package config

import (
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.podman.io/storage"
)

const (
	defaultNativeRoot                   = "/var/lib/crio"
	defaultNativeRunRoot                = "/run/crio"
	defaultNativeRegistries             = "/etc/crio/registries.conf"
	defaultNativeRegistryDir            = "/etc/crio/registries.conf.d"
	defaultNativeParallelLayerDownloads = 6
	defaultImageTransport               = "docker://"
	defaultShortNameMode                = "enforcing"
	defaultMinimumMappableID            = -1
)

func (c *Config) recordConfiguredOptions(keys []toml.Key) {
	if c.configuredOptions == nil {
		c.configuredOptions = make(map[string]bool)
	}

	for _, key := range keys {
		if len(key) == 2 || len(key) == 3 {
			c.configuredOptions[strings.Join(key, ".")] = true
		}
	}
}

// InactiveBackendOptions returns explicitly configured options that the
// selected backend does not use. Default-valued file settings are omitted
// so generated configuration can be used without startup warnings.
func (c *Config) InactiveBackendOptions(flagSet func(string) bool) []string {
	backend, err := c.ResolveImageBackend()
	if err != nil {
		return nil
	}

	type option struct {
		key, flag string
		changed   bool
	}

	var options []option

	if backend == ImageBackendNative {
		var legacyStorage storage.StoreOptions

		// Generated legacy configurations include defaults from storage.conf.
		// A failure to read those optional defaults cannot affect native startup.
		if c.configuredOptions["crio.root"] ||
			c.configuredOptions["crio.runroot"] ||
			c.configuredOptions["crio.imagestore"] ||
			c.configuredOptions["crio.storage_driver"] ||
			c.configuredOptions["crio.storage_option"] {
			defaults, err := storage.DefaultStoreOptions()
			if err == nil {
				legacyStorage = defaults
			}
		}

		options = []option{
			{"crio.root", "root", c.Root != legacyStorage.GraphRoot},
			{"crio.runroot", "runroot", c.RunRoot != legacyStorage.RunRoot},
			{"crio.imagestore", "imagestore", c.ImageStore != legacyStorage.ImageStore},
			{"crio.storage_driver", "storage-driver", c.Storage != legacyStorage.GraphDriverName},
			{
				"crio.storage_option",
				"storage-opt",
				!slices.Equal(c.StorageOptions, legacyStorage.GraphDriverOptions),
			},
			{
				"crio.internal_repair",
				"internal-repair",
				!c.InternalRepair,
			},
			{
				"crio.clean_shutdown_file",
				"clean-shutdown-file",
				c.CleanShutdownFile != CrioCleanShutdownFile,
			},
			{
				"crio.image.default_transport",
				"default-transport",
				c.DefaultTransport != defaultImageTransport,
			},
			{
				"crio.image.short_name_mode",
				"short-name-mode",
				c.ShortNameMode != defaultShortNameMode,
			},
			{
				"crio.image.big_files_temporary_dir",
				"big-files-temporary-dir",
				c.BigFilesTemporaryDir != "",
			},
			{
				"crio.image.auto_reload_registries",
				"auto-reload-registries",
				c.AutoReloadRegistries,
			},
			{"crio.runtime.uid_mappings", "uid-mappings", c.UIDMappings != ""},
			{"crio.runtime.gid_mappings", "gid-mappings", c.GIDMappings != ""},
			{
				"crio.runtime.minimum_mappable_uid",
				"minimum-mappable-uid",
				c.MinimumMappableUID != defaultMinimumMappableID,
			},
			{
				"crio.runtime.minimum_mappable_gid",
				"minimum-mappable-gid",
				c.MinimumMappableGID != defaultMinimumMappableID,
			},
		}
	} else {
		// The native root also anchors the transition record when legacy is active.
		options = []option{
			{"crio.store.runroot", "", c.NativeStore.RunRoot != defaultNativeRunRoot},
			{
				"crio.store.imagestore",
				"",
				c.NativeStore.ImageStore != "",
			},
			{
				"crio.store.additional_stores",
				"",
				len(c.NativeStore.AdditionalStores) != 0,
			},
			{"crio.image.registries_conf", "", c.RegistriesConf != defaultNativeRegistries},
			{
				"crio.image.registries_conf_dir",
				"",
				c.RegistriesConfDir != defaultNativeRegistryDir,
			},
			{
				"crio.image.max_parallel_layer_downloads",
				"",
				c.MaxParallelLayerDownloads != defaultNativeParallelLayerDownloads,
			},
		}
	}

	var unused []string

	for _, option := range options {
		if option.flag != "" && flagSet != nil && flagSet(option.flag) {
			unused = append(unused, "--"+option.flag)
		} else if option.changed && c.configuredOptions[option.key] {
			unused = append(unused, option.key)
		}
	}

	return unused
}
