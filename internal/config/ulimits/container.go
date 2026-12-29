package ulimits

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/opencontainers/runtime-tools/generate"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// ApplyContainer overrides matching defaults in the Linux container's OCI spec.
func ApplyContainer(specgen *generate.Generator, limits []*types.Ulimit) error {
	seen := make(map[string]bool, len(limits))
	overrides := make([]Ulimit, 0, len(limits))

	for _, limit := range limits {
		name := limit.GetName()
		if seen[name] {
			return fmt.Errorf("duplicate ulimit %q", name)
		}

		seen[name] = true

		override, err := containerLimit(limit)
		if err != nil {
			return err
		}

		overrides = append(overrides, override)
	}

	// Keep the spec unchanged if any entry in the request is invalid.
	for _, u := range overrides {
		specgen.AddProcessRlimits(u.Name, u.Hard, u.Soft)
	}

	return nil
}

func containerLimit(limit *types.Ulimit) (Ulimit, error) {
	name := limit.GetName()

	switch name {
	case "as", "core", "cpu", "data", "fsize", "locks", "memlock", "msgqueue",
		"nice", "nofile", "nproc", "rss", "rtprio", "rttime", "sigpending", "stack":
	default:
		return Ulimit{}, fmt.Errorf("invalid ulimit name %q", name)
	}

	if limit.GetSoft() == nil || limit.GetHard() == nil {
		return Ulimit{}, fmt.Errorf("ulimit %q requires both soft and hard limits", name)
	}

	soft, hard := limit.GetSoft().GetValue(), limit.GetHard().GetValue()
	if soft < -1 || hard < -1 {
		return Ulimit{}, fmt.Errorf("ulimit %q values must be -1 or non-negative: soft=%d, hard=%d", name, soft, hard)
	}

	// Linux rejects RLIM_INFINITY for NOFILE even for privileged processes.
	if name == "nofile" && hard == -1 {
		data, err := os.ReadFile("/proc/sys/fs/nr_open")
		if err != nil {
			return Ulimit{}, fmt.Errorf("reading maximum nofile limit: %w", err)
		}

		hard, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			return Ulimit{}, fmt.Errorf("parsing maximum nofile limit: %w", err)
		}

		if soft == -1 {
			soft = hard
		}
	}

	if hard != -1 && (soft == -1 || soft > hard) {
		return Ulimit{}, fmt.Errorf("ulimit %q soft limit %d exceeds hard limit %d", name, soft, hard)
	}

	// Converting -1 to uint64 yields OCI's unlimited value.
	return Ulimit{Name: "RLIMIT_" + strings.ToUpper(name), Soft: uint64(soft), Hard: uint64(hard)}, nil
}
