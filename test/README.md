# CRIO Integration Tests

Integration tests provide end-to-end testing of CRIO.

Note that integration tests do **not** replace unit tests.

As a rule of thumb, code should be tested thoroughly with unit tests.
Integration tests on the other hand are meant to test a specific feature end
to end.

Integration tests are written in _bash_ using the
[bats](https://github.com/bats-core/bats-core) framework.

## Running integration tests

### Containerized tests

The easiest way to run integration tests is with Podman:

```shell
make integration
```

To run a single test bucket:

```shell
make integration TESTFLAGS="runtimeversion.bats"
```

### On your host

To run the integration tests on your host, you will first need to setup a
development environment plus
[bats](https://github.com/bats-core/bats-core#installing-bats-from-source)
For example:

```shell
cd ~/go/src/github.com
git clone https://github.com/bats-core/bats-core.git
cd bats
./install.sh /usr/local
```

You will also need to install the [CNI](https://github.com/containernetworking/cni)
plugins as the default pod test template runs without host networking.

Check the [CNI plugin installation instructions](/contrib/cni/README.md#cni-plugin-installation-from-source).

Then you can run the tests on your host:

```shell
sudo make localintegration
```

To run a single test bucket:

```shell
make localintegration TESTFLAGS="runtimeversion.bats"
```

Or you can just run them directly using bats

```shell
sudo bats test
```

#### Runtime selection

Tests on the host will run with `runc` as the default runtime.
However you can select other OCI compatible runtimes by setting
the `RUNTIME` environment variable.

For example, to use [crun](https://github.com/containers/crun) instead of `runc`:

```shell
make CONTAINER_DEFAULT_RUNTIME=crun localintegration
```

If you'd like to run the tests with a runtime of a different type, you need to
also specify `$RUNTIME_TYPE`

For example, to use
[kata](https://github.com/kata-containers/kata-containers) with shim v2:

```shell
make CONTAINER_DEFAULT_RUNTIME=containerd-shim-kata-v2 RUNTIME_TYPE=vm localintegration
```

## Running the tests with Kata

`test/kata.bats` tests CRI-O with [Kata Containers](https://github.com/kata-containers/kata-containers),
a runtime that runs every pod inside its own small QEMU virtual machine
(`runtime_type = "vm"`). In CI, the `ci-fedora-integration-kata` Prow job runs
most of the integration suite this way — it skips the files and tests listed
in `kata_skip_files` in
[contrib/test/ci/vars.yml](../contrib/test/ci/vars.yml) — see
[docs/ci.md](../docs/ci.md#cri-conformance-integration-and-kata).

### What the tests need

1. **A Linux machine.** The tests do **not** run on macOS: CRI-O is a
   Linux-only daemon and Kata needs Linux KVM (`/dev/kvm`), which macOS does
   not have. If you work on a Mac, run the tests on a remote Linux VM.

2. **KVM, and nested virtualization if the machine is a VM.** Kata boots a
   QEMU guest VM for every pod. On a physical machine with VT-x or AMD-V that
   just works. On a cloud VM, the VM size must pass the CPU virtualization
   extensions through to the guest:

   | Cloud | What to use                                                                                                                                                                                                                                                                                                         |
   | ----- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
   | Azure | Any `Dv4`/`Ev4`-series or newer Intel size (for example `Dsv5`), or the AMD `Dasv5`/`Easv5` series. Works out of the box, just pick the size.                                                                                                                                                                       |
   | AWS   | An `M7i`/`M8i`, `C7i`/`C8i`, `R7i`/`R8i`, `X8i` or `I7i` instance **with nested virtualization enabled at launch** (`--cpu-options "NestedVirtualization=enabled"`), or any `.metal` instance. See [the EC2 user guide](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/amazon-ec2-nested-virtualization.html). |
   | GCP   | Any Intel VM **created with** `--enable-nested-virtualization` (or booted from an image with the nested virtualization license). See [the Compute Engine docs](https://cloud.google.com/compute/docs/instances/nested-virtualization/enabling).                                                                     |

3. **Kata Containers installed.** The static build is a single tarball:

   ```shell
   curl -LO https://github.com/kata-containers/kata-containers/releases/download/<version>/kata-static-<version>-amd64.tar.zst
   sudo tar -I zstd -xf kata-static-<version>-amd64.tar.zst -C /
   ```

   It unpacks to `/opt/kata`. Use the version CI tests with (`kata_version` in
   [contrib/test/ci/vars.yml](../contrib/test/ci/vars.yml)) to get the same
   behavior as CI.

4. The usual host setup: CRI-O and its test binaries built
   (`make binaries test-binaries`), plus the [bats and CNI
   setup](#on-your-host) described above.

Check that the machine is ready before running the tests:

```shell
grep -cwE 'vmx|svm' /proc/cpuinfo            # > 0; vmx = Intel, svm = AMD
ls -l /dev/kvm                               # must exist
cat /sys/module/kvm_intel/parameters/nested  # Y or 1 inside a VM (Intel)
cat /sys/module/kvm_amd/parameters/nested    # Y or 1 inside a VM (AMD)
```

If `/dev/kvm` is missing inside a cloud VM, the VM size does not support
nested virtualization. Without KVM, QEMU falls back to software emulation and
the tests become too slow to use.

### Run the tests

Run `kata.bats` with the variables below. They tell CRI-O to talk to the kata
shim (`containerd-shim-kata-v2`) as a VM runtime instead of an OCI runtime.
The same variables are set in the
[kata CI job](../contrib/test/ci/vars.yml) (`kata_int_test_env`), which stays
the source of truth if this list changes.

```shell
KATA_CONFIG=/opt/kata/share/defaults/kata-containers/configuration.toml
sudo env \
    PATH="/opt/kata/bin:$PATH" \
    CONTAINER_DEFAULT_RUNTIME=containerd-shim-kata-v2 \
    RUNTIME_TYPE=vm \
    RUNTIME_ROOT=/run/vc \
    RUNTIME_CONFIG_PATH="$KATA_CONFIG" \
    PRIVILEGED_WITHOUT_HOST_DEVICES=true \
    CONTAINER_STORAGE_OPT=overlay.skip_mount_home=true \
    JOBS=1 \
    make localintegration TESTFLAGS="kata.bats"
```

Notes:

- The first test in `kata.bats` is a canary: it fails if the pods did not
  actually run under kata, so a broken setup is caught immediately. It also
  fails if any `containerd-shim-kata-v2` process is already running on the
  host, for example from another CRI-O instance — stop other CRI-O services
  first.
- Every test boots fresh guest VMs (each guest starts at 2 GB of memory), so
  the suite is slower than with crun. CI uses an 8 vCPU VM; 4 vCPU and 16 GB
  of RAM are a workable minimum.
- On Fedora or RHEL, CI disables SELinux for the kata run, because SELinux
  and Kata do not work together yet (see
  [contrib/test/ci/integration.yml](../contrib/test/ci/integration.yml)).

## Writing integration tests

[Helper functions](https://github.com/cri-o/cri-o/blob/main/test/helpers.bash)
are provided in order to facilitate writing tests.

```sh
#!/usr/bin/env bats

# This will load the helpers.
load helpers

# setup is called at the beginning of every test.
function setup() {
}

# teardown is called at the end of every test.
function teardown() {
  cleanup_test
}

@test "crictl runtimeversion" {
  start_crio
  crictl runtimeversion
}
```
