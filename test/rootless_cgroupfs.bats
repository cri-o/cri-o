#!/usr/bin/env bats

load helpers

function setup() {
	# CRI-O must see UID 0 inside the namespace, mapped to an unprivileged user outside.
	if [[ $EUID -ne 0 ]] || ! awk '$1 == 0 && $2 != 0 { mapped = 1 } END { exit !mapped }' /proc/self/uid_map; then
		skip "requires a rootless user namespace"
	fi
	if ! is_cgroup_v2 || [[ ! -w /sys/fs/cgroup/cgroup.subtree_control ]] ||
		! grep -qw memory /sys/fs/cgroup/cgroup.subtree_control; then
		skip "requires a writable delegated cgroup v2 tree with memory accounting enabled for children"
	fi
	skip_if_vm_runtime
	setup_test
}

function teardown() {
	cleanup_test
	if [[ -n ${pod_cgroup_dir:-} && -d $pod_cgroup_dir ]]; then
		rmdir "$pod_cgroup_dir"
	fi
}

@test "rootless cgroupfs preserves workload placement and reports container stats" {
	_CRIO_ROOTLESS=1 CONTAINER_CGROUP_MANAGER=cgroupfs start_crio

	pod_cgroup_dir=$(mktemp -d /sys/fs/cgroup/crio-test.XXXXXXXX)
	parent=${pod_cgroup_dir#/sys/fs/cgroup}
	jq --arg parent "$parent" '
		.linux.cgroup_parent = $parent |
		.linux.security_context.namespace_options.network = 2 |
		del(.linux.security_context.selinux_options)
	' "$TESTDATA/sandbox_config.json" > "$TESTDIR/pod.json"
	ctr_id=$(crictl run "$TESTDATA/container_sleep.json" "$TESTDIR/pod.json")

	pid=$(crictl inspect "$ctr_id" | jq -er '.info.pid | tonumber | select(. > 0)')
	actual=$(awk -F: '$1 == "0" {print $3}' "/proc/$pid/cgroup")
	expected="$parent/crio-$ctr_id"
	# An OCI runtime may place the process in a child of the container cgroup.
	[[ "$actual" == "$expected" || "$actual" == "$expected/"* ]]

	crictl stats -o json "$ctr_id" | jq -e --arg id "$ctr_id" '
		any(.stats[]; .attributes.id == $id and (.memory.workingSetBytes.value | tonumber) > 0)
	'
}
