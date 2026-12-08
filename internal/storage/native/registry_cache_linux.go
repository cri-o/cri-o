package native

import (
	"context"
	"sync"

	"github.com/cri-o/cri-o/internal/log"
)

// RegistryConfigCache preserves the last effective configuration across reloads.
type RegistryConfigCache struct {
	mu      sync.Mutex
	entries map[registryConfigPaths]registryConfigState
}

type registryConfigState struct {
	config *RegistryConfig
	failed string
}

// Load returns the last good configuration together with any reload error.
// Initial loads can omit the configuration file and drop-in directory.
func (c *RegistryConfigCache) Load(
	ctx context.Context,
	path, dropIns string,
) (*RegistryConfig, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	paths := registryPaths(path, dropIns)
	state := c.entries[paths]

	config, err := loadRegistryConfig(paths, state.config)
	if err == nil {
		state = registryConfigState{config: config}
	} else {
		message := err.Error()
		if state.config != nil && state.failed != message {
			log.Errorf(
				ctx,
				"Failed to reload native registry configuration, keeping previous rules: %v",
				err,
			)
		}

		state.failed = message
	}

	if c.entries == nil {
		c.entries = make(map[registryConfigPaths]registryConfigState)
	}

	c.entries[paths] = state

	return state.config, err
}

// ReloadError is the most recent error when loading the selected files.
func (c *RegistryConfigCache) ReloadError(path, dropIns string) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.entries[registryPaths(path, dropIns)].failed
}
