package config

import (
	"fmt"
	"slices"

	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
)

// ImageBackend identifies the backend that owns the node's images and root filesystems.
type ImageBackend string

const (
	ImageBackendLegacy ImageBackend = "legacy"
	ImageBackendNative ImageBackend = "native"
)

// NativeStoreConfig holds the paths owned by the native backend.
type NativeStoreConfig struct {
	Root             string   `json:"root"              toml:"root"`
	RunRoot          string   `json:"runroot"           toml:"runroot"`
	ImageStore       string   `json:"imagestore"        toml:"imagestore"`
	AdditionalStores []string `json:"additional_stores" toml:"additional_stores"`
}

// ResolveImageBackend returns the backend selected by the merged configuration.
func (c *RootConfig) ResolveImageBackend() (ImageBackend, error) {
	switch c.ImageBackend {
	case "", ImageBackendLegacy:
		return ImageBackendLegacy, nil
	case ImageBackendNative:
		return ImageBackendNative, nil
	default:
		return "", fmt.Errorf("invalid image_backend %q: expected legacy or native", c.ImageBackend)
	}
}

// RequireLegacyStorage guards code paths that still use containers/storage.
func (c *RootConfig) RequireLegacyStorage() error {
	backend, err := c.ResolveImageBackend()
	if err != nil {
		return err
	}

	if backend == ImageBackendNative {
		return fmt.Errorf("image_backend %q is unavailable for this command", backend)
	}

	return nil
}

// ApplyStorageDefaults fills in storage defaults after the configuration files
// and backend selector have been merged, before applying CLI storage overrides.
func (c *Config) ApplyStorageDefaults() error {
	backend, err := c.ResolveImageBackend()
	if err != nil {
		return err
	}

	if backend == ImageBackendNative {
		if c.SystemContext.SystemRegistriesConfPath == "" {
			c.SystemContext.SystemRegistriesConfPath = c.RegistriesConf
			c.nativeRegistryPathDefaulted = true
		}

		if c.SystemContext.SystemRegistriesConfDirPath == "" {
			c.SystemContext.SystemRegistriesConfDirPath = c.RegistriesConfDir
			c.nativeRegistryDirDefaulted = true
		}

		return nil
	}

	options, err := storage.DefaultStoreOptions()
	if err != nil {
		return err
	}

	if c.Root == "" {
		c.Root = options.GraphRoot
	}

	if c.RunRoot == "" {
		c.RunRoot = options.RunRoot
	}

	if c.Storage == "" {
		c.Storage = options.GraphDriverName
	}

	if !c.imageStoreConfigured && c.ImageStore == "" {
		c.ImageStore = options.ImageStore
	}

	if len(c.StorageOptions) == 0 {
		c.StorageOptions = options.GraphDriverOptions
	} else {
		c.StorageOptions = removeDupStorageOpts(
			slices.Concat(options.GraphDriverOptions, c.StorageOptions),
		)
	}

	c.pullOptions = options.PullOptions

	return nil
}

// LegacyRegistryContext recovers the legacy registry configuration before a
// native selection supplied its own defaults. Explicit overrides apply to both.
func (c *Config) LegacyRegistryContext() types.SystemContext {
	sys := *c.SystemContext
	if c.nativeRegistryPathDefaulted {
		sys.SystemRegistriesConfPath = ""
	}

	if c.nativeRegistryDirDefaulted {
		sys.SystemRegistriesConfDirPath = ""
	}

	return sys
}
