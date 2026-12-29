# Stats server consolidation: pseudocode

Go-flavoured pseudocode for the [proposal](../statsserver-consolidation.md).
Existing functions keep their current names. New type names are illustrative
and match the [data structures diagram](data-structures.svg). Error handling,
logging and non-Linux paths are elided unless they carry a rule.

- [1. Types](#1-types)
- [2. Lifecycle tokens](#2-lifecycle-tokens)
- [3. Background refresh](#3-background-refresh)
- [4. Stats collection](#4-stats-collection)
- [5. Metrics collection](#5-metrics-collection)
- [6. Runtime stats](#6-runtime-stats)
- [7. Cache writes](#7-cache-writes)
- [8. RPC read paths](#8-rpc-read-paths)
- [9. UsageNanoCores](#9-usagenanocores)

`// R:` marks a rule from the proposal.

## 1. Types

Cache entries are immutable once written. Each `stats` value carries its own
lifecycle token, collection time and the fields that are present.

```go
type StatsServer struct {
    collectionPeriod time.Duration      // 0 = on demand, > 0 = background refresh
    statsRefresh     *refresh           // R: stats and metrics refresh separately (§3)
    metricsRefresh   *refresh
    onDemandLimit    semaphore          // R: bounds on-demand collection (cache misses, period 0)
    readTimeout      time.Duration      // R: every read runs with a deadline
    statsReads       *claimSet          // R: reads still running, held until the read returns. Separate
    storageReads     *claimSet          //    caps: stuck metrics or optional storage reads never block
    metricsReads     *claimSet          //    the stats cgroup read (§6)
    cache            *statsCache
}

type statsCache struct {
    mu          sync.Mutex                         // R: short lock, map operations only, never held across I/O
    tokens      map[string]*lifecycleToken
    sboxStats   map[string]*sandboxStatsEntry
    ctrStats    map[string]*containerStatsEntry    // shared by nested and standalone container stats
    sboxMetrics map[string]*sandboxMetricsEntry
}

type lifecycleToken struct{ id string }            // compared by pointer: one per object lifetime

type stats[V any] struct {
    token         *lifecycleToken
    collectedMono time.Time       // R: monotonic, taken when the read starts: orders writes and failures
    sampledMono   time.Time       // R: monotonic, taken when the runtime returns the counters: intervals
    wallTime      int64           // wall-clock UnixNano, used for CRI timestamps only
    source        statsSource     // cgroup version and library that produced the stats (§6)
    present       fieldSet        // fields the read actually produced: missing stays absent, not 0
    values        V
}

type containerStatsEntry struct {
    current, previous *stats[containerValues]   // current is nil if only a failure is recorded
    failedMono        time.Time   // R: start of a read that failed after current: left out
                                  //    until a newer successful read (zero = not failed)
}
type sandboxStatsEntry   struct{ current, previous *stats[sandboxValues] }   // sandbox-level counters only
type sandboxMetricsEntry struct{ stats *stats[metricValues] }
```

## 2. Lifecycle tokens

A token is created when the object is added and invalidated when it's removed.
A cache write is only accepted while its token is still the valid one.

```go
// Called from AddSandbox / AddContainer. Creating the token here, not lazily on
// the first read, is what stops a late caller from recreating a removed entry.
func (c *statsCache) register(id string) {
    c.mu.Lock(); defer c.mu.Unlock()
    c.tokens[id] = &lifecycleToken{id: id}
}

// Called before any I/O. nil means "already removed: don't collect".
func (c *statsCache) token(id string) *lifecycleToken {
    c.mu.Lock(); defer c.mu.Unlock()
    return c.tokens[id]
}

// Called from RemoveStatsForSandbox / RemoveStatsForContainer. Never waits for collection.
func (c *statsCache) invalidate(id string) {
    c.mu.Lock(); defer c.mu.Unlock()
    delete(c.tokens, id)                                                       // R: invalidate the token
    delete(c.sboxStats, id); delete(c.ctrStats, id); delete(c.sboxMetrics, id)  //    and evict every entry
}
```

## 3. Background refresh

With `collection_period > 0`, stats and metrics each have their own refresh.
Each refresh fans sandboxes out to a bounded pool of workers.

```go
type refresh struct {
    collect     func(context.Context, *sandbox.Sandbox)   // refreshSandboxStats | refreshSandboxMetrics
    workers     semaphore                                   // R: bounded pool of refresh workers
    mu          sync.Mutex
    collecting  map[string]bool                             // sandboxes this refresh is still collecting
    dispatching atomic.Bool                                 // one dispatch loop at a time
}

func (ss *StatsServer) updateLoop(ctx context.Context) {     // ctx is cancelled on Shutdown
    if ss.collectionPeriod == 0 { return }                   // on-demand mode, as today
    tick := time.NewTicker(ss.collectionPeriod)
    for {
        select {
        case <-ctx.Done(): return
        case <-tick.C:
            go ss.statsRefresh.dispatch(ctx, ss.ListSandboxes())     // R: a blocked metrics refresh
            go ss.metricsRefresh.dispatch(ctx, ss.ListSandboxes())   //    never delays stats
        }
    }
}

func (r *refresh) dispatch(ctx context.Context, sboxes []*sandbox.Sandbox) {   // no stateLock held
    if !r.dispatching.CompareAndSwap(false, true) { return }   // previous loop still waiting for workers
    defer r.dispatching.Store(false)
    for _, sb := range sboxes {
        if !r.claim(sb.ID()) { continue }        // still being collected: skip this sandbox only
        if err := r.workers.Acquire(ctx); err != nil {   // acquire before spawning: goroutines stay bounded
            r.release(sb.ID()); return           // shutting down
        }
        go func(sb *sandbox.Sandbox) {
            defer r.workers.Release()
            defer r.release(sb.ID())
            r.collect(ctx, sb)
        }(sb)
    }
}

func (r *refresh) claim(id string) bool {
    r.mu.Lock(); defer r.mu.Unlock()
    if r.collecting[id] { return false }
    r.collecting[id] = true
    return true
}
```

> In-flight work is tracked per sandbox, not per refresh. A slow sandbox holds
> one worker, at most for its reads' deadlines, and never blocks the others'
> collection. The others refresh every `collection_period` only while the
> workers keep up. When they don't, the dispatch loop still running waits for a
> worker and the next tick's dispatch exits, so sandboxes are refreshed late,
> not skipped. Sizing the pool so this stays rare is step 8 of the delivery
> plan.

## 4. Stats collection

One container stats builder serves the sandbox refresh, `ListContainerStats`
cache misses and on-demand mode. Stats never trigger the disk walk or the
process scan.

```go
func (ss *StatsServer) refreshSandboxStats(ctx context.Context, sb *sandbox.Sandbox) {
    tok := ss.cache.token(sb.ID())                 // R: capture the token before collecting
    if tok == nil { return }

    st, err := ss.readSandboxCgroup(ctx, sb)       // CPU, memory, PIDs from the sandbox cgroup
    if err != nil {
        st = emptySandboxStats()                   // R: the sandbox is still returned without
    }                                              //    these fields, keeping its other fields
    if net, err := ss.networkUsage(ctx, sb); err == nil {
        st.values.network = net; st.present.add(Network)
    }
    st.token = tok
    ss.cache.writeSandboxStats(st)

    for _, c := range sb.Containers().List() {
        if c.StateNoLock().Status == oci.ContainerStateStopped { continue }   // as today
        ss.updateContainerStats(ctx, c, sb)        // R: same builder as ListContainerStats
    }
}

// The one container stats builder.
func (ss *StatsServer) updateContainerStats(ctx context.Context, c *oci.Container, sb *sandbox.Sandbox) {
    tok := ss.cache.token(c.ID())
    if tok == nil { return }

    started := monoNow()                           // orders this read against other writes and failures
    st, err := ss.readContainerCgroup(ctx, ss.statsReads, c, sb)   // cgroup CPU and memory, or the VM shim call (§6)
    if err != nil {
        ss.cache.markFailed(tok, started)          // R: only this container is left out
        return                                     //    until its next successful read
    }
    st.collectedMono = started                     // R: the read's start, the order markFailed uses
    if wl, err := readWithDeadline(ctx, ss, ss.storageReads, "wl/"+c.ID(), func(context.Context) (*types.FilesystemUsage, error) {
        return ss.writableLayerForContainer(c)     // storage driver usage, takes no ctx
    }); err == nil {
        st.values.writableLayer = wl; st.present.add(WritableLayer)
    }                                              // a failed optional read leaves the field absent
    st.token = tok
    ss.cache.writeContainerStats(st)               // R: the same entry ListContainerStats reads
}
```

## 5. Metrics collection

Metrics read only what the enabled families (`included_pod_metrics`) need.
Rendering to CRI metrics works on the collected values and does no I/O.

```go
func (ss *StatsServer) refreshSandboxMetrics(ctx context.Context, sb *sandbox.Sandbox) {
    tok := ss.cache.token(sb.ID())
    if tok == nil { return }

    enabled := ss.Config().EnabledPodMetrics()
    st := newStats[metricValues](tok)

    for _, c := range sb.Containers().List() {
        if c.StateNoLock().Status == oci.ContainerStateStopped { continue }
        ctok := ss.cache.token(c.ID())
        if ctok == nil { continue }                // already removed

        if enabled.needsCgroup() {                 // no cgroup read for, e.g., network-only metrics
            if cg, err := ss.readContainerCgroup(ctx, ss.metricsReads, c, sb); err == nil {
                st.values.addCgroup(ctok, cg)      // R: values are keyed by the container's token
            }                                      // a failure only drops this container's cgroup metrics
        }

        if enabled.needsProcessScan() {            // process scan only for families that use it
            if p, err := ss.readProcesses(ctx, c); err == nil { st.values.addProcesses(ctok, p) }
        }
        if enabled.has(config.DiskMetrics) {       // the disk walk only when disk metrics are enabled
            if d, err := ss.readDisk(ctx, c, sb); err == nil { st.values.addDisk(ctok, d) }
        }
    }
    if enabled.has(config.NetworkMetrics) {
        if dev, err := ss.readNetDev(sb); err == nil { st.values.addNetwork(dev) }
    }
    ss.cache.writeSandboxMetrics(st)               // checks only the sandbox token: a container removed
}                                                  // mid-refresh is filtered when rendering (§8)
```

## 6. Runtime stats

Every runtime read goes through `readWithDeadline`, so the caller gets a failed
read at the deadline even when the read ignores `ctx`. The runtime is the only
place that knows which cgroup version and library produced the stats;
everything after it reads normalized values.

```go
func (ss *StatsServer) readContainerCgroup(ctx context.Context, reads *claimSet, c *oci.Container, sb *sandbox.Sandbox) (*stats[containerValues], error) {
    var sampled time.Time                          // only read after the read returned in time
    cg, err := readWithDeadline(ctx, ss, reads, "", func(ctx context.Context) (*stats.CgroupStats, error) {
        // OCI: waits on opLock, then a cgroup read that takes no ctx.
        // VM: must pass ctx to task.Stats (today it passes r.ctx, so this is a required change).
        cg, err := ss.Runtime().ContainerStats(ctx, c, sb.CgroupParent())
        sampled = monoNow()                        // after any opLock wait: the counters' own time
        return cg, err
    })
    if err != nil { return nil, err }              // R: a timed-out read counts as failed;
                                                   //    no key: stats and metrics may read it at once
    st := newStats[containerValues](nil)
    st.values, st.present = normalize(cg)          // uses cg.source, never node.CgroupIsV2()
    st.source = cg.source
    st.sampledMono = sampled
    return st, nil
}

func (ss *StatsServer) readDisk(ctx context.Context, c *oci.Container, sb *sandbox.Sandbox) (*stats.DiskStats, error) {
    return readWithDeadline(ctx, ss, ss.metricsReads, "disk/"+c.ID(), func(context.Context) (*stats.DiskStats, error) {
        return runDiskStats(ss.Runtime(), c, sb)   // DiskStats doesn't check ctx
    })
}

func readWithDeadline[T any](ctx context.Context, ss *StatsServer, reads *claimSet, key string, read func(context.Context) (T, error)) (T, error) {
    var zero T
    if !reads.claim(key) {                         // R: never more than this cap of running reads;
        return zero, errReadInProgress             //    a non-empty key also never runs twice at once
    }
    ctx, cancel := context.WithTimeout(ctx, ss.readTimeout)
    defer cancel()                                 // in the caller: a finished read never races ctx.Done()
    done := make(chan result[T], 1)                // buffered: a late read never blocks on send
    go func() {
        defer reads.release(key)                   // released only when the read really returns
        v, err := read(ctx)
        done <- result[T]{v, err}
    }()
    select {
    case r := <-done: return r.v, r.err
    case <-ctx.Done(): return zero, ctx.Err()      // R: the caller stops waiting at the deadline
    }
}

// Where the stats came from. Set by the runtime: the host cgroup version for
// OCI containers, the payload type of the shim response for VM containers.
type statsSource struct {
    cgroupVersion int       // 1 or 2, of these stats, not of the node
    library       library   // libcontainer fs / fs2, containerd v1 / v2: decides swap semantics
}

// normalize is the single place that maps version-specific keys
// (inactive_file vs total_inactive_file, anon vs total_rss, ...) and each
// library's swap convention onto fields with one meaning. The point fixes
// #10519 (cgroup version) and #10526 (swap) move here.
func normalize(cg *stats.CgroupStats) (containerValues, fieldSet)
```

> The caller returns at the deadline, but a read that ignores `ctx` (the disk
> walk, the OCI cgroup read, a wait on the container's `opLock`) keeps running
> until it returns. Its claim stays held until then, so the cap bounds how many
> such reads can pile up, including across container removals, and the same
> container is never walked twice at once. At the cap, new reads fail at once
> instead of starting. Stats cgroup reads, optional storage reads and metrics
> reads have separate caps, so a stuck disk walk, writable-layer read or metrics
> read never stops the stats cgroup read.

## 7. Cache writes

A write checks, under the cache lock, that the token is still valid and that
the stats are newer than the cached ones. Entries are replaced, never modified.

```go
func (c *statsCache) writeContainerStats(st *stats[containerValues]) bool {
    c.mu.Lock(); defer c.mu.Unlock()                 // no I/O under this lock

    if c.tokens[st.token.id] != st.token {           // R: removed during collection: drop
        return false
    }
    e := c.ctrStats[st.token.id]
    if e != nil && e.current != nil && !newer(st, e.current) {   // R: older stats lose
        return false
    }
    if e != nil && !st.collectedMono.After(e.failedMono) {       // R: and so do stats older than a failure
        return false
    }
    next := &containerStatsEntry{current: st}        // R: immutable: build a new entry
    if e != nil && e.current != nil && e.current.source == st.source {
        next.previous = e.current                    // a new source starts a new UsageNanoCores baseline
    }
    c.ctrStats[st.token.id] = next
    return true
}

func newer(a, b *stats[V]) bool {
    return a.collectedMono.After(b.collectedMono)    // equal times: the cached stats win
}

// A failed read hides the entry without forgetting it: the current stats stay
// as the UsageNanoCores baseline for the next successful read. started is when
// the failed read began, so it's ordered like a write.
func (c *statsCache) markFailed(tok *lifecycleToken, started time.Time) {
    c.mu.Lock(); defer c.mu.Unlock()
    if c.tokens[tok.id] != tok { return }
    e := c.ctrStats[tok.id]
    if e == nil {                                   // R: no stats yet: still record the failure, so an
        e = &containerStatsEntry{}                  //    older read that succeeds later is rejected
    }
    if e.current != nil && !e.current.collectedMono.Before(started) {   // R: a read that began later
        return                                                          //    already succeeded: keep it
    }
    if !started.After(e.failedMono) { return }      // an older failure than the recorded one
    c.ctrStats[tok.id] = &containerStatsEntry{current: e.current, previous: e.previous, failedMono: started}
}

func (c *statsCache) readContainerStats(id string) *containerStatsEntry {
    c.mu.Lock(); defer c.mu.Unlock()
    e := c.ctrStats[id]
    if e == nil || !e.failedMono.IsZero() { return nil }   // R: missing beats stale
    return e
}

// writeSandboxStats and writeSandboxMetrics have the same shape over
// sboxStats / sboxMetrics.
```

## 8. RPC read paths

Responses are built at read time from the cache. Sandbox stats use the
sandbox's current containers, so a removed or failed container drops out
without rewriting the sandbox entry.

```go
func (ss *StatsServer) StatsForContainers(ctx context.Context, ctrs []*oci.Container) []*types.ContainerStats {
    out := []*types.ContainerStats{}
    for _, c := range ctrs {
        sb := ss.GetSandbox(c.Sandbox())
        if sb == nil || c.StateNoLock().Status == oci.ContainerStateStopped { continue }

        e := ss.cache.readContainerStats(c.ID())
        if ss.collectionPeriod == 0 || e == nil {    // on-demand mode, or cache miss
            ss.collectOnDemand(ctx, func() { ss.updateContainerStats(ctx, c, sb) })   // R: onDemandLimit
            e = ss.cache.readContainerStats(c.ID())
        }
        if e == nil { continue }                     // removed or last read failed: left out, as today
        out = append(out, containerCRIStats(e))      // existing conversion, plus UsageNanoCores (§9)
    }
    return out
}

func (ss *StatsServer) StatsForSandboxes(ctx context.Context, sboxes []*sandbox.Sandbox) []*types.PodSandboxStats {
    out := []*types.PodSandboxStats{}
    for _, sb := range sboxes {
        e := ss.cache.readSandboxStats(sb.ID())
        if ss.collectionPeriod == 0 || e == nil {
            ss.collectOnDemand(ctx, func() { ss.refreshSandboxStats(ctx, sb) })
            e = ss.cache.readSandboxStats(sb.ID())
        }
        if e == nil { continue }
        var ctrs []*containerStatsEntry
        for _, c := range sb.Containers().List() {   // R: current containers, at read time
            if c.StateNoLock().Status == oci.ContainerStateStopped { continue }
            ce := ss.cache.readContainerStats(c.ID())
            if ce == nil {                           // added since the last refresh, or failed:
                ss.collectOnDemand(ctx, func() { ss.updateContainerStats(ctx, c, sb) })   // as StatsForContainers
                ce = ss.cache.readContainerStats(c.ID())
            }
            if ce != nil {
                ctrs = append(ctrs, ce)              // a failed container only drops itself
            }
        }
        out = append(out, sandboxCRIStats(e, ctrs))
    }
    return out
}

// MetricsForPodSandboxList has the same shape over sboxMetrics and
// refreshSandboxMetrics, rendering CRI metrics from the cached values. Rendering
// skips container values whose token isn't the container's valid token
// (ss.cache.token(id) != valueToken), so a container removed before or during
// the refresh never appears, even if that refresh wrote after the removal.
```

## 9. UsageNanoCores

Computed from an entry's own current and previous stats, never from another
entry or another path.

```go
func usageNanoCores(e *containerStatsEntry) (uint64, bool) {
    cur, prev := e.current, e.previous
    if prev == nil { return 0, false }                         // first collection: leave the field absent
    if !cur.present.has(CPU) || !prev.present.has(CPU) {       // R: absent counters are not 0
        return 0, false
    }
    elapsed := cur.sampledMono.Sub(prev.sampledMono)           // R: time between the samples, not the reads
    if elapsed <= 0 { return 0, false }                        // R: positive elapsed time only
    if cur.values.cpuUsage < prev.values.cpuUsage {            // counter reset: wait for the next
        return 0, false                                        // collection to rebuild the baseline
    }
    delta := cur.values.cpuUsage - prev.values.cpuUsage
    return uint64(float64(delta) * float64(time.Second) / float64(elapsed)), true   // float64: no overflow
}
```

> Because the sandbox refresh and `ListContainerStats` cache misses both write
> `ctrStats` through the same ordered cache write, nested and standalone
> container stats share one `UsageNanoCores` baseline.
