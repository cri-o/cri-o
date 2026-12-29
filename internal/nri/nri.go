package nri

import (
	"context"
	"fmt"
	"sync"

	nri "github.com/containerd/nri/pkg/adaptation"
	"github.com/sirupsen/logrus"

	config "github.com/cri-o/cri-o/internal/config/nri"
	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/version"
)

// API provides an API for interfacing NRI from the rest of cri-o. It is
// agnostic to the internal representation of pods and containers. A
// corresponding Domain interface provides the abstraction for those
// functions where such knowledge is necessary. server.Server registers
// this Domain interface for us.
//
// Since we only deal with CRI pods and containers in cri-o, this split
// to two separate interfaces is artificial. The reason we have it is to
// keep the NRI adaptation structurally as close to other runtimes as
// possible, with the aim to lower the overall mental cost of maintaining
// the runtime adaptations.
type API interface {
	// IsEnabled returns true if the NRI interface is enabled and initialized.
	IsEnabled() bool

	// Start start the NRI interface, allowing external NRI plugins to
	// connect, register, and hook themselves into the lifecycle events
	// of pods and containers.
	Start() error

	// Stop stops the NRI interface.
	Stop()

	// RunPodSandbox relays pod creation events to NRI.
	RunPodSandbox(context.Context, PodSandbox) error

	// UpdatePodSandbox relays the corresponding request to the plugins. If
	// the plugins accept the request, apply is called to store the accepted
	// values. It runs while the NRI lock is still held, the same lock that
	// serializes plugin synchronization, so a plugin synchronizing with the
	// runtime sees either the previous or the updated values, never a stale
	// snapshot.
	UpdatePodSandbox(
		context.Context,
		PodSandbox,
		*nri.LinuxResources,
		*nri.LinuxResources,
		func(),
	) error

	// StopPodSandbox relays pod shutdown events to NRI.
	StopPodSandbox(context.Context, PodSandbox) error

	// RemovePodSandbox relays pod removal events to NRI.
	RemovePodSandbox(context.Context, PodSandbox) error

	// CreateContainer relays container creation requests to NRI.
	CreateContainer(context.Context, PodSandbox, Container) (*nri.ContainerAdjustment, error)

	// PostCreateContainer relays successful container creation events to NRI.
	PostCreateContainer(context.Context, PodSandbox, Container) error

	// StartContainer relays container start request notifications to NRI.
	StartContainer(context.Context, PodSandbox, Container) error

	// PostStartContainer relays successful container startup events to NRI.
	PostStartContainer(context.Context, PodSandbox, Container) error

	// UpdateContainer relays container update requests to NRI.
	UpdateContainer(
		context.Context,
		PodSandbox,
		Container,
		*nri.LinuxResources,
	) (*nri.LinuxResources, error)

	// PostUpdateContainer relays successful container update events to NRI.
	PostUpdateContainer(context.Context, PodSandbox, Container) error

	// StopContainer relays container stop requests to NRI.
	StopContainer(context.Context, PodSandbox, Container) error

	// StopContainer relays container removal events to NRI.
	RemoveContainer(context.Context, PodSandbox, Container) error
}

type State int

const (
	Created State = iota + 1
	Running
	Stopped
	Removed
)

type local struct {
	// The mutex serializes plugin interactions and spec conversion against
	// plugin resource updates. Read container status before taking it: GetStatus
	// takes opLock, which a hung stop can hold indefinitely. Spec getters do not
	// take opLock, but their shared resource fields require this mutex.
	//
	// Plugin synchronization still reads status under the mutex to keep its
	// snapshot consistent with the bookkeeping. Plugin-requested updates also
	// take per-container locks. These paths can still stall NRI on a hung stop.
	sync.Mutex

	cfg *config.Config
	nri *nri.Adaptation

	state map[string]State
}

var _ API = &local{}

// New creates an instance of the NRI interface with the given configuration.
func New(cfg *config.Config) (*local, error) {
	logrus.Info("Create NRI interface")

	l := &local{
		cfg: cfg,
	}

	if !cfg.Enabled {
		logrus.Info("NRI interface is disabled in the configuration.")

		return l, nil
	}

	vInfo, err := version.Get(false)
	if err != nil {
		return nil, fmt.Errorf("failed to determine version: %w", err)
	}

	var (
		runtimeName    = "cri-o"
		runtimeVersion = vInfo.Version
		opts           = cfg.ToOptions()
		syncFn         = l.syncPlugin
		updateFn       = l.updateFromPlugin
	)

	cfg.ConfigureTimeouts()

	l.nri, err = nri.New(runtimeName, runtimeVersion, syncFn, updateFn, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize NRI interface: %w", err)
	}

	l.state = make(map[string]State)

	return l, nil
}

func (l *local) Start() error {
	if !l.IsEnabled() {
		return nil
	}

	if err := l.nri.Start(); err != nil {
		return fmt.Errorf("failed to start NRI interface: %w", err)
	}

	return nil
}

func (l *local) Stop() {
	if !l.IsEnabled() {
		return
	}

	l.Lock()
	defer l.Unlock()

	l.nri.Stop()
	l.nri = nil
}

func (l *local) RunPodSandbox(ctx context.Context, pod PodSandbox) error {
	if !l.IsEnabled() {
		return nil
	}

	l.Lock()
	defer l.Unlock()

	request := &nri.RunPodSandboxRequest{
		Pod: podSandboxToNRI(pod),
	}

	err := l.nri.RunPodSandbox(ctx, request)

	return err
}

func (l *local) UpdatePodSandbox(
	ctx context.Context,
	pod PodSandbox,
	overhead, resources *nri.LinuxResources,
	apply func(),
) error {
	if !l.IsEnabled() {
		// Without NRI there is no plugin that could reject the request, so
		// the accepted values can be applied right away.
		apply()

		return nil
	}

	l.Lock()
	defer l.Unlock()

	request := &nri.UpdatePodSandboxRequest{
		Pod:                    podSandboxToNRI(pod),
		OverheadLinuxResources: overhead,
		LinuxResources:         resources,
	}

	if _, err := l.nri.UpdatePodSandbox(ctx, request); err != nil {
		return err
	}

	// Apply the accepted values while the lock is still held. The lock also
	// serializes plugin synchronization, so storing the values outside of it
	// would let a plugin synchronizing in between observe a stale snapshot.
	apply()

	return nil
}

func (l *local) StopPodSandbox(ctx context.Context, pod PodSandbox) error {
	if !l.IsEnabled() {
		return nil
	}

	l.Lock()
	defer l.Unlock()

	request := &nri.StopPodSandboxRequest{
		Pod: podSandboxToNRI(pod),
	}

	err := l.nri.StopPodSandbox(ctx, request)

	return err
}

func (l *local) RemovePodSandbox(ctx context.Context, pod PodSandbox) error {
	if !l.IsEnabled() {
		return nil
	}

	l.Lock()
	defer l.Unlock()

	request := &nri.RemovePodSandboxRequest{
		Pod: podSandboxToNRI(pod),
	}

	err := l.nri.RemovePodSandbox(ctx, request)

	return err
}

func (l *local) CreateContainer(
	ctx context.Context,
	pod PodSandbox,
	ctr Container,
) (*nri.ContainerAdjustment, error) {
	if !l.IsEnabled() {
		return nil, nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.CreateContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	response, err := l.nri.CreateContainer(ctx, request)
	l.setState(request.GetContainer().GetId(), Created)

	if err != nil {
		return nil, err
	}

	if _, err := l.applyUpdates(ctx, response.GetUpdate()); err != nil {
		return nil, err
	}

	return response.GetAdjust(), nil
}

func (l *local) PostCreateContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.PostCreateContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	err := l.nri.PostCreateContainer(ctx, request)

	return err
}

func (l *local) StartContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.StartContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	err := l.nri.StartContainer(ctx, request)

	l.setState(request.GetContainer().GetId(), Running)

	return err
}

func (l *local) PostStartContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.PostStartContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	err := l.nri.PostStartContainer(ctx, request)

	return err
}

func (l *local) UpdateContainer(
	ctx context.Context,
	pod PodSandbox,
	ctr Container,
	req *nri.LinuxResources,
) (*nri.LinuxResources, error) {
	if !l.IsEnabled() {
		return nil, nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.UpdateContainerRequest{
		Pod:            podSandboxToNRI(pod),
		Container:      containerToNRI(ctr, status),
		LinuxResources: req,
	}

	response, err := l.nri.UpdateContainer(ctx, request)
	if err != nil {
		return nil, err
	}

	_, err = l.evictContainers(ctx, response.GetEvict())
	if err != nil {
		return nil, err
	}

	cnt := len(response.GetUpdate())
	if cnt == 0 {
		return nil, nil
	}

	if cnt > 1 {
		_, err = l.applyUpdates(ctx, response.GetUpdate()[0:cnt-1])
		if err != nil {
			return nil, err
		}
	}

	return response.GetUpdate()[cnt-1].GetLinux().GetResources(), nil
}

func (l *local) PostUpdateContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	request := &nri.PostUpdateContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	err := l.nri.PostUpdateContainer(ctx, request)

	return err
}

func (l *local) StopContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	// Check the bookkeeping before converting the pod and container. The
	// conversion runs under the mutex, and a container NRI does not track has
	// nothing to stop, so the work would only lengthen the mutex hold.
	if !l.needsStopping(ctr.GetID()) {
		return nil
	}

	request := &nri.StopContainerRequest{
		Pod:       podSandboxToNRI(pod),
		Container: containerToNRI(ctr, status),
	}

	return l.stopContainer(ctx, request)
}

// stopContainer sends a StopContainer request to the plugins. The lock must
// be held by the caller.
func (l *local) stopContainer(ctx context.Context, request *nri.StopContainerRequest) error {
	if !l.needsStopping(request.GetContainer().GetId()) {
		return nil
	}

	response, err := l.nri.StopContainer(ctx, request)
	l.setState(request.GetContainer().GetId(), Stopped)

	if err != nil {
		return err
	}

	_, err = l.applyUpdates(ctx, response.GetUpdate())

	return err
}

func (l *local) RemoveContainer(ctx context.Context, pod PodSandbox, ctr Container) error {
	if !l.IsEnabled() {
		return nil
	}

	status := ctr.GetStatus()

	l.Lock()
	defer l.Unlock()

	// Check the bookkeeping before converting the pod and container. The
	// conversion runs under the mutex, and a container NRI does not track has
	// nothing to remove, so the work would only lengthen the mutex hold.
	if !l.needsRemoval(ctr.GetID()) {
		return nil
	}

	podNRI := podSandboxToNRI(pod)
	stopRequest := &nri.StopContainerRequest{
		Pod:       podNRI,
		Container: containerToNRI(ctr, status),
	}

	if err := l.stopContainer(ctx, stopRequest); err != nil {
		log.Warnf(ctx, "Container NRI stop request failed: %v", err)
	}

	// Convert the container again after the stop: plugins may return updates
	// in their stop response, and the remove request must reflect them.
	request := &nri.RemoveContainerRequest{
		Pod:       podNRI,
		Container: containerToNRI(ctr, status),
	}

	err := l.nri.RemoveContainer(ctx, request)
	l.setState(request.GetContainer().GetId(), Removed)

	return err
}

func (l *local) IsEnabled() bool {
	return l != nil && l.cfg.Enabled
}

func (l *local) syncPlugin(ctx context.Context, syncFn nri.SyncCB) error {
	// The snapshot must be taken under the mutex: otherwise a container
	// removed between the snapshot and the lock would be re-added to the
	// bookkeeping below and reported to the plugin as running, and never
	// removed again. See the comment on the mutex for the consequence.
	l.Lock()
	defer l.Unlock()

	log.Infof(ctx, "Synchronizing NRI (plugin) with current runtime state")

	pods := podSandboxesToNRI(domains.listPodSandboxes(ctx))
	containers := containersToNRI(domains.listContainers())

	for _, ctr := range containers {
		switch ctr.GetState() {
		case nri.ContainerState_CONTAINER_CREATED:
			l.setState(ctr.GetId(), Created)
		case nri.ContainerState_CONTAINER_RUNNING, nri.ContainerState_CONTAINER_PAUSED:
			l.setState(ctr.GetId(), Running)
		case nri.ContainerState_CONTAINER_STOPPED:
			l.setState(ctr.GetId(), Stopped)
		default:
			l.setState(ctr.GetId(), Removed)
		}
	}

	updates, err := syncFn(ctx, pods, containers)
	if err != nil {
		return err
	}

	_, err = l.applyUpdates(ctx, updates)
	if err != nil {
		return err
	}

	return nil
}

func (l *local) updateFromPlugin(
	ctx context.Context,
	req []*nri.ContainerUpdate,
) ([]*nri.ContainerUpdate, error) {
	l.Lock()
	defer l.Unlock()

	log.Infof(ctx, "Unsolicited container update from NRI")

	failed, err := l.applyUpdates(ctx, req)

	return failed, err
}

func (l *local) applyUpdates(
	ctx context.Context,
	updates []*nri.ContainerUpdate,
) ([]*nri.ContainerUpdate, error) {
	failed, err := domains.updateContainers(ctx, updates)

	return failed, err
}

func (l *local) evictContainers(
	ctx context.Context,
	evict []*nri.ContainerEviction,
) ([]*nri.ContainerEviction, error) {
	failed, err := domains.evictContainers(ctx, evict)

	return failed, err
}

func (l *local) setState(id string, state State) {
	if state != Removed {
		l.state[id] = state

		return
	}

	delete(l.state, id)
}

func (l *local) needsStopping(id string) bool {
	s := l.getState(id)
	if s == Created || s == Running {
		return true
	}

	return false
}

func (l *local) needsRemoval(id string) bool {
	s := l.getState(id)
	if s == Created || s == Running || s == Stopped {
		return true
	}

	return false
}

func (l *local) getState(id string) State {
	if state, ok := l.state[id]; ok {
		return state
	}

	return Removed
}
