package container

import (
	"errors"
	"fmt"
	"runtime"
	"strings"

	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/config/ulimits"
)

// validateUlimits validates the per-container ulimits of the CRI container
// config (KEP-5758). A ulimit set over CRI overrides the runtime default of
// the same name, -1 means unlimited.
func validateUlimits(criUlimits []*types.Ulimit) error {
	if runtime.GOOS != "linux" && len(criUlimits) > 0 {
		return errors.New("per-container ulimits are only supported on linux")
	}

	names := make(map[string]struct{}, len(criUlimits))

	for _, ulimit := range criUlimits {
		if ulimit.GetName() == "" {
			return errors.New("ulimit name cannot be empty")
		}

		// Duplicates are checked on the mapped name, a differently cased
		// name would pass a raw-name check and silently overwrite at apply
		// time.
		name := ociUlimitType(ulimit.GetName())
		if _, found := names[name]; found {
			return fmt.Errorf("duplicate ulimit name %q", ulimit.GetName())
		}

		names[name] = struct{}{}

		soft, hard := ulimit.GetSoft(), ulimit.GetHard()
		if soft == nil || hard == nil {
			return fmt.Errorf("ulimit %q: soft and hard must be set together", ulimit.GetName())
		}

		// -1 means unlimited.
		if soft.GetValue() == -1 && hard.GetValue() != -1 {
			return fmt.Errorf("ulimit %q: soft -1 requires hard -1", ulimit.GetName())
		}

		if hard.GetValue() != -1 && soft.GetValue() > hard.GetValue() {
			return fmt.Errorf(
				"ulimit %q: soft %d exceeds hard %d",
				ulimit.GetName(), soft.GetValue(), hard.GetValue(),
			)
		}
	}

	return nil
}

// SpecSetupUlimits sets the container's rlimits: the default ulimits first,
// then the CRI ulimits on top, a CRI ulimit overrides the default of the
// same name. The CRI ulimits are validated first.
func (c *container) SpecSetupUlimits(defaults []ulimits.Ulimit) error {
	criUlimits := c.Config().GetLinux().GetSecurityContext().GetUlimits()
	if err := validateUlimits(criUlimits); err != nil {
		return err
	}

	specgen := c.Spec()
	specgen.ClearProcessRlimits()

	for _, u := range defaults {
		specgen.AddProcessRlimits(u.Name, u.Hard, u.Soft)
	}

	for _, ulimit := range criUlimits {
		// The kernel or OCI runtime rejects names it does not support.
		specgen.AddProcessRlimits(
			ociUlimitType(ulimit.GetName()),
			ulimitValue(ulimit.GetHard().GetValue()),
			ulimitValue(ulimit.GetSoft().GetValue()),
		)
	}

	return nil
}

// ociUlimitType maps a CRI ulimit name to the OCI rlimit type, the same
// mapping internal/config/ulimits uses for the default ulimits.
func ociUlimitType(name string) string {
	return "RLIMIT_" + strings.ToUpper(name)
}

// ulimitValue converts a CRI ulimit value to an OCI rlimit value: -1 is
// unlimited (RLIM_INFINITY), other negative values are capped to 0 per the KEP.
func ulimitValue(value int64) uint64 {
	if value == -1 {
		return ^uint64(0)
	}

	if value < 0 {
		return 0
	}

	return uint64(value)
}
