# Proposal: consolidate the stats server

|         |                                                                                                        |
| ------- | ------------------------------------------------------------------------------------------------------ |
| Area    | `internal/lib/statsserver`, `internal/lib/container_server.go`, `internal/oci` (VM runtime)            |
| Status  | Draft for maintainer discussion                                                                        |
| Related | [#10546](https://github.com/cri-o/cri-o/issues/10546); see [Related point fixes](#related-point-fixes) |

## TL;DR

Recent stats server fixes share a few common root causes. This proposal
consolidates the code so each concern has a single owner: one collection
path, one place that interprets runtime stats, one cache, and no lock held
across I/O. The result is easier to change and safer under load. It's
delivered as small, independently reviewable PRs, with existing behavior
preserved and no CRI API or config change.

## Problem

| Flaw                                                                                                                     | Bugs it caused                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| ------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Collection is implemented 3× (sandbox refresh, container stats, pod sandbox metrics), each choosing its reads implicitly | [#10550](https://github.com/cri-o/cri-o/pull/10550) unused rootfs walk · [#10412](https://github.com/cri-o/cri-o/pull/10412) reads for disabled metrics · [#10465](https://github.com/cri-o/cri-o/pull/10465)/[#10426](https://github.com/cri-o/cri-o/pull/10426) standalone container stats frozen at the first collection · [#10206](https://github.com/cri-o/cri-o/pull/10206) nil dereference crash, from error handling that differed per path · [#10204](https://github.com/cri-o/cri-o/pull/10204) network metrics read from the host namespace, while stats read the sandbox's |
| Runtime stats interpreted in several places using the host-global `node.CgroupIsV2()`                                    | [#10519](https://github.com/cri-o/cri-o/pull/10519) wrong guest memory keys · [#10526](https://github.com/cri-o/cri-o/pull/10526) wrong swap on v1 and Kata                                                                                                                                                                                                                                                                                                                                                                                                                            |
| Cache cleanup is ad-hoc deletes across 3 caches (`sboxStats`, `ctrStats`, `sboxMetrics`)                                 | [#10214](https://github.com/cri-o/cri-o/pull/10214) metrics leaked on removal · [#10413](https://github.com/cri-o/cri-o/pull/10413) removed sandbox re-inserted                                                                                                                                                                                                                                                                                                                                                                                                                        |
| One mutex held across I/O                                                                                                | [#10413](https://github.com/cri-o/cri-o/pull/10413) requests blocked for the whole refresh · [#10421](https://github.com/cri-o/cri-o/pull/10421) on-demand timeouts · `RemoveSandbox` waits while holding `stateLock`, stalling `RunPodSandbox` node-wide                                                                                                                                                                                                                                                                                                                              |
| Stats and metrics collected in one sandbox refresh                                                                       | Stats freshness bound to the slowest metric read                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |

Moving I/O outside the lock alone isn't enough: a collection that started
before removal can then recreate the removed cache entry, and overlapping
collections can write to the cache out of order.

![Current collection paths](statsserver-consolidation/current-design.svg)

_Today: three collection paths, all holding the stats server mutex across every read._

## Non-goals

- Changing the CRI API or adding config options.
- Fixing individual metric values. That happens in the
  [related point fixes](#related-point-fixes); this proposal only gives them
  one place to live.
- Changing how data is read (cgroup, disk walk, shim).
- Merging concurrent duplicate cache misses.
- Changing non-Linux behavior.

## Design

![Proposed design](statsserver-consolidation/components.svg)

_Proposed: stats and metrics refresh separately, the runtime normalizes stats once, and every result goes through one cache write._

**One owner per concern:**

- **Collection:** one container stats builder, shared by the sandbox refresh
  and `ListContainerStats`. Each RPC declares the reads it needs. Since the
  sandbox refresh writes the same container cache entry that
  `ListContainerStats` reads, nested and standalone container stats always
  agree.
- **Interpreting runtime stats:** the runtime (`internal/oci`) is the only
  place that knows which cgroup version and library produced the stats.
  Everything after it reads normalized values.
- **Cache:** one cache owns every entry, and entries are immutable once
  written.
  - A **lifecycle token** is created in `AddSandbox` / `AddContainer` and
    invalidated by `RemoveSandbox` / `RemoveContainer`. A write is accepted
    only if its token is still valid and its stats are newer than the cached
    ones.
  - Each entry keeps its previous stats as the `UsageNanoCores` baseline.
  - As today, a failed read or a stopped container only hides what's
    affected: that container, or that sandbox's fields.
- **Locking:** no lock is held across I/O, and removal never waits for
  collection.
- **Refresh:** stats and metrics are refreshed separately. Each refresh fans
  sandboxes out to a bounded pool of workers and skips sandboxes still being
  collected. On-demand collection (cache misses and `collection_period = 0`)
  gets its own concurrency limit, since it's no longer serialized by the
  mutex. Finer limits, such as slots reserved for on-demand collection, are
  deferred until measurements show they're needed.
- **Timeouts:** every read runs with a deadline. A read that times out counts
  as a failed read, so the object is left out of responses.
  - The read runs in its own goroutine, and the caller stops waiting at the
    deadline, whether or not the read honors the context.
  - Some reads don't check for cancellation: the disk walk, the OCI cgroup
    read, and the wait on the container's `opLock`. They keep running after
    the caller gives up. A cap bounds how many reads can be running until they
    return, and a container is never walked twice at once. Stats cgroup reads,
    optional storage reads and metrics reads have separate caps, so a stuck
    optional read never blocks the stats cgroup read.
  - The VM runtime must pass the caller's context to the shim's `Stats` call;
    today it passes the runtime's own context.

![Data structures](statsserver-consolidation/data-structures.svg)

_Each cache entry keeps its current and previous stats. Lifecycle tokens are compared by pointer. Type names are illustrative._

![How the cache is filled](statsserver-consolidation/cache-fill.svg)

_With `collection_period > 0`, the stats refresh also writes container stats, so `ListContainerStats` and nested stats read the same entry._

![Removal during collection](statsserver-consolidation/removal-during-collection.svg)

_A sandbox removed during collection: removal doesn't wait, and the late cache write is rejected._

![Cache write rules](statsserver-consolidation/cache-write-rules.svg)

_The checks every collection result passes before it reaches the cache._

Go-flavoured [pseudocode](statsserver-consolidation/pseudocode.md) for the whole design.

### Success criteria

Checked by tests rather than benchmarks:

- Each runtime read (`ContainerStats`, `DiskStats`, …) has one call site.
- No `node.CgroupIsV2()` call outside the runtime.
- Nested and standalone container stats come from the same function.
- Cache entries are added and removed only by the cache.
- With a collection blocked (fake runtime):
  - removal and reads complete
  - the late result is dropped
  - stats are still written while metrics are stuck

### Notes and constraints

- **Registration.** Every sandbox and container must go through
  `AddSandbox` / `AddContainer`, including on restore. An object that skips
  them gets no stats.
- **Read-only responses.** Responses share sub-messages with cache entries,
  so callers must not modify them.
- **Container stop can still wait on a disk walk.** OCI `DiskStats` holds the
  container's `opLock` during the walk, and stopping takes it. Removing the
  stats server mutex removes the node-wide stall, not this same-container
  dependency.
- **Non-Linux builds** keep their current empty responses.

### User-visible changes

- Standalone container stats refresh every `collection_period` instead of
  staying frozen.
- Stats can be fresher than metrics for the same sandbox.

## Delivery plan

Each step depends on the one before it and is verifiable on its own. Steps 1–4
keep today's behavior under the existing mutex, so **steps 5 and 6 are the
only PRs that change concurrency.**

| #   | Change                                                                                                                                                                                                                                   | Status                                                                                                                 |
| --- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| 1   | One container stats builder                                                                                                                                                                                                              | [#10465](https://github.com/cri-o/cri-o/pull/10465) / [#10426](https://github.com/cri-o/cri-o/pull/10426) (duplicates) |
| 2   | One cache with lifecycle tokens; writes for removed objects and older stats are rejected (behind the existing mutex)                                                                                                                     | —                                                                                                                      |
| 3   | `UsageNanoCores` computed from the entry's own previous stats. Keeps the CPU values fixed by [#10465](https://github.com/cri-o/cri-o/pull/10465) / [#10426](https://github.com/cri-o/cri-o/pull/10426) correct once collections overlap. | —                                                                                                                      |
| 4   | Immutable cache entries; pod sandbox stats built at read time                                                                                                                                                                            | —                                                                                                                      |
| 5   | **I/O outside the lock; removal stops waiting**; concurrency limit for on-demand collection, so nothing runs unbounded once the mutex is gone                                                                                            | overlaps [#10413](https://github.com/cri-o/cri-o/pull/10413)                                                           |
| 6   | Separate stats and metrics refresh                                                                                                                                                                                                       | —                                                                                                                      |
| 7   | Bounded worker pool for the refresh; read deadlines, with separate caps on stats, storage and metrics reads still running                                                                                                                | —                                                                                                                      |
| 8   | Tune limits from measurements (reserved slots, separate worker and on-demand limits for stats and metrics)                                                                                                                               | later                                                                                                                  |

Step 2 must land before step 5: without tokens and ordering, moving I/O out of
the lock brings back the races. Until step 7, each refresh is a single loop:
one before step 6, and one each for stats and metrics after it. So step 5 only
needs the on-demand limit to stay bounded, and step 6 adds at most one more
concurrent collection.

### Related point fixes

These should be merged first. They're small, already in review, fix bugs users
see today, and can be backported, which a refactor can't. The consolidation
then rebases on them, and their tests become regression tests for the steps
above.

| PR                                                                                                             | Fix                                 | Moves into               |
| -------------------------------------------------------------------------------------------------------------- | ----------------------------------- | ------------------------ |
| [#10550](https://github.com/cri-o/cri-o/pull/10550), [#10412](https://github.com/cri-o/cri-o/pull/10412)       | Read only what a request needs      | Per-RPC reads (step 1)   |
| [#10519](https://github.com/cri-o/cri-o/pull/10519), [#10526](https://github.com/cri-o/cri-o/pull/10526) (WIP) | Cgroup version and swap per library | Runtime (`internal/oci`) |

Two exceptions:

- **#10465 / #10426** are step 1 itself. Merge one and close the other.
- **#10413** overlaps step 5. Merging it first fixes the blocked requests
  sooner, and step 2 then generalizes its removal tracking. Agree on this with
  the reviewers before both are reviewed in parallel.

## Test plan

Each step lands with tests that prove its claim. The existing tests must keep
passing unchanged.

| Step | Proven by                                                                                                                                                                                                                                    |
| ---- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 1    | Unit: after a sandbox refresh, nested and standalone stats for the same container are identical                                                                                                                                              |
| 2    | Unit: a cache write after removal is dropped, and older stats don't replace newer ones. A failed read of one container leaves only that container out of the list; a failed sandbox-level read keeps the sandbox and its nested containers.  |
| 3    | Unit: `UsageNanoCores` on duplicate stats, counter resets and source changes                                                                                                                                                                 |
| 4    | Unit (`-race`): encoding a response while the next refresh writes to the cache                                                                                                                                                               |
| 5    | Unit with a blocking fake runtime: removal and reads complete mid-collection. Concurrent on-demand requests never exceed the limit. BATS: `RunPodSandbox` completes while a sandbox with disk metrics enabled is being collected.            |
| 6    | Unit: stats are written while the metrics read is blocked                                                                                                                                                                                    |
| 7    | Unit: a stuck sandbox doesn't stop the other sandboxes from refreshing; goroutines stay bounded; a read past its deadline is treated as failed, and reads that ignore it never exceed their cap; stuck metrics reads don't block stats reads |

Every step also runs:

- **Regression:** the existing statsserver unit tests and the stats and
  metrics BATS tests, with `collection_period` both `0` and `> 0`. Steps 1–4
  claim to keep behavior, so these must pass without changes.
- **Races:** `go test -race` on `internal/lib/statsserver`.
- **e2e:** the critest stats tests.

## Operational impact

- **Enablement and rollback:** no toggle. Each step is its own PR and can be
  reverted on its own. Rolling back a release is a binary downgrade.
- **Upgrade, downgrade, version skew:** no persisted state and no CRI change,
  so it's a binary swap.
- **Monitoring and troubleshooting:** see [Observability](#observability).
- **Scalability:**
  - Reads per `collection_period`: no more than today, and fewer, because
    redundant reads are removed.
  - Concurrency: capped by the refresh workers plus the on-demand collection
    limit.
  - Memory: each cache entry keeps its previous stats too, roughly twice
    today's cache.

## Observability

Candidate metrics the stats server could expose about itself:

- age of the cached stats and metrics
- rejected cache writes, by reason (invalid token, older stats)
- time waiting for a refresh worker or for the on-demand collection limit
- reads that hit their timeout, by source

## Risks

| Risk                                  | Mitigation                                                                                                                 |
| ------------------------------------- | -------------------------------------------------------------------------------------------------------------------------- |
| Regression hidden in a large refactor | Steps 1–4 preserve behavior; each step ships with its own tests                                                            |
| More concurrency, more peak I/O       | Bounded refresh workers and a limit on on-demand collection                                                                |
| A stuck read pins a goroutine         | Read deadlines release the worker; separate caps for stats, storage and metrics reads still running bound what can pile up |

## Drawbacks

- Large refactor of a hot path.
- Overlaps open PRs (#10413, #10426, #10465), and touches the same files as
  #10519 and #10526.
- More moving parts than one loop and one mutex: a cache with lifecycle
  tokens and worker pools. Concurrency bugs are harder to reproduce than a
  lock held too long.

## Open questions

1. Worker count, on-demand collection limit and read timeout: constants or
   config?

## Alternatives

Each of these moves I/O out of the lock but leaves a flaw in place:

- **One shared sample per sandbox:** collect everything stats and metrics
  need in one read, then derive both responses from it. Stats still wait for
  the slowest metric read (the disk walk).
- **Cache with a fixed collection spec:** a cache with its own lock and a
  `getOrCollect` helper, with what to collect decided once at startup. With
  disk metrics enabled, stats also walk the rootfs, and the previous stats
  depend on which collection finishes first.
- **Gate expensive reads, reuse the core read:** the smallest change. It
  still writes results after removal, and building metrics still does disk
  I/O.
- **One collector and mutex per sandbox:** removal detaches the collector
  without waiting. Stats for a sandbox still queue behind its disk walk, and
  creating collectors lazily lets a late caller recreate a removed one.
- **Keep the global mutex, add a timeout:** bounds the stall but doesn't
  remove it, and the work keeps running.

## Implementation history

- 2026-08: #10204 and #10206 merged.
- 2026-10-07 → 2026-11-12: point fixes opened: #10412, #10413, #10421, #10426,
  #10465, #10519, #10526, #10550.
- 2026-11-12: issue #10546 opened.
- 2026-11-26: this proposal.
