package statsserver

import (
	"context"
	"errors"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	cstorage "go.podman.io/storage"
	drivers "go.podman.io/storage/drivers"
	"go.podman.io/storage/pkg/directory"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/lib/sandbox"
	"github.com/cri-o/cri-o/internal/lib/stats"
	"github.com/cri-o/cri-o/internal/memorystore"
	"github.com/cri-o/cri-o/internal/oci"
	"github.com/cri-o/cri-o/pkg/config"
)

type fakeRuntimeImpl struct {
	oci.RuntimeImpl

	cgroupStats      *stats.CgroupStats
	cgroupStatsErr   error
	cgroupStatsCalls int
	diskStats        *stats.DiskStats
	diskStatsErr     error
	diskStatsCalls   int
}

func (f *fakeRuntimeImpl) CgroupStats(
	_ context.Context,
	_ *oci.Container,
	_ string,
) (*stats.CgroupStats, error) {
	f.cgroupStatsCalls++

	return f.cgroupStats, f.cgroupStatsErr
}

func (f *fakeRuntimeImpl) DiskStats(
	_ context.Context,
	_ *oci.Container,
	_ string,
) (*stats.DiskStats, error) {
	f.diskStatsCalls++

	return f.diskStats, f.diskStatsErr
}

type fakeStore struct {
	cstorage.Store

	driver    drivers.Driver
	driverErr error
	container *cstorage.Container
}

func (f *fakeStore) GraphDriver() (drivers.Driver, error) {
	if f.driver != nil || f.driverErr != nil {
		return f.driver, f.driverErr
	}

	return nil, errors.New("no graph driver in test")
}

func (f *fakeStore) Container(string) (*cstorage.Container, error) {
	if f.container != nil {
		return f.container, nil
	}

	return nil, errors.New("no container in test")
}

type fakeGraphDriver struct {
	drivers.Driver

	usage *directory.DiskUsage
	err   error
}

func (f *fakeGraphDriver) ReadWriteDiskUsage(string) (*directory.DiskUsage, error) {
	return f.usage, f.err
}

type fakeParentServer struct {
	runtime   *oci.Runtime
	cfg       *config.Config
	store     cstorage.Store
	sandboxes map[string]*sandbox.Sandbox
}

func (f *fakeParentServer) Runtime() *oci.Runtime { return f.runtime }
func (f *fakeParentServer) Store() cstorage.Store {
	if f.store != nil {
		return f.store
	}

	return &fakeStore{}
}
func (f *fakeParentServer) ListSandboxes() []*sandbox.Sandbox { return nil }
func (f *fakeParentServer) GetSandbox(id string) *sandbox.Sandbox {
	return f.sandboxes[id]
}
func (f *fakeParentServer) Config() *config.Config { return f.cfg }

func newTestSandbox(t *testing.T, id string) *sandbox.Sandbox {
	t.Helper()

	b := sandbox.NewBuilder()
	b.SetID(id)
	b.SetName("test-sandbox")
	b.SetLogDir("/tmp")
	b.SetShmPath("/dev/shm")
	b.SetNamespace("default")
	b.SetKubeName("test-pod")
	b.SetMountLabel("")
	b.SetProcessLabel("")
	b.SetCgroupParent("/kubepods/test")
	b.SetRuntimeHandler("runc")
	b.SetResolvPath("/etc/resolv.conf")
	b.SetHostname("test-host")
	b.SetPortMappings(nil)
	b.SetPrivileged(false)
	b.SetHostNetwork(false)
	b.SetUsernsMode("")
	b.SetPodLinuxOverhead(nil)
	b.SetPodLinuxResources(nil)
	b.SetCreatedAt(time.Now())

	if err := b.SetCRISandbox(
		id,
		nil,
		nil,
		&types.PodSandboxMetadata{Name: "test-pod", Namespace: "default"},
	); err != nil {
		t.Fatalf("SetCRISandbox: %v", err)
	}

	containers := memorystore.New[*oci.Container]()
	b.SetContainers(containers)

	sb, err := b.GetSandbox()
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}

	return sb
}

func newRunningContainer(t *testing.T, id, name string) *oci.Container {
	t.Helper()

	ctr, err := oci.NewContainer(
		id, name, "", "", nil, nil, nil,
		"", nil, nil, "", &types.ContainerMetadata{Name: name}, "",
		false, false, false, "", "", time.Now(), "",
	)
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}

	ctr.SetStateAndSpoofPid(&oci.ContainerState{
		State: specs.State{Status: oci.ContainerStateRunning},
	})

	return ctr
}

// newTestStatsServer returns a stats server whose parent server state holds
// the given sandboxes.
func newTestStatsServer(
	t *testing.T,
	rt *oci.Runtime,
	cfg *config.Config,
	sboxes ...*sandbox.Sandbox,
) *StatsServer {
	t.Helper()

	return newTestStatsServerWithStore(t, rt, cfg, nil, sboxes...)
}

func newTestStatsServerWithStore(
	t *testing.T,
	rt *oci.Runtime,
	cfg *config.Config,
	store cstorage.Store,
	sboxes ...*sandbox.Sandbox,
) *StatsServer {
	t.Helper()

	parent := &fakeParentServer{
		runtime:   rt,
		cfg:       cfg,
		store:     store,
		sandboxes: make(map[string]*sandbox.Sandbox, len(sboxes)),
	}
	for _, sb := range sboxes {
		parent.sandboxes[sb.ID()] = sb
	}

	return &StatsServer{
		parentServerIface: parent,
		sboxStats:         make(map[string]*types.PodSandboxStats),
		ctrStats:          make(map[string]*types.ContainerStats),
		sboxMetrics:       make(map[string]*SandboxMetrics),
		ctx:               context.Background(),
	}
}

func TestUpdateSandboxContainerStatsError(t *testing.T) {
	t.Parallel()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStatsErr: errors.New("cgroup deleted"),
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, cfg)
	result := ss.updateSandbox(sb)

	if result == nil {
		t.Fatal("updateSandbox returned nil")
	}

	if len(result.GetLinux().GetContainers()) != 0 {
		t.Errorf(
			"expected 0 container stats (error should skip), got %d",
			len(result.GetLinux().GetContainers()),
		)
	}
}

//nolint:staticcheck // testing deprecated field
func TestUpdateSandboxDiskStatsError(t *testing.T) {
	t.Parallel()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	cfg.IncludedPodMetrics = []string{config.DiskMetrics}

	if err := cfg.StatsConfig.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats:  &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStatsErr: errors.New("disk stats unavailable"),
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, cfg)
	result := ss.updateSandbox(sb)

	if result == nil {
		t.Fatal("updateSandbox returned nil")
	}

	if len(result.GetLinux().GetContainers()) != 1 {
		t.Fatalf(
			"expected 1 container stats despite disk error, got %d",
			len(result.GetLinux().GetContainers()),
		)
	}

	if result.GetLinux().GetContainers()[0].GetCpu() == nil {
		t.Error("expected CPU stats to be present")
	}

	if result.GetLinux().GetContainers()[0].GetMemory() == nil {
		t.Error("expected memory stats to be present")
	}
}

// TestUpdateContainerStatsDoesNotCollectDiskStats verifies that the container
// CRI stats path does not invoke DiskStats: populateWritableLayer always
// overwrites the writable layer with the graph driver numbers, so collecting
// disk stats there is wasted work.
func TestUpdateContainerStatsDoesNotCollectDiskStats(t *testing.T) {
	t.Parallel()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-2", "disk-stats-container")

	fake := &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	}
	rt.SetRuntimeImpl("ctr-2", fake)

	sb := newTestSandbox(t, "sb-2")

	ss := newTestStatsServerWithStore(t, rt, cfg, &fakeStore{
		driver: &fakeGraphDriver{
			usage: &directory.DiskUsage{Size: 4096, InodeCount: 17},
		},
		container: &cstorage.Container{ID: "ctr-2", LayerID: "layer-ctr-2"},
	})
	result := ss.updateContainerStats(ctr, sb)

	if result == nil {
		t.Fatal("updateContainerStats returned nil")
	}

	if fake.diskStatsCalls != 0 {
		t.Errorf(
			"expected no disk stats collection on the CRI stats path, got %d calls",
			fake.diskStatsCalls,
		)
	}

	writableLayer := result.GetWritableLayer()
	if writableLayer == nil {
		t.Fatal("expected writable layer stats to be populated")
	}

	if got := writableLayer.GetUsedBytes().GetValue(); got != 4096 {
		t.Errorf("expected writable layer UsedBytes 4096, got %d", got)
	}

	if got := writableLayer.GetInodesUsed().GetValue(); got != 17 {
		t.Errorf("expected writable layer InodesUsed 17, got %d", got)
	}
}

// TestUpdateSandboxSkipsDiskStatsWhenDiskMetricsDisabled verifies that
// updateSandbox does not collect disk stats when the disk pod metric is not
// enabled: nothing consumes them, and collecting them walks the whole
// container rootfs. The CRI writable layer is still populated separately by
// populateWritableLayer.
func TestUpdateSandboxSkipsDiskStatsWhenDiskMetricsDisabled(t *testing.T) {
	t.Parallel()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-3", "sandbox-disk-stats-container")

	fake := &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	}
	rt.SetRuntimeImpl("ctr-3", fake)

	sb := newTestSandbox(t, "sb-3")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServerWithStore(t, rt, cfg, &fakeStore{
		driver: &fakeGraphDriver{
			usage: &directory.DiskUsage{Size: 8192, InodeCount: 29},
		},
		container: &cstorage.Container{ID: "ctr-3", LayerID: "layer-ctr-3"},
	})
	result := ss.updateSandbox(sb)

	if result == nil {
		t.Fatal("updateSandbox returned nil")
	}

	containers := result.GetLinux().GetContainers()
	if len(containers) != 1 {
		t.Fatalf("expected 1 container stats, got %d", len(containers))
	}

	if fake.diskStatsCalls != 0 {
		t.Errorf(
			"expected no disk stats collection when disk metrics are disabled, got %d calls",
			fake.diskStatsCalls,
		)
	}

	writableLayer := containers[0].GetWritableLayer()
	if writableLayer == nil {
		t.Fatal("expected writable layer stats to be populated")
	}

	if got := writableLayer.GetUsedBytes().GetValue(); got != 8192 {
		t.Errorf("expected writable layer UsedBytes 8192, got %d", got)
	}

	if got := writableLayer.GetInodesUsed().GetValue(); got != 29 {
		t.Errorf("expected writable layer InodesUsed 29, got %d", got)
	}
}

// TestUpdateSandboxCollectsDiskStatsWhenDiskMetricsEnabled verifies that the
// disk metrics collector still gets disk stats when the disk pod metric is
// enabled.
//
//nolint:staticcheck // testing deprecated field
func TestUpdateSandboxCollectsDiskStatsWhenDiskMetricsEnabled(t *testing.T) {
	t.Parallel()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	cfg.IncludedPodMetrics = []string{config.DiskMetrics}

	if err := cfg.StatsConfig.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-4", "disk-metrics-container")

	fake := &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	}
	rt.SetRuntimeImpl("ctr-4", fake)

	sb := newTestSandbox(t, "sb-4")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, cfg, sb)
	if result := ss.updateSandbox(sb); result == nil {
		t.Fatal("updateSandbox returned nil")
	}

	if fake.diskStatsCalls != 1 {
		t.Fatalf(
			"expected disk stats collected once for enabled disk metrics, got %d calls",
			fake.diskStatsCalls,
		)
	}

	var foundFsMetric bool

	for _, cm := range ss.sboxMetrics["sb-4"].GetMetric().GetContainerMetrics() {
		for _, m := range cm.GetMetrics() {
			if m.GetName() == "container_fs_usage_bytes" {
				foundFsMetric = true
			}
		}
	}

	if !foundFsMetric {
		t.Error("expected container_fs_usage_bytes metric to be generated")
	}
}

func testConfigWithMetrics(t *testing.T, metrics ...string) *config.Config {
	t.Helper()

	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	cfg.IncludedPodMetrics = metrics //nolint:staticcheck // user-input field is the only way to seed EnabledPodMetrics via Validate
	if err := cfg.StatsConfig.Validate(); err != nil {
		t.Fatalf("StatsConfig.Validate: %v", err)
	}

	return cfg
}

func TestGenerateSandboxContainerMetricsSkipsCollectionWhenDisabled(t *testing.T) {
	t.Parallel()

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	fake := &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	}
	rt.SetRuntimeImpl("ctr-1", fake)

	sb := newTestSandbox(t, "sb-1")
	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t, config.SpecMetrics))

	result := ss.GenerateSandboxContainerMetrics(sb, ctr, NewSandboxMetrics(sb))

	if result == nil {
		t.Fatal("GenerateSandboxContainerMetrics returned nil")
	}

	if fake.cgroupStatsCalls != 0 {
		t.Errorf("expected no cgroup stats collection, got %d calls", fake.cgroupStatsCalls)
	}

	if fake.diskStatsCalls != 0 {
		t.Errorf("expected no disk stats collection, got %d calls", fake.diskStatsCalls)
	}
}

func TestGenerateSandboxContainerMetricsCollectsWhenEnabled(t *testing.T) {
	t.Parallel()

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	fake := &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	}
	rt.SetRuntimeImpl("ctr-1", fake)

	sb := newTestSandbox(t, "sb-1")
	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t, config.CPUMetrics, config.DiskMetrics))

	result := ss.GenerateSandboxContainerMetrics(sb, ctr, NewSandboxMetrics(sb))

	if result == nil {
		t.Fatal("GenerateSandboxContainerMetrics returned nil")
	}

	if fake.cgroupStatsCalls != 1 {
		t.Errorf("expected cgroup stats collected once, got %d calls", fake.cgroupStatsCalls)
	}

	if fake.diskStatsCalls != 1 {
		t.Errorf("expected disk stats collected once, got %d calls", fake.diskStatsCalls)
	}
}

func TestUpdateSandboxEmitsLastSeenWhenMetricsDisabled(t *testing.T) {
	t.Parallel()

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t), sb)
	ss.updateSandbox(sb)

	sm := ss.sboxMetrics["sb-1"]
	if sm == nil {
		t.Fatal("expected sandbox metrics entry")
	}

	if len(sm.metric.GetContainerMetrics()) != 1 {
		t.Fatalf("expected 1 container metrics entry, got %d", len(sm.metric.GetContainerMetrics()))
	}

	metrics := sm.metric.GetContainerMetrics()[0].GetMetrics()
	if len(metrics) != 1 {
		t.Fatalf("expected only container_last_seen, got %d metrics", len(metrics))
	}

	if metrics[0].GetName() != "container_last_seen" {
		t.Errorf("expected container_last_seen, got %q", metrics[0].GetName())
	}
}

func TestUpdateSandboxGeneratesMetricsWhenEnabled(t *testing.T) {
	t.Parallel()

	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
		diskStats:   &stats.DiskStats{},
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t, config.CPUMetrics), sb)
	ss.updateSandbox(sb)

	sm := ss.sboxMetrics["sb-1"]
	if sm == nil {
		t.Fatal("expected sandbox metrics entry")
	}

	if len(sm.metric.GetContainerMetrics()) != 1 {
		t.Fatalf("expected 1 container metrics entry, got %d", len(sm.metric.GetContainerMetrics()))
	}
}

// TestContainerMetricsFromContainerStatsNilSafety enforces that each metric's
// declared source in metricDefinitions matches the stats its generator reads.
// For each available metric it supplies the stats arguments exactly as
// GenerateSandboxContainerMetrics would (nil when CgroupStatsEnabled /
// DiskStatsEnabled report the stats are not needed), then generates the metric.
// A generator reading cgroup stats while declaring a non-cgroup source is passed
// a nil cgroupStats and panics, failing this test.
func TestContainerMetricsFromContainerStatsNilSafety(t *testing.T) {
	t.Parallel()

	for _, m := range config.AvailableMetrics {
		t.Run(m, func(t *testing.T) {
			t.Parallel()

			var cgroupStats *stats.CgroupStats
			if CgroupStatsEnabled([]string{m}) {
				cgroupStats = &stats.CgroupStats{}
			}

			var diskStats *stats.DiskStats
			if DiskStatsEnabled([]string{m}) {
				diskStats = &stats.DiskStats{}
			}

			rt := oci.NewTestRuntime()
			rt.SetRuntimeImpl("test-id", &fakeRuntimeImpl{})

			sb := newTestSandbox(t, "sb-1")
			ss := newTestStatsServer(t, rt, testConfigWithMetrics(t, m))

			defer func() {
				if r := recover(); r != nil {
					t.Fatalf(
						"metric %q read stats skipped by the collection gate; its source in metricDefinitions must match the stats it reads: %v",
						m,
						r,
					)
				}
			}()

			if result := ss.containerMetricsFromContainerStats(
				sb,
				newTestContainer(t),
				cgroupStats,
				diskStats,
			); result == nil {
				t.Fatal("expected non-nil container metrics")
			}
		})
	}
}

// A stop holds the container's op lock for its whole grace period, collecting
// the pod network metrics must not wait for it.
func TestGenerateNetworkMetricsDoesNotWaitForContainerOperation(t *testing.T) {
	cfg, err := config.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}

	ctr := newRunningContainer(t, "ctr-1", "test-container")
	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	if err := sb.NetNsJoin("/proc/self/ns/net"); err != nil {
		t.Fatalf("NetNsJoin: %v", err)
	}

	unlock := ctr.LockOp()
	defer unlock()

	ss := newTestStatsServer(t, oci.NewTestRuntime(), cfg)

	done := make(chan struct{})

	go func() {
		// Joining the namespace needs privileges, so the result depends on the
		// user running the test.
		ss.GenerateNetworkMetrics(sb)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("GenerateNetworkMetrics waits for the container operation")
	}
}

// A sandbox removal deletes the sandbox from the state before it drops its
// stats entries. A collection which got the sandbox earlier must not add them
// back afterwards.
func TestUpdateSandboxDoesNotStoreRemovedSandbox(t *testing.T) {
	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), ctr)

	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t))

	if result := ss.updateSandbox(sb); result == nil {
		t.Fatal("updateSandbox returned nil")
	}

	if result := ss.updatePodSandboxMetrics(sb); result == nil {
		t.Fatal("updatePodSandboxMetrics returned nil")
	}

	if _, ok := ss.sboxStats[sb.ID()]; ok {
		t.Error("expected no stats entry for a removed sandbox")
	}

	if _, ok := ss.sboxMetrics[sb.ID()]; ok {
		t.Error("expected no metrics entry for a removed sandbox")
	}
}

// A container removal deletes the container from its sandbox before it drops
// its stats entry, so a collection must not add it back afterwards.
func TestUpdateContainerStatsDoesNotStoreRemovedContainer(t *testing.T) {
	rt := oci.NewTestRuntime()
	ctr := newRunningContainer(t, "ctr-1", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
	})

	sb := newTestSandbox(t, "sb-1")
	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t), sb)

	if result := ss.updateContainerStats(ctr, sb); result == nil {
		t.Fatal("updateContainerStats returned nil")
	}

	if _, ok := ss.ctrStats[ctr.ID()]; ok {
		t.Error("expected no stats entry for a removed container")
	}

	sb.AddContainer(context.Background(), ctr)

	if result := ss.updateContainerStats(ctr, sb); result == nil {
		t.Fatal("updateContainerStats returned nil")
	}

	if _, ok := ss.ctrStats[ctr.ID()]; !ok {
		t.Error("expected a stats entry for a container in its sandbox")
	}
}

// The name of a container is released before its removal, so a new container
// with the same name can be in the sandbox already. The removed container must
// not get its stats entry back because of it.
func TestUpdateContainerStatsDoesNotStoreContainerReplacedByName(t *testing.T) {
	rt := oci.NewTestRuntime()
	removed := newRunningContainer(t, "ctr-1", "test-container")
	replacement := newRunningContainer(t, "ctr-2", "test-container")

	rt.SetRuntimeImpl("ctr-1", &fakeRuntimeImpl{
		cgroupStats: &stats.CgroupStats{SystemNano: time.Now().UnixNano()},
	})

	sb := newTestSandbox(t, "sb-1")
	sb.AddContainer(context.Background(), replacement)

	ss := newTestStatsServer(t, rt, testConfigWithMetrics(t), sb)

	if result := ss.updateContainerStats(removed, sb); result == nil {
		t.Fatal("updateContainerStats returned nil")
	}

	if _, ok := ss.ctrStats[removed.ID()]; ok {
		t.Error("expected no stats entry for a container replaced by name")
	}
}
