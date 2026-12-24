package nri

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"

	config "github.com/cri-o/cri-o/internal/config/nri"
)

func TestContainerNotificationsWithBlockedStatus(t *testing.T) {
	l := newTestLocal(t)
	pod := &testPodSandbox{PodSandbox: &api.PodSandbox{Id: "pod"}}

	for name, notify := range containerNotifications(l) {
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			var workers sync.WaitGroup

			t.Cleanup(func() {
				unblock()
				workers.Wait()
			})

			ctr := newTestContainer("blocked")
			ctr.status = func() *ContainerStatus {
				close(entered)
				<-release

				return &ContainerStatus{State: api.ContainerState_CONTAINER_RUNNING}
			}
			l.state[ctr.GetID()] = Running

			result := make(chan error, 1)

			workers.Go(func() { result <- notify(t.Context(), pod, ctr) })
			waitFor(t, entered)

			// Exercise unrelated lifecycle calls while the first container's
			// status read is blocked, independently of stop cancellation.
			other := make(chan error, 1)

			workers.Go(func() {
				if err := l.RunPodSandbox(t.Context(), pod); err != nil {
					other <- err

					return
				}

				other <- l.PostUpdateContainer(t.Context(), pod, newTestContainer("other"))
			})
			require.NoError(t, waitFor(t, other))

			unblock()
			require.NoError(t, waitFor(t, result))
		})
	}
}

func TestContainerNotificationsWithPluginUpdate(t *testing.T) {
	l := newTestLocal(t)
	pod := &testPodSandbox{PodSandbox: &api.PodSandbox{Id: "pod"}}

	for name, notify := range containerNotifications(l) {
		t.Run(name, func(t *testing.T) {
			updating := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			var workers sync.WaitGroup

			oldDomain := domains.domain

			t.Cleanup(func() {
				unblock()
				workers.Wait()

				domains.domain = oldDomain
			})

			ctr := newTestContainer("updating")
			l.state[ctr.GetID()] = Running
			statusRead := make(chan struct{})
			ctr.status = func() *ContainerStatus {
				close(statusRead)

				return &ContainerStatus{State: api.ContainerState_CONTAINER_RUNNING}
			}
			// Remove converts the container twice (stop, then remove). Only the
			// first conversion is checked, so never block the notification on
			// the later ones: a blocked worker would hang the cleanup.
			resourcesRead := make(chan *api.LinuxResources, 1)
			ctr.linux.readResources = func(resources *api.LinuxResources) {
				select {
				case resourcesRead <- resources:
				default:
				}
			}

			// Model the in-place resource writes performed by the server for
			// a plugin update. Conversion must wait and see the updated values.
			domains.domain = &testDomain{
				update: func(_ context.Context, _ *api.ContainerUpdate) error {
					close(updating)
					<-release

					ctr.linux.resources.CPU.Cpus = "1"
					ctr.linux.resources.Unified["memory.high"] = "2000"

					return nil
				},
			}

			updated := make(chan error, 1)

			workers.Go(func() {
				_, err := l.updateFromPlugin(
					t.Context(),
					[]*api.ContainerUpdate{{ContainerId: ctr.GetID()}},
				)
				updated <- err
			})
			waitFor(t, updating)

			result := make(chan error, 1)

			workers.Go(func() { result <- notify(t.Context(), pod, ctr) })
			waitFor(t, statusRead)

			var early *api.LinuxResources
			select {
			case early = <-resourcesRead:
			case <-time.After(50 * time.Millisecond):
			}

			unblock()
			require.NoError(t, waitFor(t, updated))
			require.NoError(t, waitFor(t, result))
			require.Nil(t, early, "converted resources while a plugin update held the NRI mutex")

			resources := waitFor(t, resourcesRead)
			require.Equal(t, "1", resources.GetCpu().GetCpus())
			require.Equal(t, "2000", resources.GetUnified()["memory.high"])
		})
	}
}

func newTestLocal(t *testing.T) *local {
	t.Helper()

	l, err := New(config.New())
	require.NoError(t, err)
	t.Cleanup(l.Stop)

	return l
}

// TestUpdatePodSandboxAppliesUnderLock checks that the values stored for an
// accepted update are applied while the NRI lock is still held. The same lock
// serializes plugin synchronization, so applying the values outside of it
// would let a plugin synchronizing in between observe a stale snapshot.
func TestUpdatePodSandboxAppliesUnderLock(t *testing.T) {
	l := newTestLocal(t)
	pod := &testPodSandbox{PodSandbox: &api.PodSandbox{Id: "pod"}}

	var applied, locked bool

	err := l.UpdatePodSandbox(
		t.Context(),
		pod,
		&api.LinuxResources{},
		&api.LinuxResources{},
		func() {
			applied = true

			if l.TryLock() {
				l.Unlock()

				return
			}

			locked = true
		},
	)
	require.NoError(t, err)
	require.True(t, applied, "values applied for an accepted update")
	require.True(t, locked, "values applied outside of the NRI lock")
}

// TestUpdatePodSandboxDoesNotApplyOnRejection checks that the values are not
// applied when a plugin rejects the update. A rejected update must leave the
// sandbox holding the previously applied values.
func TestUpdatePodSandboxDoesNotApplyOnRejection(t *testing.T) {
	// The socket path has to stay short, the length of a unix socket path
	// is limited by the kernel.
	dir, err := os.MkdirTemp("", "nri") //nolint:usetesting // the socket path must stay short
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })

	socket := filepath.Join(dir, "nri.sock")
	cfg := config.New()
	cfg.SocketPath = socket

	l, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(l.Stop)

	oldDomain := domains.domain
	domains.domain = &testDomain{}

	t.Cleanup(func() { domains.domain = oldDomain })

	require.NoError(t, l.Start())

	// The plugin name has to carry its index, the runtime rejects a name
	// which cannot be parsed.
	t.Setenv(api.PluginNameEnvVar, "00-test")
	t.Setenv(api.PluginIdxEnvVar, "00")

	pod := &testPodSandbox{PodSandbox: &api.PodSandbox{Id: "pod"}}

	plugin := &testUpdatePodPlugin{err: errors.New("update rejected")}

	stubPlugin, err := stub.New(
		plugin,
		stub.WithSocketPath(socket),
	)
	require.NoError(t, err)
	require.NoError(t, stubPlugin.Start(t.Context()))
	t.Cleanup(stubPlugin.Stop)

	var applied bool

	// The runtime registers the plugin asynchronously, retry until it has
	// handled a request.
	deadline := time.Now().Add(10 * time.Second)

	for {
		applied = false

		err = l.UpdatePodSandbox(
			t.Context(),
			pod,
			&api.LinuxResources{},
			&api.LinuxResources{},
			func() { applied = true },
		)

		if plugin.handled.Load() || time.Now().After(deadline) {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	require.Error(t, err)
	require.False(t, applied, "values applied for a rejected update")
}

// TestUntrackedContainerSkipsConversion checks that stop and remove
// notifications for a container NRI does not track return without converting
// the pod and container. That conversion runs under the NRI mutex, so doing it
// for a container with nothing to stop or remove only lengthens the hold that
// unrelated lifecycle operations queue behind.
func TestUntrackedContainerSkipsConversion(t *testing.T) {
	pod := &testPodSandbox{PodSandbox: &api.PodSandbox{Id: "pod"}}

	for _, call := range []string{"stop", "remove"} {
		for name, tracked := range map[string]bool{"untracked": false, "tracked": true} {
			t.Run(call+"/"+name, func(t *testing.T) {
				l := newTestLocal(t)

				notify := map[string]func(context.Context, PodSandbox, Container) error{
					"stop":   l.StopContainer,
					"remove": l.RemoveContainer,
				}[call]

				ctr := newTestContainer("ctr")

				var converted atomic.Bool

				ctr.linux.readResources = func(*api.LinuxResources) { converted.Store(true) }

				if tracked {
					l.state[ctr.GetID()] = Running
				}

				require.NoError(t, notify(t.Context(), pod, ctr))
				require.Equal(t, tracked, converted.Load(),
					"container spec conversion under the NRI mutex")
			})
		}
	}
}

func containerNotifications(
	l *local,
) map[string]func(context.Context, PodSandbox, Container) error {
	return map[string]func(context.Context, PodSandbox, Container) error{
		"create": func(ctx context.Context, pod PodSandbox, ctr Container) error {
			_, err := l.CreateContainer(ctx, pod, ctr)

			return err
		},
		"post-create": l.PostCreateContainer,
		"start":       l.StartContainer,
		"post-start":  l.PostStartContainer,
		"update": func(ctx context.Context, pod PodSandbox, ctr Container) error {
			_, err := l.UpdateContainer(ctx, pod, ctr, &api.LinuxResources{})

			return err
		},
		"post-update": l.PostUpdateContainer,
		"stop":        l.StopContainer,
		"remove":      l.RemoveContainer,
	}
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for NRI operation")

		var zero T

		return zero
	}
}

type testContainer struct {
	*api.Container

	status func() *ContainerStatus
	linux  *testLinuxContainer
}

func newTestContainer(id string) *testContainer {
	return &testContainer{
		Container: &api.Container{Id: id},
		linux: &testLinuxContainer{
			resources: &specs.LinuxResources{
				CPU:     &specs.LinuxCPU{Cpus: "0"},
				Unified: map[string]string{"memory.high": "1000"},
			},
		},
	}
}

func (c *testContainer) GetID() string                     { return c.GetId() }
func (c *testContainer) GetDomain() string                 { return "test" }
func (c *testContainer) GetPodSandboxID() string           { return c.GetPodSandboxId() }
func (c *testContainer) GetSpec() *specs.Spec              { return nil }
func (c *testContainer) GetLinuxContainer() LinuxContainer { return c.linux }

func (c *testContainer) GetStatus() *ContainerStatus {
	if c.status != nil {
		return c.status()
	}

	return &ContainerStatus{State: api.ContainerState_CONTAINER_RUNNING}
}

type testLinuxContainer struct {
	*api.LinuxContainer

	resources     *specs.LinuxResources
	readResources func(*api.LinuxResources)
}

func (c *testLinuxContainer) GetLinuxNamespaces() []*api.LinuxNamespace { return c.GetNamespaces() }
func (c *testLinuxContainer) GetLinuxDevices() []*api.LinuxDevice       { return c.GetDevices() }
func (c *testLinuxContainer) GetOOMScoreAdj() *int                      { return nil }
func (c *testLinuxContainer) GetIOPriority() *api.LinuxIOPriority       { return c.GetIoPriority() }

func (c *testLinuxContainer) GetLinuxResources() *api.LinuxResources {
	resources := api.FromOCILinuxResources(c.resources, nil)
	if c.readResources != nil {
		c.readResources(resources)
	}

	return resources
}

type testPodSandbox struct {
	*api.PodSandbox
}

func (p *testPodSandbox) GetDomain() string { return "test" }
func (p *testPodSandbox) GetID() string     { return p.GetId() }
func (p *testPodSandbox) GetUID() string    { return p.GetUid() }
func (p *testPodSandbox) GetIPs() []string  { return p.GetIps() }

func (p *testPodSandbox) GetLinuxPodSandbox() LinuxPodSandbox {
	return &testLinuxPodSandbox{LinuxPodSandbox: p.GetLinux()}
}

type testLinuxPodSandbox struct {
	*api.LinuxPodSandbox
}

func (p *testLinuxPodSandbox) GetLinuxNamespaces() []*api.LinuxNamespace { return p.GetNamespaces() }
func (p *testLinuxPodSandbox) GetLinuxResources() *api.LinuxResources    { return p.GetResources() }

func (p *testLinuxPodSandbox) GetPodLinuxOverhead() *api.LinuxResources { return p.GetPodOverhead() }

func (p *testLinuxPodSandbox) GetPodLinuxResources() *api.LinuxResources { return p.GetPodResources() }

type testDomain struct {
	Domain

	update func(context.Context, *api.ContainerUpdate) error
}

func (d *testDomain) UpdateContainer(ctx context.Context, update *api.ContainerUpdate) error {
	return d.update(ctx, update)
}

func (d *testDomain) ListPodSandboxes(context.Context) []PodSandbox { return nil }

func (d *testDomain) ListContainers() []Container { return nil }

// testUpdatePodPlugin is an NRI plugin rejecting pod sandbox updates.
type testUpdatePodPlugin struct {
	err     error
	handled atomic.Bool
}

func (p *testUpdatePodPlugin) UpdatePodSandbox(
	context.Context, *api.PodSandbox, *api.LinuxResources, *api.LinuxResources,
) error {
	p.handled.Store(true)

	return p.err
}
