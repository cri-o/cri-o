package native

import (
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
)

// PolicyCache loads policies on file changes. Verification still reads trust
// material on use and uses the last valid policy if reloading fails.
type PolicyCache struct {
	mu       sync.Mutex
	policies map[string]cachedPolicy
}

type cachedPolicy struct {
	info   os.FileInfo
	parsed *Policy
}

// Load returns the current policy, or the last valid policy and the reload
// error. A failed initial load returns no policy.
func (c *PolicyCache) Load(path string) (*Policy, error) {
	if path == "" {
		path = DefaultPolicyPath
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cached := c.policies[path]

	file, info, err := openRegularFile(path)
	if err != nil {
		return cached.parsed, fmt.Errorf("read image policy %s: %w", path, err)
	}
	defer file.Close()

	if samePolicyFile(cached.info, info) {
		return cached.parsed, nil
	}

	data, err := io.ReadAll(file)
	if err != nil {
		return cached.parsed, fmt.Errorf("read image policy %s: %w", path, err)
	}

	policy, err := parsePolicyFile(data, path)
	if err != nil {
		return cached.parsed, err
	}

	if c.policies == nil {
		c.policies = make(map[string]cachedPolicy)
	}

	c.policies[path] = cachedPolicy{info: info, parsed: policy}

	return policy, nil
}

func samePolicyFile(previous, current os.FileInfo) bool {
	if previous == nil || !os.SameFile(previous, current) {
		return false
	}

	before, beforeOK := previous.Sys().(*syscall.Stat_t)
	after, afterOK := current.Sys().(*syscall.Stat_t)

	return beforeOK && afterOK && before.Ctim == after.Ctim && before.Mtim == after.Mtim &&
		previous.Size() == current.Size()
}
