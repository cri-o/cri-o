package sandbox

import (
	"errors"
	"fmt"

	"github.com/sirupsen/logrus"

	"github.com/cri-o/cri-o/internal/config/nsmgr"
	"github.com/cri-o/cri-o/internal/lib/namespace"
	"github.com/cri-o/cri-o/internal/oci"
)

func (s *Sandbox) AddManagedNamespaces(namespaces []nsmgr.Namespace) {
	// if the namespace structure wasn't initialized, we have nothing to do here
	if namespaces == nil {
		return
	}

	for _, ns := range namespaces {
		// skip any nil entries
		if ns == nil {
			continue
		}

		switch ns.Type() {
		case nsmgr.IPCNS:
			s.ipcns = ns
		case nsmgr.UTSNS:
			s.utsns = ns
		case nsmgr.NETNS:
			s.netns = ns
		case nsmgr.USERNS:
			s.userns = ns
		default:
			// this should never happen, as we control the NSTypes
			panic(fmt.Errorf("unknown namespace type %s", ns))
		}
	}
}

// NamespacePaths returns all the paths of the namespaces of the sandbox. If a namespace is not
// managed by the sandbox, the namespace of the infra container will be returned.
// It returns a slice of ManagedNamespaces.
func (s *Sandbox) NamespacePaths() []*namespace.ManagedNamespace {
	pid := infraPid(s.InfraContainer())

	typesAndPaths := make([]*namespace.ManagedNamespace, 0, nsmgr.ManagedNamespacesNum)

	if ipc := nsPathGivenInfraPid(s.ipcns, nsmgr.IPCNS, pid); ipc != "" {
		typesAndPaths = append(typesAndPaths, namespace.NewManagedNamespace(ipc, nsmgr.IPCNS))
	}

	if net := nsPathGivenInfraPid(s.netns, nsmgr.NETNS, pid); net != "" {
		typesAndPaths = append(typesAndPaths, namespace.NewManagedNamespace(net, nsmgr.NETNS))
	}

	if uts := nsPathGivenInfraPid(s.utsns, nsmgr.UTSNS, pid); uts != "" {
		typesAndPaths = append(typesAndPaths, namespace.NewManagedNamespace(uts, nsmgr.UTSNS))
	}

	if user := nsPathGivenInfraPid(s.userns, nsmgr.USERNS, pid); user != "" {
		typesAndPaths = append(typesAndPaths, namespace.NewManagedNamespace(user, nsmgr.USERNS))
	}

	return typesAndPaths
}

// RemoveManagedNamespaces removes the formerly mounted namespace.
// Must be stopped first or this will fail.
func (s *Sandbox) RemoveManagedNamespaces() error {
	return s.runFunctionOnNamespaces(func(ns nsmgr.Namespace) error {
		return ns.Remove()
	})
}

// RemoveManagedNamespacesExceptNet removes every managed namespace
// except the network namespace. It is used while CNI teardown is still
// pending so a later DEL retry keeps the same netns path; the netns is
// removed by RemoveManagedNamespaces after teardown succeeds.
func (s *Sandbox) RemoveManagedNamespacesExceptNet() error {
	errs := make([]error, 0)

	for _, ns := range []nsmgr.Namespace{s.utsns, s.ipcns, s.userns} {
		if ns == nil {
			continue
		}

		if err := ns.Remove(); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) != 0 {
		return fmt.Errorf("removing namespaces encountered the following errors %v", errs)
	}

	return nil
}

func (s *Sandbox) runFunctionOnNamespaces(toRun func(nsmgr.Namespace) error) error {
	errs := make([]error, 0)

	allNamespaces := []nsmgr.Namespace{s.utsns, s.ipcns, s.netns, s.userns}
	for _, ns := range allNamespaces {
		if ns == nil {
			continue
		}

		if err := toRun(ns); err != nil {
			errs = append(errs, err)
		}
	}

	var err error
	if len(errs) != 0 {
		err = fmt.Errorf("removing namespaces encountered the following errors %v", errs)
	}

	return err
}

// NetNs specific functions

// NetNsPath returns the path to the network namespace of the sandbox.
// If the sandbox uses the host namespace, the empty string is returned.
func (s *Sandbox) NetNsPath() string {
	return s.nsPath(s.netns, nsmgr.NETNS)
}

// NetNsJoin attempts to join the sandbox to an existing network namespace
// This will fail if the sandbox is already part of a network namespace.
func (s *Sandbox) NetNsJoin(nspath string) error {
	ns, err := nsJoin(nspath, nsmgr.NETNS, s.netns)
	// Regardless of error, set the namespace
	s.netns = ns
	// Only error if the sandbox is not stopped
	if err != nil && !s.stopped {
		return err
	}

	return nil
}

// IpcNs specific functions

// IpcNsPath returns the path to the network namespace of the sandbox.
// If the sandbox uses the host namespace, the empty string is returned.
func (s *Sandbox) IpcNsPath() string {
	return s.nsPath(s.ipcns, nsmgr.IPCNS)
}

// IpcNsJoin attempts to join the sandbox to an existing IPC namespace
// This will fail if the sandbox is already part of a IPC namespace.
func (s *Sandbox) IpcNsJoin(nspath string) error {
	if s.stopped {
		return nil
	}

	ns, err := nsJoin(nspath, nsmgr.IPCNS, s.ipcns)
	// Regardless of error, set the namespace
	s.ipcns = ns
	// Only error if the sandbox is not stopped
	if err != nil && !s.stopped {
		return err
	}

	return nil
}

// UtsNs specific functions

// UtsNsPath returns the path to the network namespace of the sandbox.
// If the sandbox uses the host namespace, the empty string is returned.
func (s *Sandbox) UtsNsPath() string {
	return s.nsPath(s.utsns, nsmgr.UTSNS)
}

// UtsNsJoin attempts to join the sandbox to an existing UTS namespace
// This will fail if the sandbox is already part of a UTS namespace.
func (s *Sandbox) UtsNsJoin(nspath string) error {
	if s.stopped {
		return nil
	}

	ns, err := nsJoin(nspath, nsmgr.UTSNS, s.utsns)
	// Regardless of error, set the namespace
	s.utsns = ns
	// Only error if the sandbox is not stopped
	if err != nil && !s.stopped {
		return err
	}

	return nil
}

// UserNs specific functions

// UserNsPath returns the path to the user namespace of the sandbox.
// If the sandbox uses the host namespace, the empty string is returned.
func (s *Sandbox) UserNsPath() string {
	return s.nsPath(s.userns, nsmgr.USERNS)
}

// UserNsJoin attempts to join the sandbox to an existing User namespace
// This will fail if the sandbox is already part of a User namespace.
func (s *Sandbox) UserNsJoin(nspath string) error {
	ns, err := nsJoin(nspath, nsmgr.USERNS, s.userns)
	// Regardless of error, set the namespace
	s.userns = ns
	// Only error if the sandbox is not stopped
	if err != nil && !s.stopped {
		return err
	}

	return nil
}

// PidNs specific functions

// PidNsPath returns the path to the pid namespace of the sandbox.
// If the sandbox uses the host namespace, the empty string is returned.
func (s *Sandbox) PidNsPath() string {
	return s.nsPath(nil, nsmgr.PIDNS)
}

// nsJoin checks if the current iface is nil, and if so gets the namespace at nsPath.
func nsJoin(
	nsPath string,
	nsType nsmgr.NSType,
	currentIface nsmgr.Namespace,
) (nsmgr.Namespace, error) {
	if currentIface != nil {
		return currentIface, fmt.Errorf(
			"sandbox already has a %s namespace, cannot join another",
			nsType,
		)
	}

	return nsmgr.GetNamespace(nsPath, nsType)
}

// nsPath returns the path to a namespace of the sandbox.
// If the sandbox uses the host namespace, nil is returned.
func (s *Sandbox) nsPath(ns nsmgr.Namespace, nsType nsmgr.NSType) string {
	return nsPathGivenInfraPid(ns, nsType, infraPid(s.InfraContainer()))
}

// infraPid returns the pid of the passed in infra container
// if the infra container is nil, pid is returned negative.
func infraPid(infra *oci.Container) int {
	pid := -1

	if infra != nil && !infra.Spoofed() {
		var err error

		pid, err = infra.Pid()
		// There are some cases where ErrNotInitialized is expected.
		// For instance, when we're creating a pod sandbox while managing namespace lifecycle,
		// we create the network stack before we create the infra container.
		// Since we're pinning namespaces, we already have the namespace we need.
		// Later users of this pid will either find we have a valid pinned namespace (which we will in this case),
		// or find we have an invalid /proc entry (a negative pid).
		// Thus, we don't need to error here if the pid is not initialized
		if err != nil && !errors.Is(err, oci.ErrNotInitialized) {
			logrus.Errorf("Pid for infra container %s not found: %v", infra.ID(), err)
		}
	}

	return pid
}

// nsPathGivenInfraPid allows callers to cache the infra pid, rather than
// calling a container.State() in batch operations.
func nsPathGivenInfraPid(ns nsmgr.Namespace, nsType nsmgr.NSType, infraPid int) string {
	// caller is responsible for checking if infraContainer
	// is valid. If not, infraPid should be less than or equal to 0
	if ns == nil {
		if infraPid > 0 {
			return nsmgr.NamespacePathFromProc(nsType, infraPid)
		}

		return ""
	}

	return ns.Path()
}
