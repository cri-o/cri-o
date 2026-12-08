package native

import (
	"errors"
	"os"

	selinux "github.com/opencontainers/selinux/go-selinux"
)

// ValidateHost checks native prerequisites without opening either backend.
func ValidateHost(confinement bool) error {
	if os.Geteuid() != 0 {
		return errors.New("native storage requires root")
	}

	if confinement && selinux.GetEnabled() {
		return errors.New("native storage does not yet support SELinux confinement")
	}

	return nil
}
