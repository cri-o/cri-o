package runtimehandlerhooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/opencontainers/cgroups"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/utils/cpuset"

	"github.com/cri-o/cri-o/internal/config/cgmgr"
	"github.com/cri-o/cri-o/internal/config/node"
	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/oci"
	crioannotations "github.com/cri-o/cri-o/pkg/annotations/v2"
	"github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

const (
	// HighPerformance contains the high-performance runtime handler name.
	HighPerformance = "high-performance"
	// IrqSmpAffinityProcFile contains the default smp affinity mask configuration.
	IrqSmpAffinityProcFile = "/proc/irq/default_smp_affinity"
)

const (
	annotationTrue         = "true"
	annotationDisable      = "disable"
	annotationEnable       = "enable"
	annotationHousekeeping = "housekeeping"
	schedDomainDir         = "/proc/sys/kernel/sched_domain"
	cgroupMountPoint       = "/sys/fs/cgroup"
	irqBalanceBannedCpus   = "IRQBALANCE_BANNED_CPUS"
	irqBalancedName        = "irqbalance"
	sysCPUDir              = "/sys/devices/system/cpu"
	sysCPUSaveDir          = "/var/run/crio/cpu"
	milliCPUToCPU          = 1000
)

const (
	cgroupSubTreeControl   = "cgroup.subtree_control"
	cgroupV1QuotaFile      = "cpu.cfs_quota_us"
	cgroupV2QuotaFile      = "cpu.max"
	cpusetCpus             = "cpuset.cpus"
	cpusetCpusExclusive    = "cpuset.cpus.exclusive"
	IsolatedCPUsEnvVar     = "OPENSHIFT_ISOLATED_CPUS"
	SharedCPUsEnvVar       = "OPENSHIFT_SHARED_CPUS"
	HousekeepingCPUsEnvVar = "OPENSHIFT_HOUSEKEEPING_CPUS"
)

// ServiceManager interface for managing system services.
type ServiceManager interface {
	IsServiceEnabled(serviceName string) bool
	RestartService(serviceName string) error
}

// CommandRunner interface for running external commands.
type CommandRunner interface {
	LookPath(file string) (string, error)
	RunCommand(name string, env []string, arg ...string) error
}

// Default implementations.
type defaultServiceManager struct{}

func (d *defaultServiceManager) IsServiceEnabled(serviceName string) bool {
	return isServiceEnabled(serviceName)
}

func (d *defaultServiceManager) RestartService(serviceName string) error {
	return restartService(serviceName)
}

type defaultCommandRunner struct{}

func (d *defaultCommandRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (d *defaultCommandRunner) RunCommand(name string, env []string, arg ...string) error {
	cmd := cmdrunner.Command(name, arg...)
	if len(env) > 0 {
		cmd.Env = env
	}

	return cmd.Run()
}

var (
	serviceManager ServiceManager = &defaultServiceManager{}
	commandRunner  CommandRunner  = &defaultCommandRunner{}
)

// HighPerformanceHooks used to run additional hooks that will configure a system for the latency sensitive workloads.
type HighPerformanceHooks struct {
	cgmgr.CgroupManager

	irqBalanceConfigFile      string
	cpusetLock                sync.Mutex
	updateIRQSMPAffinityLock  sync.Mutex
	irqSMPAffinityDisabledSet map[string]struct{}
	sharedCPUs                string
	execCPUAffinity           config.ExecCPUAffinityType
	irqSMPAffinityFile        string
	sysCPUDir                 string
}

func (h *HighPerformanceHooks) PreCreate(
	ctx context.Context,
	specgen *generate.Generator,
	s *sandbox.Sandbox,
	c *oci.Container,
) error {
	log.Infof(
		ctx,
		"Run %q runtime handler pre-create hook for the container %q",
		HighPerformance,
		c.ID(),
	)

	// Catch any nil pointer issues here. Neither c nor specgen should ever be empty.
	if c == nil {
		return errors.New("PreCreate received empty container")
	}

	if specgen == nil {
		return errors.New("PreCreate received empty specgen")
	}

	if !shouldRunHooks(ctx, c.ID(), specgen.Config, s) {
		return nil
	}

	var (
		exclusiveCPUSet cpuset.CPUSet
		sharedCPUSet    cpuset.CPUSet
		err             error
	)

	if cpusString := getContainerCPUsFromSpec(specgen.Config); cpusString != "" {
		exclusiveCPUSet, err = cpuset.Parse(cpusString)
		if err != nil {
			return fmt.Errorf("failed to parse container %q cpus: %w", c.Name(), err)
		}
	}

	containerName := c.CRIContainer().GetMetadata().GetName()

	if requestedSharedCPUs(s.Annotations(), containerName) {
		if exclusiveCPUSet.IsEmpty() {
			return fmt.Errorf("no cpus found for container %q", c.Name())
		}

		sharedCPUSet, err = cpuset.Parse(h.sharedCPUs)
		if err != nil {
			return fmt.Errorf("failed to parse shared cpus: %w", err)
		}

		if sharedCPUSet.IsEmpty() {
			return fmt.Errorf(
				"shared CPUs were requested for container %q but none are defined",
				c.Name(),
			)
		}

		// We must inject the environment variables in the PreCreate stage,
		// because in the PreStart stage the process is already constructed.
		// by the low-level runtime and the environment variables are already finalized.
		injectCpusetEnv(specgen, &exclusiveCPUSet, &sharedCPUSet)

		// Cpus in oci spec only includes the exclusive CPUs.
		// If shared CPUs are requested, then we must set the CPUSet for the container additionally.
		//
		// specgen.Config.Linux.Resources.CPU.Cpus is guaranteed non-nil
		// because we check exclusiveCPUSet.IsEmpty() above.
		specgen.Config.Linux.Resources.CPU.Cpus = exclusiveCPUSet.Union(sharedCPUSet).String()
	}

	housekeepingSiblings, err := h.getHousekeepingCPUs(
		specgen.Config,
		s.Annotations(),
		containerName,
	)
	if err != nil {
		return err
	}

	if !housekeepingSiblings.IsEmpty() {
		if err := injectHousekeepingEnv(specgen, housekeepingSiblings); err != nil {
			return err
		}
	}

	return h.setExecCPUAffinity(ctx, specgen, &exclusiveCPUSet, &sharedCPUSet)
}

// setExecCPUAffinity sets ExecCPUAffinity in the container spec.
func (h *HighPerformanceHooks) setExecCPUAffinity(
	ctx context.Context,
	specgen *generate.Generator,
	exclusiveCPUSet, sharedCPUSet *cpuset.CPUSet,
) error {
	var execCPUSet cpuset.CPUSet

	switch h.execCPUAffinity {
	case config.ExecCPUAffinityTypeFirst:
		switch {
		case sharedCPUSet != nil && !sharedCPUSet.IsEmpty():
			// List() is sorted, so [0] should be the least CPU.
			execCPUSet = cpuset.New(sharedCPUSet.List()[0])
		case exclusiveCPUSet != nil && !exclusiveCPUSet.IsEmpty():
			execCPUSet = cpuset.New(exclusiveCPUSet.List()[0])
		default:
			log.Errorf(
				ctx,
				"ExecCPUAffinityType %s is set, but no CPUSet is available. Falling back to default.",
				h.execCPUAffinity,
			)
		}
	case config.ExecCPUAffinityTypeDefault:
		// Don't set ExecCPUAffinity, which means using runtime default.
	default:
		// This shouldn't happen because there's config validation.
		return fmt.Errorf("unknown ExecCPUAffinityType %s is used", h.execCPUAffinity)
	}

	log.Debugf(ctx, "Set ExecCPUAffinity to %q", execCPUSet.String())

	if !execCPUSet.IsEmpty() {
		if specgen.Config == nil {
			specgen.Config = &specs.Spec{}
		}

		if specgen.Config.Process == nil {
			specgen.Config.Process = &specs.Process{}
		}

		specgen.Config.Process.ExecCPUAffinity = &specs.CPUAffinity{Initial: execCPUSet.String()}
	}

	return nil
}

func (h *HighPerformanceHooks) PreStart(
	ctx context.Context,
	c *oci.Container,
	s *sandbox.Sandbox,
) error {
	log.Infof(
		ctx,
		"Run %q runtime handler pre-start hook for the container %q",
		HighPerformance,
		c.ID(),
	)

	cSpec := c.Spec()
	if !shouldRunHooks(ctx, c.ID(), &cSpec, s) {
		return nil
	}

	podManager, containerManagers, err := h.PodAndContainerCgroupManagers(s.CgroupParent(), c.ID())
	if err != nil {
		return err
	}

	containerName := c.CRIContainer().GetMetadata().GetName()

	sharedCPUsRequested := requestedSharedCPUs(s.Annotations(), containerName)
	if sharedCPUsRequested {
		if containerManagers, err = setSharedCPUs(c, containerManagers, h.sharedCPUs); err != nil {
			return fmt.Errorf(
				"setSharedCPUs: failed to set shared CPUs for container %q; %w",
				c.Name(),
				err,
			)
		}

		if err := injectQuotaGivenSharedCPUs(
			c,
			podManager,
			containerManagers,
			h.sharedCPUs,
		); err != nil {
			return err
		}
	}

	// disable the CPU load balancing for the container CPUs
	if shouldCPULoadBalancingBeDisabled(ctx, s.Annotations(), containerName) {
		log.Infof(ctx, "Disable CPU load balancing for container %q", c.ID())

		if err := h.setCPULoadBalancing(
			ctx,
			c,
			podManager,
			containerManagers,
			false,
			sharedCPUsRequested,
		); err != nil {
			return fmt.Errorf("set CPU load balancing: %w", err)
		}
	}

	// disable the IRQ smp load balancing for the container CPUs
	if shouldIRQLoadBalancingBeDisabled(ctx, s.Annotations(), containerName) {
		log.Infof(ctx, "Disable irq smp balancing for container %q", c.ID())

		housekeepingSiblings, err := h.getHousekeepingCPUs(&cSpec, s.Annotations(), containerName)
		if err != nil {
			return err
		}

		if err := h.setIRQLoadBalancing(ctx, c, housekeepingSiblings, false); err != nil {
			return fmt.Errorf("set IRQ load balancing: %w", err)
		}
	}

	// disable the CFS quota for the container CPUs
	if shouldCPUQuotaBeDisabled(ctx, s.Annotations(), containerName) {
		log.Infof(ctx, "Disable cpu cfs quota for container %q", c.ID())

		if err := setCPUQuota(podManager, containerManagers); err != nil {
			return fmt.Errorf("set CPU CFS quota: %w", err)
		}
	}

	// The c-state and cpu freq governor settings are saved and restored per CPU, so only
	// apply them to the exclusive CPUs: the shared CPUs are used by other containers too.
	tunedSharedCPUs := ""
	if sharedCPUsRequested {
		tunedSharedCPUs = h.sharedCPUs
	}

	// Configure c-states for the container CPUs.
	if configure, value := shouldCStatesBeConfigured(s.Annotations()); configure {
		maxLatency, err := convertAnnotationToLatency(value)
		if err != nil {
			return err
		}

		if maxLatency != "" {
			log.Infof(
				ctx,
				"Configure c-states for container %q to %q (pm_qos_resume_latency_us: %q)",
				c.ID(),
				value,
				maxLatency,
			)

			if err := setCPUPMQOSResumeLatency(c, maxLatency, tunedSharedCPUs); err != nil {
				return fmt.Errorf("set CPU PM QOS resume latency: %w", err)
			}
		}
	}

	// Configure cpu freq governor for the container CPUs.
	if configure, value := shouldFreqGovernorBeConfigured(s.Annotations()); configure {
		log.Infof(ctx, "Configure cpu freq governor for container %q to %q", c.ID(), value)
		// Set the cpu freq governor to specified value.
		if err := setCPUFreqGovernor(c, value, tunedSharedCPUs); err != nil {
			return fmt.Errorf("set CPU scaling governor: %w", err)
		}
	}

	// Pre-create exec cgroup for this container (only on cgroup v2).
	// This allows exec operations to use this pre-created cgroup with CPU affinity already configured.
	//
	// This exec cgroup is required because when the specified cpuset is exclusive, the exec process needs running
	// in the child of the container cgroup. When sharedCPUs are requested, the exec process can run in any cgroup
	// and we don't have to create a new cgroup for it.
	if h.execCPUAffinity != config.ExecCPUAffinityTypeDefault && !sharedCPUsRequested {
		if err := h.createExecCgroup(ctx, c); err != nil {
			return fmt.Errorf("failed to pre-create exec cgroup for container %q: %w", c.ID(), err)
		}
	}

	return nil
}

// createExecCgroup pre-creates an exec cgroup for the container during PreStart.
// This allows exec operations to use a pre-created cgroup with CPU affinity already configured,
// avoiding the overhead of creating a new cgroup for each exec operation.
// This is only supported on cgroup v2.
func (h *HighPerformanceHooks) createExecCgroup(ctx context.Context, c *oci.Container) error {
	// Only supported on cgroup v2
	if !node.CgroupIsV2() {
		return nil
	}

	cSpec := c.Spec()
	if cSpec.Linux == nil || cSpec.Linux.CgroupsPath == "" {
		return errors.New("container spec does not have a cgroup path")
	}

	execCgroupMgr, err := h.ExecCgroupManager(cSpec.Linux.CgroupsPath)
	if err != nil {
		return fmt.Errorf("failed to create exec cgroup manager: %w", err)
	}

	// Apply the cgroup (create it without attaching any process)
	if err = execCgroupMgr.Apply(-1); err != nil {
		return fmt.Errorf("failed to apply exec cgroup: %w", err)
	}

	// Set cpuset for exec cgroup based on the container's ExecCPUAffinity
	// This ExecCPUAffinity is supposed to be set in PreCreate.
	if cSpec.Process == nil || cSpec.Process.ExecCPUAffinity == nil ||
		cSpec.Process.ExecCPUAffinity.Initial == "" {
		return errors.New(
			"ExecCPUAffinity not set in container spec, but exec cgroup creation was requested",
		)
	}

	if err := execCgroupMgr.Set(&cgroups.Resources{
		SkipDevices: true,
		CpusetCpus:  cSpec.Process.ExecCPUAffinity.Initial,
	}); err != nil {
		return fmt.Errorf("failed to set cpuset.cpus for exec cgroup: %w", err)
	}

	log.Debugf(
		ctx,
		"Set exec cgroup cpuset.cpus to %s for container %q",
		cSpec.Process.ExecCPUAffinity.Initial,
		c.ID(),
	)

	execCgroupPath := execCgroupMgr.Path("")
	log.Debugf(ctx, "Pre-created exec cgroup at %s for container %q", execCgroupPath, c.ID())

	// Store the exec cgroup path in the container for later use by exec operations
	c.SetExecCgroupPath(execCgroupPath)

	return nil
}

func (h *HighPerformanceHooks) PreStop(
	ctx context.Context,
	c *oci.Container,
	s *sandbox.Sandbox,
) error {
	ctx, span := log.StartSpan(ctx)
	defer span.End()

	log.Infof(
		ctx,
		"Run %q runtime handler pre-stop hook for the container %q",
		HighPerformance,
		c.ID(),
	)

	cSpec := c.Spec()
	if !shouldRunHooks(ctx, c.ID(), &cSpec, s) {
		return nil
	}

	// no need to reverse the cgroup CPU CFS quota setting as the pod cgroup will be deleted anyway

	tunedSharedCPUs := ""
	if requestedSharedCPUs(s.Annotations(), c.CRIContainer().GetMetadata().GetName()) {
		tunedSharedCPUs = h.sharedCPUs
	}

	// Restore the c-state configuration for the container CPUs (only do this when the annotation is
	// present - without the annotation we do not modify the c-state).
	if configure, _ := shouldCStatesBeConfigured(s.Annotations()); configure {
		// Restore the original resume latency value.
		if err := setCPUPMQOSResumeLatency(c, "", tunedSharedCPUs); err != nil {
			return fmt.Errorf("set CPU PM QOS resume latency: %w", err)
		}
	}

	// Restore the cpu freq governor for the container CPUs (only do this when the annotation is
	// present - without the annotation we do not modify the governor).
	if configure, _ := shouldFreqGovernorBeConfigured(s.Annotations()); configure {
		// Restore the original scaling governor.
		if err := setCPUFreqGovernor(c, "", tunedSharedCPUs); err != nil {
			return fmt.Errorf("set CPU scaling governor: %w", err)
		}
	}

	return nil
}

// If CPU load balancing is enabled, then *all* containers must run this PostStop hook.
func (h *HighPerformanceHooks) PostStop(
	ctx context.Context,
	c *oci.Container,
	s *sandbox.Sandbox,
) error {
	cSpec := c.Spec()
	containerName := c.CRIContainer().GetMetadata().GetName()

	if shouldRunHooks(ctx, c.ID(), &cSpec, s) {
		// enable the IRQ smp balancing for the container CPUs
		if shouldIRQLoadBalancingBeDisabled(ctx, s.Annotations(), containerName) {
			if err := h.setIRQLoadBalancing(ctx, c, cpuset.CPUSet{}, true); err != nil {
				return fmt.Errorf("set IRQ load balancing: %w", err)
			}
		}
		// Re-enable CPU load balancing. It is done here because gracefully exiting containers won't have
		// prestop hooks run, which causes issues with reserved CPUs taken by init containers for regular containers
		// in the same pod.
		if shouldCPULoadBalancingBeDisabled(ctx, s.Annotations(), containerName) {
			podManager, containerManagers, err := h.PodAndContainerCgroupManagers(
				s.CgroupParent(),
				c.ID(),
			)
			if err != nil {
				return err
			}

			sharedCPUsRequested := requestedSharedCPUs(s.Annotations(), containerName)
			if sharedCPUsRequested && node.CgroupIsV2() {
				// Add the cgroup-child so that we can safely remove the isolated cpuset cgroup
				// Otherwise cpuset may be kept isolated even after the cgroup is deleted.
				actualContainerManager, err := getManagerByIndex(
					len(containerManagers)-1,
					containerManagers,
				)
				if err != nil {
					return err
				}

				childCgroup, err := createChildCgroupManager(actualContainerManager.Path(""))
				if err != nil {
					return err
				}

				containerManagers = append(containerManagers, childCgroup)
			}

			if err := h.setCPULoadBalancing(
				ctx,
				c,
				podManager,
				containerManagers,
				true,
				sharedCPUsRequested,
			); err != nil {
				return fmt.Errorf("set CPU load balancing: %w", err)
			}
		}
	}
	// We could check if `!cpuLoadBalancingAllowed()` here, but it requires access to the config, which would be
	// odd to plumb. Instead, always assume if they're using a HighPerformanceHook, they have CPULoadBalanceDisabled
	// annotation allowed.
	dh := &DefaultCPULoadBalanceHooks{
		h.CgroupManager,
	}

	return dh.PostStop(ctx, c, s)
}

func shouldCPULoadBalancingBeDisabled(
	ctx context.Context,
	annotations fields.Set,
	containerName string,
) bool {
	value, _ := getAnnotationValueForContainer(
		annotations,
		crioannotations.CPULoadBalancing,
		containerName,
	)
	if value == annotationTrue {
		log.Warnf(ctx, "%s", annotationValueDeprecationWarning(crioannotations.CPULoadBalancing))
	}

	return value == annotationTrue || value == annotationDisable
}

func shouldCPUQuotaBeDisabled(
	ctx context.Context,
	annotations fields.Set,
	containerName string,
) bool {
	value, _ := getAnnotationValueForContainer(annotations, crioannotations.CPUQuota, containerName)
	if value == annotationTrue {
		log.Warnf(ctx, "%s", annotationValueDeprecationWarning(crioannotations.CPUQuota))
	}

	return value == annotationTrue || value == annotationDisable
}

func shouldIRQLoadBalancingBeDisabled(
	ctx context.Context,
	annotations fields.Set,
	containerName string,
) bool {
	value, _ := getAnnotationValueForContainer(
		annotations,
		crioannotations.IRQLoadBalancing,
		containerName,
	)
	if value == annotationTrue {
		log.Warnf(ctx, "%s", annotationValueDeprecationWarning(crioannotations.IRQLoadBalancing))
	}

	return value == annotationTrue || value == annotationDisable || value == annotationHousekeeping
}

func shouldCStatesBeConfigured(annotations fields.Set) (present bool, value string) {
	value, present = annotations[crioannotations.CPUCStates]

	return present, value
}

func shouldFreqGovernorBeConfigured(annotations fields.Set) (present bool, value string) {
	value, present = annotations[crioannotations.CPUFreqGovernor]

	return present, value
}

func annotationValueDeprecationWarning(annotation string) string {
	return fmt.Sprintf(
		"The usage of the annotation %q with value %q will be deprecated under 1.21",
		annotation,
		"true",
	)
}

func getAnnotationValueForContainer(
	annotations fields.Set,
	baseKey, containerName string,
) (string, bool) {
	if containerName != "" {
		containerKey := baseKey + "/" + containerName
		if value, ok := annotations[containerKey]; ok {
			return value, true
		}
	}

	value, ok := annotations[baseKey]

	return value, ok
}

func requestedSharedCPUs(annotations fields.Set, cName string) bool {
	key := crioannotations.CPUShared + "/" + cName
	v, ok := annotations[key]

	return ok && v == annotationEnable
}

// setCPULoadBalancing relies on the cpuset cgroup to disable load balancing for containers.
func (h *HighPerformanceHooks) setCPULoadBalancing(
	ctx context.Context,
	c *oci.Container,
	podManager cgroups.Manager,
	containerManagers []cgroups.Manager,
	enable, sharedCPUsRequested bool,
) error {
	if node.CgroupIsV2() {
		return h.setCPULoadBalancingV2(
			ctx,
			c,
			podManager,
			containerManagers,
			enable,
			sharedCPUsRequested,
		)
	}

	if !enable {
		if err := disableCPULoadBalancingV1(containerManagers); err != nil {
			return err
		}
	}
	// There is nothing to do in cgroupv1 to re-enable load balancing
	return nil
}

// desiredManagerCPUSetState is a wrapper struct for a libcontainer cgroup manager
// Inside, it tracks the desired state of the cgroup. `exclusiveCPUs` signifies which
// CPUs are being set/unset as load balanced for this cgroup.
// `shared` is for cgroups that have multiple children--some of which will have load balancing
// disabled, some that won't.
type desiredManagerCPUSetState struct {
	manager       cgroups.Manager
	exclusiveCPUs cpuset.CPUSet
	cpus          cpuset.CPUSet
}

// On cgroupv2 systems, a new kernel API has been added to support load balancing
// in a "remote" partition, layers away from the root cgroup.
// This is done with a special file `cpuset.cpus.exclusive` which can be written to
// request that cpuset be on standby for use by a cgroup that desires to be a partition.
// To do this, each parent of the final cgroup must also have this value in the cpuset.cpus.exclusive,
// and the final cgroup must have cpuset.cpus.partition = isolated.
// This will cause the kernel to put that cpuset in a separate scheduling domain.
// While this requires CRI-O to write to cgroups it does not own, it would be cumbersome to teach
// other components in the system (kubelet/cpumanager) which cpu is newly set to exclusive each time a pod request load balancing disabled.
// Thus, this implementation assumes a certain amount of ownership CRI-O takes over this field. This ownership may not apply in the future.
// Another note on cgroup ownership: currently, CRI-O overwrites cpuset.cpus, which is a field managed by systemd.
// To avoid systemd clobbering this value, a libcontainer cgroup manager object is created, and through it CRI-O will use dbus to make changes to the cgroup.
func (h *HighPerformanceHooks) setCPULoadBalancingV2(
	ctx context.Context,
	c *oci.Container,
	podManager cgroups.Manager,
	containerManagers []cgroups.Manager,
	enable, sharedCPUsRequested bool,
) (retErr error) {
	cpusString := c.Spec().Linux.Resources.CPU.Cpus

	specCPUSet, err := cpuset.Parse(cpusString)
	if err != nil {
		return err
	}

	var exclusiveCPUs cpuset.CPUSet

	// If sharedCPUs is requested, then the exclusive set is the difference between the spec and the shared set.
	if sharedCPUsRequested {
		sharedCPUSet, err := cpuset.Parse(h.sharedCPUs)
		if err != nil {
			return fmt.Errorf("failed to parse shared cpus: %w", err)
		}

		exclusiveCPUs = specCPUSet.Difference(sharedCPUSet)
	} else {
		exclusiveCPUs = specCPUSet
	}

	// We need to construct a slice of managers from top to bottom. We already have the container's manager,
	// potentially the parent manager, and pod manager.
	// So we can begin by constructing all the parents of the pod manager
	podManagerPath := podManager.Path("")
	systemd := strings.HasSuffix(podManagerPath, ".slice")

	// The desired structure here, assuming systemd cgroup manager, is something like the following:
	// /sys/fs/cgroup/kubepods.slice/kubepods-podID.slice/crio-ID.scope
	// where everything above crio-ID.scope is "shared" and crio-ID.scope will be private.
	// "shared" in this context means there will be other active cgroups as children, so we can't have cpuset.cpus
	// only have the exclusive set. Instead, those shared cgroups must have the full set, and cpuset.cpus.exclusive
	// should still have the exclusive set.
	directories := strings.Split(strings.TrimPrefix(podManagerPath, cgroupMountPoint), "/")
	managers := make([]*desiredManagerCPUSetState, 0)
	parent := ""

	allCPUs, err := fullCPUSet()
	if err != nil {
		return err
	}

	for _, dir := range directories {
		if dir == "" {
			continue
		}

		mgr, err := cgmgr.LibctrManager(dir, parent, systemd)
		if err != nil {
			return err
		}

		managers = append(managers, &desiredManagerCPUSetState{
			manager:       mgr,
			exclusiveCPUs: exclusiveCPUs,
			cpus:          allCPUs,
		})
		parent = filepath.Join(parent, dir)
	}

	var childState *desiredManagerCPUSetState

	ctrCgroupCPUs := exclusiveCPUs

	if sharedCPUsRequested {
		// the child cgroup already created earlier by setSharedCPUs()
		childCgroup, err := getManagerByIndex(len(containerManagers)-1, containerManagers)
		if err != nil {
			return err
		}

		sharedCPUSet, err := cpuset.Parse(h.sharedCPUs)
		if err != nil {
			return fmt.Errorf("failed to parse shared cpus: %w", err)
		}

		childState = &desiredManagerCPUSetState{
			manager:       childCgroup,
			exclusiveCPUs: exclusiveCPUs,
			cpus:          exclusiveCPUs,
		}
		// The container cgroup's cpuset.cpu should be the exclusive and the shared
		// A manager process will move the exclusive process into the sub cgroup, which will
		// only have the exclusiveCPUs, and be isolated
		ctrCgroupCPUs = exclusiveCPUs.Union(sharedCPUSet)
	}

	for _, mgr := range containerManagers {
		managers = append(managers, &desiredManagerCPUSetState{
			manager:       mgr,
			exclusiveCPUs: exclusiveCPUs,
			cpus:          ctrCgroupCPUs,
		})
	}

	if childState != nil {
		managers[len(managers)-1] = childState
	}

	if len(managers) == 0 {
		return errors.New("cgroup hierarchy setup unexpectedly, no cgroups of container found")
	}

	// Revert changes made to avoid weird error states.
	// Changes are applied in reverse, so hopefully all the changes are reverted correctly.
	defer func() {
		if retErr != nil {
			if err = h.addOrRemoveCpusetFromManagers(managers, enable); err != nil {
				log.Errorf(ctx, "Failed to revert cpuset values: %v", err)
			}
		}
	}()

	if err := h.addOrRemoveCpusetFromManagers(managers, !enable); err != nil {
		return err
	}

	// If re-enabling load balancing, then no need to write "isolated" to the cgroup.
	// It should be cleaned up soon anyway.
	if enable {
		return nil
	}
	// The last entry is the actual container cgroup, so write to it directly to finish the work.
	return cgroups.WriteFile(
		managers[len(managers)-1].manager.Path(""),
		"cpuset.cpus.partition",
		"isolated",
	)
}

func (h *HighPerformanceHooks) addOrRemoveCpusetFromManagers(
	states []*desiredManagerCPUSetState,
	add bool,
) error {
	// Adding, we go top to bottom, when removing, bottom to top. Reverse a copy,
	// since the caller reverts the changes with the same states on failure.
	if !add {
		states = slices.Clone(states)
		slices.Reverse(states)
	}

	for _, state := range states {
		// If we're updating a cpuset to be exclusive, we need to set cpuset.cpus first
		if add {
			// If the cgroup is shared among exclusive and not exclusive cgroups, then
			// we should write the full cpuset. This allows the kernel to toggle the cpuset
			// based on whether the cgroup uses partition mode "isolated", and ensures children
			// cgroups that don't have load balance disabled can use the remaining cpus.
			if err := h.addOrRemoveCpusetFromManager(
				state.manager,
				state.cpus,
				add,
				cpusetCpus,
			); err != nil {
				return err
			}
		}

		// Unconditionally update cpuset.cpus.exclusive, as this file must contain any cpus that we intend to isolate.
		if err := h.addOrRemoveCpusetFromManager(
			state.manager,
			state.exclusiveCPUs,
			add,
			cpusetCpusExclusive,
		); err != nil {
			return err
		}

		// If we're removing, we need to remove from cpuset.cpus after it's been removed from cpuset.cpus.exclusive
		// Don't modify cpuset.cpus if it contains non-exclusive cpus.
		// Not only is there no need, it doesn't even work because that cpuset has been written to the other children by the kernel.
		if !add && state.exclusiveCPUs.Equals(state.cpus) {
			if err := h.addOrRemoveCpusetFromManager(
				state.manager,
				state.cpus,
				add,
				cpusetCpus,
			); err != nil {
				return err
			}
		}
	}

	return nil
}

func (h *HighPerformanceHooks) addOrRemoveCpusetFromManager(
	mgr cgroups.Manager,
	cpus cpuset.CPUSet,
	add bool,
	file string,
) error {
	h.cpusetLock.Lock()
	defer h.cpusetLock.Unlock()

	currentCpusStr, err := cgroups.ReadFile(mgr.Path(""), file)
	if err != nil {
		// If we're removing, we are racing against systemd cleaning up the cgroup.
		// Ignore it so we can free the cpus for sibling cgroups
		if !add && isCgroupRemoved(err) {
			return nil
		}

		return err
	}

	currentCpus, err := cpuset.Parse(strings.TrimSpace(currentCpusStr))
	if err != nil {
		return err
	}

	var targetCpus cpuset.CPUSet
	if add {
		targetCpus = currentCpus.Union(cpus)
	} else {
		targetCpus = currentCpus.Difference(cpus)
	}

	if targetCpus.Equals(currentCpus) {
		return nil
	}

	// if we're writing to cpuset.cpus.exclusive, libcontainer manager doesn't have a field to manage it,
	// so write to a file instead.
	if file == cpusetCpusExclusive {
		// For some reason, just writing the empty string doesn't work
		toWrite := targetCpus.String()
		if toWrite == "" {
			toWrite = "\n"
		}

		err = cgroups.WriteFile(mgr.Path(""), file, toWrite)
	} else {
		// otherwise, we should use the mgr directly, as it will go through systemd if necessary
		err = mgr.Set(&cgroups.Resources{
			SkipDevices: true,
			CpusetCpus:  targetCpus.String(),
		})
	}

	// The cgroup can also be removed after reading it.
	if !add && isCgroupRemoved(err) {
		return nil
	}

	return err
}

// isCgroupRemoved returns true if err indicates that the cgroup got removed.
// Writing to a cgroup which is in removal results in ENODEV, and systemd does
// not know the unit of a removed scope anymore.
func isCgroupRemoved(err error) bool {
	var dbusErr dbus.Error

	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, unix.ENODEV) ||
		(errors.As(err, &dbusErr) && dbusErr.Name == "org.freedesktop.systemd1.NoSuchUnit")
}

var (
	fullCPUSetOnce sync.Once
	fullCPUSetErr  error
	fullCPUSetVar  cpuset.CPUSet
)

// fullCPUSet returns the node's full CPUSet, which is used to populate the shared cgroups.
// Do this just once. It's not particularly inefficient, but there's no need to recalculate.
func fullCPUSet() (cpuset.CPUSet, error) {
	fullCPUSetOnce.Do(func() {
		content, err := os.ReadFile(filepath.Join(sysCPUDir, "online"))
		if err != nil {
			fullCPUSetErr = err

			return
		}

		fullCPUSetVar, fullCPUSetErr = cpuset.Parse(strings.TrimSpace(string(content)))
	})

	return fullCPUSetVar, fullCPUSetErr
}

// The requisite condition to allow this is `cpuset.sched_load_balance` field must be set to 0 for all cgroups
// that intersect with `cpuset.cpus` of the container that desires load balancing.
// Since CRI-O is the owner of the container cgroup, it must set this value for
// the container. Some other entity (kubelet, external service) must ensure this is the case for all
// other cgroups that intersect (at minimum: all parent cgroups of this cgroup).
func disableCPULoadBalancingV1(containerManagers []cgroups.Manager) error {
	for _, containerManager := range slices.Backward(containerManagers) {
		cpusetPath := containerManager.Path("cpuset")
		if err := cgroups.WriteFile(cpusetPath, "cpuset.sched_load_balance", "0"); err != nil {
			return err
		}
	}

	return nil
}

// setIRQLoadBalancing configures interrupt load balancing for container CPUs by updating
// the IRQ SMP affinity mask and IRQ balance service configuration. It then handles IRQ balance restart.
// When enable is false (= container added), removes container CPUs from interrupt handling to reduce latency;
// when true (= container removed), restores them. If cpuset housekeepingSiblings is not empty then it will be excluded
// from the list of container CPUs before taking any action.
// The entire function after reading IRQ SMP affinity must be wrapped inside a single lock to avoid race conditions.
// The reason for this is that once we read from the SMP IRQ affinity file, we have to calculate new masks and
// write those masks to /proc/irq/default_smp_affinity and /etc/sysconfig/irqbalance.
// We also must restart irqbalance or run irqbalance --oneshot within the same lock.
// Without this lock, 2 threads could read from the file and calculate the new mask but overwrite the
// results of each other, or start irbalance --oneshot with different values.
func (h *HighPerformanceHooks) setIRQLoadBalancing(ctx context.Context, c *oci.Container,
	housekeepingSiblings cpuset.CPUSet, enable bool,
) error {
	lspec := c.Spec().Linux
	if lspec == nil ||
		lspec.Resources == nil ||
		lspec.Resources.CPU == nil ||
		lspec.Resources.CPU.Cpus == "" {
		return fmt.Errorf("find container %s CPUs", c.ID())
	}

	cpuSet, err := excludeHousekeepingCPUs(lspec.Resources.CPU.Cpus, housekeepingSiblings)
	if err != nil {
		return err
	}

	h.updateIRQSMPAffinityLock.Lock()
	defer h.updateIRQSMPAffinityLock.Unlock()

	if !enable {
		// If we're disabling IRQ SMP Affinity, save the container ID
		h.irqSMPAffinityDisabledSet[c.ID()] = struct{}{}
	} else if _, ok := h.irqSMPAffinityDisabledSet[c.ID()]; ok {
		// If we're reenabling, and we haven't already reenabled, delete from the set
		delete(h.irqSMPAffinityDisabledSet, c.ID())
	} else {
		// Otherwise, skip the operation to not redo the cleanup
		return nil
	}

	newIRQBalanceSetting, err := h.updateNewIRQSMPAffinityMask(
		ctx,
		c.ID(),
		c.Name(),
		cpuSet,
		enable,
	)
	if err != nil {
		return err
	}
	// Now, restart the irqbalance service or run irqbalance --oneshot command.
	// On failure, this will log errors but will not return them, as it is not critical for the pod to start.
	if !h.handleIRQBalanceRestart(ctx, c.Name()) {
		h.handleIRQBalanceOneShot(ctx, c.Name(), newIRQBalanceSetting)
	}

	return nil
}

// handleIRQBalanceRestart handles the restart of the irqbalance service.
func (h *HighPerformanceHooks) handleIRQBalanceRestart(ctx context.Context, cName string) bool {
	// If the irqbalance service is enabled, restart it and return.
	// systemd's StartLimitBurst might cause issues here when container restarts occur in very
	// quick succession and the parameter must be reconfigured for this to work correctly.
	// See:
	// https://github.com/cri-o/cri-o/pull/8834/commits/b96928dcbb7956e0ebde42238e88955831411216
	//
	// Note on restart coalescing: systemd coalesces restart requests that arrive close together
	// in time — for example, deploying 10 pods simultaneously typically results in only 4-5
	// counted restarts rather than 10. Coalescing also occurs on pod deletion, often at an even
	// higher rate since pods are removed faster than they are created. As a result, starting or
	// deleting N > StartLimitBurst pods within StartLimitIntervalUSec does not necessarily
	// trigger start-limit-hit.
	if !serviceManager.IsServiceEnabled(irqBalancedName) || !fileExists(h.irqBalanceConfigFile) {
		return false
	}

	log.Debugf(ctx, "Container %q restarting irqbalance service", cName)

	if err := serviceManager.RestartService(irqBalancedName); err != nil {
		log.Warnf(ctx, "Irqbalance service restart failed: %v", err)

		return false
	}

	return true
}

// handleIRQBalanceOneShot runs irqbalance --oneshot command.
func (h *HighPerformanceHooks) handleIRQBalanceOneShot(
	ctx context.Context,
	cName, newIRQBalanceSetting string,
) {
	irqBalanceFullPath, err := commandRunner.LookPath(irqBalancedName)
	if err != nil {
		// irqbalance is not installed, skip the rest; pod should still start, so return nil instead.
		log.Warnf(ctx, "Irqbalance binary not found: %v", err)

		return
	}

	env := fmt.Sprintf("%s=%s", irqBalanceBannedCpus, newIRQBalanceSetting)
	log.Debugf(ctx, "Container %q running '%s %s %s'", cName, env, irqBalanceFullPath, "--oneshot")

	if err := commandRunner.RunCommand(
		irqBalanceFullPath,
		[]string{env},
		"--oneshot",
	); err != nil {
		log.Warnf(ctx, "Container %q failed to run '%s %s %s', err: %q",
			cName, env, irqBalanceFullPath, "--oneshot", err)
	}
}

// updateNewIRQSMPAffinityMask updates SMP IRQ affinity and IRQ balance configuration files.
func (h *HighPerformanceHooks) updateNewIRQSMPAffinityMask(ctx context.Context, cID, cName string,
	cpus cpuset.CPUSet, enable bool,
) (newIRQBalanceSetting string, err error) {
	content, err := os.ReadFile(h.irqSMPAffinityFile)
	if err != nil {
		return "", err
	}

	originalIRQSMPSetting := strings.TrimSpace(string(content))

	newIRQSMPSetting, newIRQBalanceSetting, err := calcIRQSMPAffinityMask(
		cpus,
		originalIRQSMPSetting,
		enable,
	)
	if err != nil {
		return "", err
	}

	log.Debugf(ctx, "Container %q (%q) enable %t cpus %q set %q: %q -> %q; %q: %q",
		cID, cName, enable, cpus,
		h.irqSMPAffinityFile, originalIRQSMPSetting, newIRQSMPSetting,
		h.irqBalanceConfigFile, newIRQBalanceSetting,
	)

	if err := os.WriteFile(h.irqSMPAffinityFile, []byte(newIRQSMPSetting), 0o644); err != nil {
		return "", err
	}

	// Rollback IRQ SMP affinity file to maintain consistency if something goes wrong.
	defer func() {
		if err != nil {
			if rollbackErr := os.WriteFile(
				h.irqSMPAffinityFile,
				[]byte(originalIRQSMPSetting),
				0o644,
			); rollbackErr != nil {
				log.Errorf(
					ctx,
					"Failed to rollback IRQ SMP affinity file after config update failure: err: %q, rollback err: %q",
					err,
					rollbackErr,
				)
			}
		}
	}()

	// Nothing else to do if irq balance config file does not exist.
	if !fileExists(h.irqBalanceConfigFile) {
		return newIRQBalanceSetting, nil
	}

	if err := updateIrqBalanceConfigFile(h.irqBalanceConfigFile, newIRQBalanceSetting); err != nil {
		return "", err
	}

	return newIRQBalanceSetting, nil
}

func setCPUQuota(podManager cgroups.Manager, containerManagers []cgroups.Manager) error {
	if err := disableCPUQuotaForCgroup(podManager); err != nil {
		return err
	}

	for _, containerManager := range containerManagers {
		if err := disableCPUQuotaForCgroup(containerManager); err != nil {
			return err
		}
	}

	return nil
}

func disableCPUQuotaForCgroup(mgr cgroups.Manager) error {
	return mgr.Set(&cgroups.Resources{
		SkipDevices: true,
		CpuQuota:    -1,
	})
}

// safe fetch of cgroup manager from managers slice.
func getManagerByIndex(idx int, containerManagers []cgroups.Manager) (cgroups.Manager, error) {
	length := len(containerManagers)
	if length == 0 {
		return nil, errors.New("getManagerByIndex: no cgroup manager were found")
	}

	if length-1 < idx || idx < 0 {
		return nil, errors.New("getManagerByIndex: invalid index")
	}

	return containerManagers[idx], nil
}

// containerCPUsExcludingShared returns the container CPUs without the given shared CPUs.
// The shared CPUs are used by other containers as well, so per-CPU tuning that is saved
// and restored on container start and stop must not be applied to them.
func containerCPUsExcludingShared(c *oci.Container, sharedCPUs string) (cpuset.CPUSet, error) {
	lspec := c.Spec().Linux
	if lspec == nil ||
		lspec.Resources == nil ||
		lspec.Resources.CPU == nil ||
		lspec.Resources.CPU.Cpus == "" {
		return cpuset.CPUSet{}, fmt.Errorf("find container %s CPUs", c.ID())
	}

	cpus, err := cpuset.Parse(lspec.Resources.CPU.Cpus)
	if err != nil {
		return cpuset.CPUSet{}, err
	}

	if sharedCPUs == "" {
		return cpus, nil
	}

	sharedCPUSet, err := cpuset.Parse(sharedCPUs)
	if err != nil {
		return cpuset.CPUSet{}, fmt.Errorf("failed to parse shared cpus: %w", err)
	}

	return cpus.Difference(sharedCPUSet), nil
}

// setCPUPMQOSResumeLatency sets the pm_qos_resume_latency_us for a cpu and stores the original
// value so it can be restored later. If the latency is an empty string, the original latency
// value is restored.
func setCPUPMQOSResumeLatency(c *oci.Container, latency, sharedCPUs string) error {
	return doSetCPUPMQOSResumeLatency(c, latency, sharedCPUs, sysCPUDir, sysCPUSaveDir)
}

// doSetCPUPMQOSResumeLatency facilitates unit testing by allowing the directories to be specified as parameters.
func doSetCPUPMQOSResumeLatency(
	c *oci.Container,
	latency, sharedCPUs, cpuDir, cpuSaveDir string,
) error {
	cpus, err := containerCPUsExcludingShared(c, sharedCPUs)
	if err != nil {
		return err
	}

	for _, cpu := range cpus.List() {
		latencyFile := fmt.Sprintf("%s/cpu%d/power/pm_qos_resume_latency_us", cpuDir, cpu)
		cpuPowerSaveDir := fmt.Sprintf("%s/cpu%d/power", cpuSaveDir, cpu)
		latencyFileOrig := path.Join(cpuPowerSaveDir, "pm_qos_resume_latency_us")

		if latency != "" {
			// Don't overwrite the original latency if it has already been saved. This can happen if
			// a container is restarted, as this will cause the PreStart hooks to be called again.
			if !fileExists(latencyFileOrig) {
				// Retrieve the current latency.
				latencyOrig, err := os.ReadFile(latencyFile)
				if err != nil {
					return err
				}

				// Save the current latency so we can restore it later.
				err = os.MkdirAll(cpuPowerSaveDir, 0o750)
				if err != nil {
					return err
				}

				err = os.WriteFile(latencyFileOrig, latencyOrig, 0o644)
				if err != nil {
					return err
				}
			}

			// Update the pm_qos_resume_latency_us.
			err = os.WriteFile(latencyFile, []byte(latency), 0o644)
			if err != nil {
				return err
			}

			continue
		}

		// Retrieve the original latency.
		latencyOrig, err := os.ReadFile(latencyFileOrig)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// The latency may have already been restored by a previous invocation of the hook.
				return nil
			}

			return err
		}

		// Restore the original latency.
		err = os.WriteFile(latencyFile, latencyOrig, 0o644)
		if err != nil {
			return err
		}

		// Remove the saved latency.
		err = os.Remove(latencyFileOrig)
		if err != nil {
			return err
		}
	}

	return nil
}

// isCPUGovernorSupported checks whether the cpu governor is supported for the specified cpu.
func isCPUGovernorSupported(governor, cpuDir string, cpu int) error {
	// Get available cpu scaling governors.
	availGovernorFile := fmt.Sprintf("%s/cpu%d/cpufreq/scaling_available_governors", cpuDir, cpu)

	availGovernors, err := os.ReadFile(availGovernorFile)
	if err != nil {
		return err
	}

	// Is the scaling governor supported?
	if slices.Contains(strings.Fields(string(availGovernors)), governor) {
		return nil
	}

	return fmt.Errorf("governor %s not available for cpu %d", governor, cpu)
}

// setCPUFreqGovernor sets the scaling_governor for a cpu and stores the original
// value so it can be restored later. If the governor is an empty string, the original
// scaling_governor value is restored.
func setCPUFreqGovernor(c *oci.Container, governor, sharedCPUs string) error {
	return doSetCPUFreqGovernor(c, governor, sharedCPUs, sysCPUDir, sysCPUSaveDir)
}

// doSetCPUFreqGovernor facilitates unit testing by allowing the directories to be specified as parameters.
func doSetCPUFreqGovernor(c *oci.Container, governor, sharedCPUs, cpuDir, cpuSaveDir string) error {
	cpus, err := containerCPUsExcludingShared(c, sharedCPUs)
	if err != nil {
		return err
	}

	for _, cpu := range cpus.List() {
		governorFile := fmt.Sprintf("%s/cpu%d/cpufreq/scaling_governor", cpuDir, cpu)
		cpuFreqSaveDir := fmt.Sprintf("%s/cpu%d/cpufreq", cpuSaveDir, cpu)
		governorFileOrig := path.Join(cpuFreqSaveDir, "scaling_governor")

		if governor != "" {
			// Is the new scaling governor supported?
			if err := isCPUGovernorSupported(governor, cpuDir, cpu); err != nil {
				return err
			}

			// Don't overwrite the original governor if it has already been saved. This can happen if
			// a container is restarted, as this will cause the PreStart hooks to be called again.
			if !fileExists(governorFileOrig) {
				// Retrieve the current scaling governor.
				governorOrig, err := os.ReadFile(governorFile)
				if err != nil {
					return err
				}

				// Save the current governor so we can restore it later.
				err = os.MkdirAll(cpuFreqSaveDir, 0o750)
				if err != nil {
					return err
				}

				err = os.WriteFile(governorFileOrig, governorOrig, 0o644)
				if err != nil {
					return err
				}
			}

			// Update the governor.
			err = os.WriteFile(governorFile, []byte(governor), 0o644)
			if err != nil {
				return err
			}

			continue
		}

		// Retrieve the original scaling governor.
		governorOrig, err := os.ReadFile(governorFileOrig)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// The governor may have already been restored by a previous invocation of the hook.
				return nil
			}

			return err
		}

		// Restore the original governor.
		err = os.WriteFile(governorFile, governorOrig, 0o644)
		if err != nil {
			return err
		}

		// Remove the saved governor.
		err = os.Remove(governorFileOrig)
		if err != nil {
			return err
		}
	}

	return nil
}

// RestoreIrqBalanceConfig restores irqbalance service with original banned cpu mask settings.
func RestoreIrqBalanceConfig(
	ctx context.Context,
	irqBalanceConfigFile, irqBannedCPUConfigFile, irqSmpAffinityProcFile string,
) error {
	content, err := os.ReadFile(irqSmpAffinityProcFile)
	if err != nil {
		return err
	}

	current := strings.TrimSpace(string(content))
	// remove ","; now each element is "0-9,a-f"
	s := strings.ReplaceAll(current, ",", "")

	currentMaskArray, err := mapHexCharToByte(s)
	if err != nil {
		return err
	}

	if !isAllBitSet(currentMaskArray) {
		// not system reboot scenario, just return it.
		log.Infof(ctx, "Restore irqbalance config: not system reboot, ignoring")

		return nil
	}

	bannedCPUMasks, err := retrieveIrqBannedCPUMasks(irqBalanceConfigFile)
	if err != nil {
		// Ignore returning err as given irqBalanceConfigFile may not exist.
		log.Infof(ctx, "Restore irqbalance config: failed to get current CPU ban list, ignoring")

		return nil
	}

	if !fileExists(irqBannedCPUConfigFile) {
		log.Infof(ctx, "Creating banned CPU list file %q", irqBannedCPUConfigFile)

		irqBannedCPUsConfig, err := os.Create(irqBannedCPUConfigFile)
		if err != nil {
			return err
		}

		defer irqBannedCPUsConfig.Close()

		_, err = irqBannedCPUsConfig.WriteString(bannedCPUMasks)
		if err != nil {
			return err
		}

		log.Infof(ctx, "Restore irqbalance config: created backup file")

		return nil
	}

	content, err = os.ReadFile(irqBannedCPUConfigFile)
	if err != nil {
		return err
	}

	origBannedCPUMasks := strings.TrimSpace(string(content))

	if bannedCPUMasks == origBannedCPUMasks {
		log.Infof(ctx, "Restore irqbalance config: nothing to do")

		return nil
	}

	log.Infof(
		ctx,
		"Restore irqbalance banned CPU list in %q to %q",
		irqBalanceConfigFile,
		origBannedCPUMasks,
	)

	if err := updateIrqBalanceConfigFile(irqBalanceConfigFile, origBannedCPUMasks); err != nil {
		return err
	}

	if serviceManager.IsServiceEnabled(irqBalancedName) {
		if err := serviceManager.RestartService(irqBalancedName); err != nil {
			log.Warnf(ctx, "Irqbalance service restart failed: %v", err)
		}
	}

	return nil
}

func shouldRunHooks(ctx context.Context, id string, cSpec *specs.Spec, s *sandbox.Sandbox) bool {
	if isCgroupParentBurstable(s) {
		log.Infof(ctx, "Container %q is a burstable pod. Skip PreStart.", id)

		return false
	}

	if isCgroupParentBestEffort(s) {
		log.Infof(ctx, "Container %q is a besteffort pod. Skip PreStart.", id)

		return false
	}

	if !isContainerRequestWholeCPU(cSpec) {
		log.Infof(ctx, "Container %q requests partial cpu(s). Skip PreStart", id)

		return false
	}

	return true
}

func isCgroupParentBurstable(s *sandbox.Sandbox) bool {
	return strings.Contains(s.CgroupParent(), "burstable")
}

func isCgroupParentBestEffort(s *sandbox.Sandbox) bool {
	return strings.Contains(s.CgroupParent(), "besteffort")
}

func isContainerRequestWholeCPU(cSpec *specs.Spec) bool {
	if isContainerCPUEmpty(cSpec) || cSpec.Linux.Resources.CPU.Shares == nil {
		return false
	}

	return *cSpec.Linux.Resources.CPU.Shares%1024 == 0
}

// convertAnnotationToLatency converts the cpu-c-states.crio.io annotation to a maximum
// latency value in microseconds.
//
// The cpu-c-states.crio.io annotation can be used to control c-states in several ways:
//
//	enable: enable all c-states (cpu-c-states.crio.io: "enable")
//	disable: disable all c-states (cpu-c-states.crio.io: "disable")
//	max_latency: enable c-states with a maximum latency in microseconds
//	             (for example,  cpu-c-states.crio.io: "max_latency:10")
//
// Examples:
//
// cpu-c-states.crio.io: "disable" (disable all c-states)
// cpu-c-states.crio.io: "enable" (enable all c-states)
// cpu-c-states.crio.io: "max_latency:10" (use a max latency of 10us).
func convertAnnotationToLatency(annotation string) (maxLatency string, err error) {
	if annotation == annotationEnable {
		// Enable all c-states.
		return "0", nil
	} else if annotation == annotationDisable {
		// Disable all c-states.
		return "n/a", nil
	} else if after, ok := strings.CutPrefix(annotation, "max_latency:"); ok {
		// Use the latency provided
		latency, err := strconv.Atoi(after)
		if err != nil {
			return "", err
		}

		// Latency must be greater than 0
		if latency > 0 {
			return strconv.Itoa(latency), nil
		}
	}

	return "", fmt.Errorf("invalid annotation value %s", annotation)
}

func setSharedCPUs(
	c *oci.Container,
	containerManagers []cgroups.Manager,
	sharedCPUs string,
) ([]cgroups.Manager, error) {
	cSpec := c.Spec()

	cpusString := getContainerCPUsFromSpec(&cSpec)
	if cpusString == "" {
		return nil, fmt.Errorf("no cpus found for container %q", c.Name())
	}

	allCPUs, err := cpuset.Parse(cpusString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse container %q cpus: %w", c.Name(), err)
	}

	if sharedCPUs == "" {
		return nil, fmt.Errorf(
			"shared CPUs were requested for container %q but none are defined",
			c.Name(),
		)
	}

	sharedCPUSet, err := cpuset.Parse(sharedCPUs)
	if err != nil {
		return nil, fmt.Errorf("failed to parse shared cpus: %w", err)
	}

	ctrManager, err := getManagerByIndex(len(containerManagers)-1, containerManagers)
	if err != nil {
		return nil, err
	}

	exclusiveCPUs := allCPUs.Difference(sharedCPUSet)
	if exclusiveCPUs.IsEmpty() {
		// This shouldn't happen because the cpuSpec should have been correctly configured
		// in PreCreate hook.
		return nil, fmt.Errorf(
			"no exclusive CPUs found, all CPUs: %q, shared CPUs: %q",
			cpusString,
			sharedCPUs,
		)
	}

	if node.CgroupIsV2() {
		// we need to move the isolated cpus into a separate child cgroup
		// on V2 all controllers are under the same path
		ctrCgroup := ctrManager.Path("")
		if err := cgroups.WriteFile(ctrCgroup, cgroupSubTreeControl, "+cpu +cpuset"); err != nil {
			return nil, err
		}
		// create a new cgroupfs manager
		childCgroup, err := createChildCgroupManager(ctrCgroup)
		if err != nil {
			return nil, err
		}

		if err := childCgroup.Apply(-1); err != nil {
			return nil, err
		}
		// add the exclusive cpus under the child cgroup in case
		// this makes the handling of load-balancing disablement simpler in case it required
		if err := childCgroup.Set(&cgroups.Resources{
			SkipDevices: true,
			CpusetCpus:  exclusiveCPUs.String(),
		}); err != nil {
			return nil, err
		}

		containerManagers = append(containerManagers, childCgroup)
	}
	// here we return the containerManagers with the child cgroup inside
	// this is required in case load-balancing disablement is requested for the pod
	return containerManagers, nil
}

// createChildCgroupManager creates a new manager for the exclusive CPUs when shared CPUs are set.
func createChildCgroupManager(cgroupPath string) (cgroups.Manager, error) {
	return cgmgr.LibctrManager(
		"cgroup-child",
		strings.TrimPrefix(cgroupPath, cgroupMountPoint),
		false,
	)
}

func isContainerCPUEmpty(spec *specs.Spec) bool {
	return spec == nil || spec.Linux == nil ||
		spec.Linux.Resources == nil ||
		spec.Linux.Resources.CPU == nil
}

func getContainerCPUsFromSpec(spec *specs.Spec) string {
	if isContainerCPUEmpty(spec) {
		return ""
	}

	return spec.Linux.Resources.CPU.Cpus
}

func injectQuotaGivenSharedCPUs(
	c *oci.Container,
	podManager cgroups.Manager,
	containerManagers []cgroups.Manager,
	sharedCPUs string,
) error {
	cpuSpec := c.Spec().Linux.Resources.CPU

	isolatedCPUSet, err := cpuset.Parse(cpuSpec.Cpus)
	if err != nil {
		return fmt.Errorf("failed to parse container %q cpus: %w", c.Name(), err)
	}

	sharedCPUSet, err := cpuset.Parse(sharedCPUs)
	if err != nil {
		return fmt.Errorf("failed to parse shared cpus: %w", err)
	}

	if sharedCPUSet.IsEmpty() {
		return errors.New("shared CPU set is empty")
	}

	// pod level operations
	newPodQuota, err := calculatePodQuota(&sharedCPUSet, podManager, *cpuSpec.Period)
	if err != nil {
		return fmt.Errorf("failed to calculate pod quota: %w", err)
	}
	// the Set function knows to handle -1 value for both v1 and v2
	err = podManager.Set(&cgroups.Resources{
		SkipDevices: true,
		CpuQuota:    newPodQuota,
	})
	if err != nil {
		return err
	}
	// container level operations
	ctrCPUSet := isolatedCPUSet.Union(sharedCPUSet)

	ctrQuota, err := calculateMaximalQuota(&ctrCPUSet, *cpuSpec.Period)
	if err != nil {
		return fmt.Errorf("failed to calculate container %s quota: %w", c.ID(), err)
	}

	mgr, err := getManagerByIndex(len(containerManagers)-1, containerManagers)
	if err != nil {
		return err
	}

	return mgr.Set(&cgroups.Resources{
		SkipDevices: true,
		CpuQuota:    ctrQuota,
	})
}

func calculateMaximalQuota(cpus *cpuset.CPUSet, period uint64) (quota int64, err error) {
	quan, err := resource.ParseQuantity(strconv.Itoa(cpus.Size()))
	if err != nil {
		return quota, err
	}
	// after we divide in milliCPUToCPU, it's safe to convert into int64
	quota = int64((uint64(quan.MilliValue()) * period) / milliCPUToCPU)

	return quota, err
}

func calculatePodQuota(
	sharedCpus *cpuset.CPUSet,
	podManager cgroups.Manager,
	period uint64,
) (int64, error) {
	var quotaGetFunc func(cgroups.Manager) (string, error)
	if node.CgroupIsV2() {
		quotaGetFunc = getPodQuotaV2
	} else {
		quotaGetFunc = getPodQuotaV1
	}

	existingQuota, err := quotaGetFunc(podManager)
	if err != nil {
		return 0, err
	}
	// the pod is already at its maximal quota
	// we return -1 for both cgroup v1 and v2
	if existingQuota == "-1" || existingQuota == "max" {
		return -1, nil
	}

	additionalQuota, err := calculateMaximalQuota(sharedCpus, period)
	if err != nil {
		return 0, err
	}

	q, err := strconv.ParseInt(existingQuota, 10, 0)
	if err != nil {
		return 0, err
	}

	return q + additionalQuota, err
}

func getPodQuotaV1(mng cgroups.Manager) (string, error) {
	controllerPath := mng.Path("cpu")

	q, err := cgroups.ReadFile(controllerPath, cgroupV1QuotaFile)
	if err != nil {
		return "", err
	}

	cpuQuota := strings.TrimSuffix(q, "\n")

	return cpuQuota, nil
}

func getPodQuotaV2(mng cgroups.Manager) (string, error) {
	controllerPath := mng.Path("")

	cpuQuotaAndPeriod, err := cgroups.ReadFile(controllerPath, cgroupV2QuotaFile)
	if err != nil {
		return "", err
	}
	// in v2, the quota file contains both quota and period
	// example: max 100000
	cpuQuota, _, _ := strings.Cut(strings.TrimSuffix(cpuQuotaAndPeriod, "\n"), " ")

	return cpuQuota, nil
}

func injectCpusetEnv(specgen *generate.Generator, isolated, shared *cpuset.CPUSet) {
	specgen.AddProcessEnv(IsolatedCPUsEnvVar, isolated.String())
	specgen.AddProcessEnv(SharedCPUsEnvVar, shared.String())
}

// isRequestedHousekeepingCPUs checks if sandbox annotation "irq-load-balancing.crio.io" equals "housekeeping".
func isRequestedHousekeepingCPUs(annotations fields.Set, containerName string) bool {
	value, _ := getAnnotationValueForContainer(
		annotations,
		crioannotations.IRQLoadBalancing,
		containerName,
	)

	return value == annotationHousekeeping
}

// getHousekeepingCPUs determines which CPUs should be preserved for housekeeping tasks.
// When housekeeping mode is enabled, it returns the thread siblings of the first container CPU.
// These CPUs will continue to handle interrupts while other container CPUs are isolated.
func (h *HighPerformanceHooks) getHousekeepingCPUs(
	containerSpec *specs.Spec,
	annotations map[string]string,
	containerName string,
) (cpuset.CPUSet, error) {
	if !isRequestedHousekeepingCPUs(annotations, containerName) {
		return cpuset.CPUSet{}, nil
	}

	cpus := getContainerCPUsFromSpec(containerSpec)

	set, err := cpuset.Parse(cpus)
	if err != nil {
		return cpuset.CPUSet{}, err
	}

	if set.IsEmpty() {
		return cpuset.CPUSet{}, nil
	}

	housekeepingSiblings, err := getThreadSiblings(set.List()[0], h.sysCPUDir)
	if err != nil {
		return cpuset.CPUSet{}, fmt.Errorf(
			"could not get thread siblings for first core, err: %w",
			err,
		)
	}

	// By using the intersection, we make sure that we only return thread siblings that actually live inside the
	// container.
	return set.Intersection(housekeepingSiblings), nil
}

// excludeHousekeepingCPUs parses a CPU string and removes housekeeping CPUs from the set.
// This returns the CPUs that should be isolated from interrupt handling.
func excludeHousekeepingCPUs(
	cpus string,
	housekeepingSiblings cpuset.CPUSet,
) (cpuset.CPUSet, error) {
	set, err := cpuset.Parse(cpus)
	if err != nil {
		return cpuset.CPUSet{}, err
	}

	return set.Difference(housekeepingSiblings), nil
}

// injectHousekeepingEnv adds the OPENSHIFT_HOUSEKEEPING_CPUS environment variable to the container.
// This allows the container to be aware of which CPUs are designated for housekeeping tasks.
func injectHousekeepingEnv(specgen *generate.Generator, housekeeping cpuset.CPUSet) error {
	if specgen == nil {
		return errors.New("specgen is nil, specgen")
	}

	specgen.AddProcessEnv(HousekeepingCPUsEnvVar, housekeeping.String())

	return nil
}

// getThreadSiblings returns thread siblings for the given CPU by reading
// currentSysCPUDir/cpuX/topology/thread_siblings_list. The returned set includes the original input CPU.
func getThreadSiblings(cpu int, sysCPUDir string) (cpuset.CPUSet, error) {
	originalCPUSet := cpuset.New(cpu)

	siblingsFile := filepath.Join(
		sysCPUDir,
		fmt.Sprintf("cpu%d", cpu),
		"topology",
		"thread_siblings_list",
	)

	content, err := os.ReadFile(siblingsFile)
	if err != nil {
		// If the file doesn't exist, this CPU has no siblings (or is not hyperthreaded),
		// so return the original CPU.
		return originalCPUSet, nil
	}

	siblingsStr := strings.TrimSpace(string(content))

	cpuSiblings, err := cpuset.Parse(siblingsStr)
	if err != nil {
		return cpuset.New(), fmt.Errorf(
			"failed to parse thread siblings %q for CPU %d: %w",
			siblingsStr,
			cpu,
			err,
		)
	}

	// If the content of the siblings file yields an empty CPU set, we return the original CPU's set.
	if cpuSiblings.IsEmpty() {
		return originalCPUSet, nil
	}

	return cpuSiblings, nil
}
