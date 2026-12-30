#!/usr/bin/env bats

load helpers

function setup() {
	setup_test
	newconfig="$TESTDIR/config.json"
	sboxconfig="$TESTDIR/sandbox.json"
	if [[ $RUNTIME_TYPE == vm ]]; then
		skip "not applicable to vm runtime type"
	fi
}

function teardown() {
	local restore_status=0
	if [[ -n "${host_cgroup_options:-}" ]]; then
		mount -o "remount,$host_cgroup_options" /sys/fs/cgroup || restore_status=$?
	fi
	cleanup_test
	return "$restore_status"
}

function configure_monitor_cgroup_for_conmonrs() {
	local MONITOR_CGROUP="$1"
	local NAME=conmonrs
	cat << EOF > "$CRIO_CONFIG_DIR/01-$NAME.conf"
[crio.runtime]
default_runtime = "$NAME"
[crio.runtime.runtimes.$NAME]
runtime_path = "$RUNTIME_BINARY_PATH"
runtime_root = "$RUNTIME_ROOT"
runtime_type = "$RUNTIME_TYPE"
monitor_cgroup = "$MONITOR_CGROUP"
EOF
	unset CONTAINER_DEFAULT_RUNTIME
	unset CONTAINER_RUNTIMES
}

@test "pids limit" {
	if ! grep -qEw ^pids /proc/cgroups; then
		skip "pids cgroup controller is not available"
	fi
	CONTAINER_PIDS_LIMIT=1234 start_crio

	jq '	  .command'='["/bin/sleep", "600"]' \
		"$TESTDATA"/container_config.json > "$TESTDIR"/container_pids_limit.json

	ctr_id=$(crictl run "$TESTDIR"/container_pids_limit.json "$TESTDATA"/sandbox_config.json)

	output=$(crictl exec --sync "$ctr_id" sh -c 'cat /sys/fs/cgroup/pids/pids.max 2>/dev/null || cat /sys/fs/cgroup/pids.max')
	[[ "$output" == "1234" ]]
}

@test "conmon pod cgroup" {
	CONTAINER_CGROUP_MANAGER="systemd" CONTAINER_DROP_INFRA_CTR=false CONTAINER_CONMON_CGROUP="pod" start_crio

	jq '	  .linux.cgroup_parent = "Burstablecriotest123.slice"' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_config_slice.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_config_slice.json)

	output=$(systemctl status "crio-conmon-$pod_id.scope")
	[[ "$output" == *"Burstablecriotest123.slice"* ]]
}

@test "conmon scope has CollectMode set for automatic cleanup on failure" {
	if [ "$CONTAINER_CGROUP_MANAGER" != "systemd" ]; then
		skip "test requires the systemd cgroup manager"
	fi
	systemd_supports_collect_mode=$(systemctl show --property=CollectMode systemd || true)
	if [[ -z "$systemd_supports_collect_mode" ]]; then
		skip "systemd does not support the CollectMode property"
	fi

	CONTAINER_CGROUP_MANAGER="systemd" CONTAINER_DROP_INFRA_CTR=false start_crio

	pod_id=$(crictl runp "$TESTDATA"/sandbox_config.json)

	# CollectMode=inactive-or-failed ensures a crio-conmon-*.scope that ends up
	# failed (e.g. if its conmon is reaped by a crio.service restart before it
	# can be moved into this scope) is garbage collected by systemd instead of
	# persisting in `systemctl --failed` forever.
	output=$(systemctl show "crio-conmon-$pod_id.scope" -p CollectMode)
	[[ "$output" == "CollectMode=inactive-or-failed" ]]
}

@test "conmon custom cgroup" {
	if [[ $RUNTIME_TYPE == pod ]]; then
		skip "not yet supported by conmonrs"
	fi

	CONTAINER_CGROUP_MANAGER="systemd" CONTAINER_DROP_INFRA_CTR=false CONTAINER_CONMON_CGROUP="customcrioconmon.slice" start_crio

	jq '	  .linux.cgroup_parent = "Burstablecriotest123.slice"' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_config_slice.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_config_slice.json)

	output=$(systemctl status "crio-conmon-$pod_id.scope")
	[[ "$output" == *"customcrioconmon.slice"* ]]
}

@test "conmon custom cgroup with no infra container" {
	parent="Burstablecriotest123"
	if [ "$CONTAINER_CGROUP_MANAGER" == "systemd" ]; then
		parent="$parent".slice
	fi
	cgroup_base="/sys/fs/cgroup"
	if ! is_cgroup_v2; then
		cgroup_base="$cgroup_base"/memory
	fi

	CONTAINER_DROP_INFRA_CTR=true start_crio

	jq --arg cg "$parent" '	  .linux.cgroup_parent = $cg' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_config_slice.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_config_slice.json)
	ls "$cgroup_base"/"$parent"/crio-"$pod_id"*

	crictl rmp -fa
	run ! ls "$cgroup_base"/"$parent"/crio-"$pod_id"*
}

@test "conmonrs custom cgroup with no infra container" {
	if [[ $RUNTIME_TYPE != pod ]]; then
		skip "not supported for conmon"
	fi

	setup_crio
	configure_monitor_cgroup_for_conmonrs "customcrioconmon.slice"
	CONTAINER_CGROUP_MANAGER="systemd" CONTAINER_DROP_INFRA_CTR=true start_crio_no_setup

	jq '	  .linux.cgroup_parent = "Burstablecriotest123.slice"' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_config_slice.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_config_slice.json)

	output=$(systemctl status "crio-conmon-$pod_id.scope")
	[[ "$output" == *"customcrioconmon.slice"* ]]
}

@test "ctr with swap should be configured" {
	if ! grep -v Filename < /proc/swaps; then
		skip "swap not enabled"
	fi
	start_crio
	# memsw should be greater than or equal to memory limit
	# 210763776 = 1024*1024*200
	jq '	  .linux.resources.memory_swap_limit_in_bytes = 210763776
	 	|     .linux.resources.memory_limit_in_bytes = 209715200' \
		"$TESTDATA"/container_sleep.json > "$newconfig"

	ctr_id=$(crictl run "$newconfig" "$TESTDATA"/sandbox_config.json)
	set_swap_fields_given_cgroup_version

	if test -r "$CGROUP_MEM_SWAP_FILE"; then
		output=$(crictl exec --sync "$ctr_id" sh -c "cat $CGROUP_MEM_SWAP_FILE")
		[[ "$output" == "210763776" ]]
	fi
}

@test "ctr with swap should fail when swap is lower" {
	if ! grep -v Filename < /proc/swaps; then
		skip "swap not enabled"
	fi
	start_crio
	# memsw should be greater than or equal to memory limit
	# 210763776 = 1024*1024*200
	jq '	  .linux.resources.memory_swap_limit_in_bytes = 209715200
	    |     .linux.resources.memory_limit_in_bytes = 210763776' \
		"$TESTDATA"/container_sleep.json > "$newconfig"

	run ! crictl run "$newconfig" "$TESTDATA"/sandbox_config.json
}

@test "ctr swap only configured if enabled" {
	set_swap_fields_given_cgroup_version
	if test -r "$CGROUP_MEM_SWAP_FILE"; then
		skip "swap cgroup enabled"
	fi
	start_crio
	# memsw should be greater than or equal to memory limit
	# 210763776 = 1024*1024*200
	jq '	  .linux.resources.memory_swap_limit_in_bytes = 210763776
	 	|     .linux.resources.memory_limit_in_bytes = 209715200' \
		"$TESTDATA"/container_sleep.json > "$newconfig"

	ctr_id=$(crictl run "$newconfig" "$TESTDATA"/sandbox_config.json)
	# verify CRI-O did not specify memory swap value
	jq -e .linux.resources.memory.swap "$(runtime list | grep "$ctr_id" | awk '{ print $4 }')/config.json"
}

@test "ctr with swap should succeed when swap is unlimited" {
	if ! grep -v Filename < /proc/swaps; then
		skip "swap not enabled"
	fi
	start_crio
	# memsw should be greater than or equal to memory limit
	# 210763776 = 1024*1024*200
	jq '	  .linux.resources.memory_swap_limit_in_bytes = -1
	    |     .linux.resources.memory_limit_in_bytes = 210763776' \
		"$TESTDATA"/container_sleep.json > "$newconfig"

	ctr_id=$(crictl run "$newconfig" "$TESTDATA"/sandbox_config.json)

	if test -r "$CGROUP_MEM_SWAP_FILE"; then
		output=$(crictl exec --sync "$ctr_id" sh -c "cat $CGROUP_MEM_SWAP_FILE")
		[[ $output -gt 210763776 ]]
	fi
}

@test "cgroupv2 unified support" {
	if ! is_cgroup_v2; then
		skip "node must be configured with cgroupv2 for this test"
	fi
	start_crio

	jq '	  .linux.resources.unified = {"memory.min": "209715200", "memory.high": "210763776"}' \
		"$TESTDATA"/container_sleep.json > "$newconfig"
	ctr_id=$(crictl run "$newconfig" "$TESTDATA"/sandbox_config.json)

	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.min")
	[[ "$output" == *"209715200"* ]]
	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.high")
	[[ "$output" == *"210763776"* ]]
}

@test "cgroupv2 unified update support" {
	if ! is_cgroup_v2; then
		skip "node must be configured with cgroupv2 for this test"
	fi
	start_crio

	jq '	  .linux.resources.unified = {"memory.min": "209715200", "memory.high": "210763776"}' \
		"$TESTDATA"/container_sleep.json > "$newconfig"
	ctr_id=$(crictl run "$newconfig" "$TESTDATA"/sandbox_config.json)

	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.min")
	[[ "$output" == *"209715200"* ]]
	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.high")
	[[ "$output" == *"210763776"* ]]

	# update unified resources via CRI API
	"$UPDATEUNIFIED_BINARY" "$CRIO_SOCKET" "$ctr_id" "memory.min=0" "memory.high=max"

	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.min")
	[[ "$output" == "0" ]]
	output=$(crictl exec --sync "$ctr_id" sh -c "cat /sys/fs/cgroup/memory.high")
	[[ "$output" == *"max"* ]]
}

@test "cpu-quota.crio.io can disable quota" {
	if is_cgroup_v2; then
		skip "node must be configured with cgroupv1 for this test"
	fi
	create_workload_with_allowed_annotation cpu-quota.crio.io

	start_crio

	jq '   .annotations["cpu-quota.crio.io"] = "disable"' \
		"$TESTDATA"/sandbox_config.json > "$sboxconfig"

	jq '   .annotations["cpu-quota.crio.io"] = "disable" |
	       .linux.resources.cpu_shares = 1024 ' \
		"$TESTDATA"/container_sleep.json > "$newconfig"

	ctr_id=$(crictl run "$newconfig" "$sboxconfig")
	set_container_pod_cgroup_root "cpu" "$ctr_id"
	# TODO: add support for cgroupv2 when cpu load balancing is supported there.
	cgroup_file="cpu.cfs_quota_us"
	[[ $(cat "$CTR_CGROUP"/"$cgroup_file") == "-1" ]]
	[[ $(cat "$POD_CGROUP"/"$cgroup_file") == "-1" ]]
	if [[ "$CONTAINER_DEFAULT_RUNTIME" == "crun" ]]; then
		[[ $(cat "$CTR_CGROUP"/container/"$cgroup_file") == "-1" ]]
	fi
}

@test "systemd cgroup manager uses system dbus when running as root with rootless env" {
	if [[ $(id -u) -ne 0 ]]; then
		skip "test requires running as root"
	fi

	# Set _CRIO_ROOTLESS=1 to simulate containerized environment (like in nested containers)
	# where rootless adjustments are needed but system dbus should still be used.
	_CRIO_ROOTLESS=1 CONTAINER_CGROUP_MANAGER="systemd" CONTAINER_DROP_INFRA_CTR=false start_crio

	jq '	  .linux.cgroup_parent = "system.slice"' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_systemd.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_systemd.json)

	output=$(systemctl status "crio-conmon-$pod_id.scope" 2>&1) || true
	[[ "$output" == *"crio-conmon-$pod_id.scope"* ]]

	ctr_id=$(crictl create "$pod_id" "$TESTDATA"/container_sleep.json "$TESTDIR"/sandbox_systemd.json)
	crictl start "$ctr_id"

	output=$(crictl inspect "$ctr_id" | jq -r '.status.state')
	[[ "$output" == "CONTAINER_RUNNING" ]]
}

@test "user namespace containers include UID/GID mappings for cgroup delegation" {
	if test -n "$CONTAINER_UID_MAPPINGS"; then
		skip "userNS already enabled globally"
	fi
	if ! is_cgroup_v2; then
		skip "test requires cgroup v2"
	fi

	start_crio

	# Create a pod with user namespace enabled (hostUsers: false)
	jq '	.linux.security_context.namespace_options.userns_options = {
			"mode": 0,
			"uids": [{
				"host_id": 100000,
				"container_id": 0,
				"length": 65536
			}],
			"gids": [{
				"host_id": 100000,
				"container_id": 0,
				"length": 65536
			}]
		}' "$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_userns.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox_userns.json)

	# Create a container in the user namespace pod
	ctr_id=$(crictl create "$pod_id" "$TESTDATA"/container_sleep.json "$TESTDIR"/sandbox_userns.json)

	# Start the container and verify it can run successfully
	# Without proper UID/GID mappings, systemd containers would fail to create cgroups
	crictl start "$ctr_id"

	output=$(crictl inspect "$ctr_id" | jq -r '.status.state')
	[[ "$output" == "CONTAINER_RUNNING" ]]

	# Get container info including the runtime spec
	container_info=$(crictl inspect --output json "$ctr_id")

	# Verify that BOTH user namespace path AND uidMappings/gidMappings are present
	# in the container's runtime information

	# Check that user namespace has a path (joining the sandbox's userns)
	user_ns_path=$(echo "$container_info" | jq -r '.info.runtimeSpec.linux.namespaces[] | select(.type == "user") | .path')
	[[ -n "$user_ns_path" ]]

	# Check that uidMappings and gidMappings are present in the spec
	# These are required for proper cgroup delegation even when joining an existing userns
	uid_mappings=$(echo "$container_info" | jq -r '.info.runtimeSpec.linux.uidMappings')
	gid_mappings=$(echo "$container_info" | jq -r '.info.runtimeSpec.linux.gidMappings')
	[[ "$uid_mappings" != "null" ]]
	[[ "$gid_mappings" != "null" ]]

	# Verify the mappings contain the expected values
	uid_host_id=$(echo "$container_info" | jq -r '.info.runtimeSpec.linux.uidMappings[0].hostID')
	gid_host_id=$(echo "$container_info" | jq -r '.info.runtimeSpec.linux.gidMappings[0].hostID')
	[[ "$uid_host_id" == "100000" ]]
	[[ "$gid_host_id" == "100000" ]]

	# Verify the container can access its cgroup (regression test for #9705)
	# The container should be able to read its cgroup files
	crictl exec --sync "$ctr_id" cat /proc/self/cgroup
}

# Prepare a test for a non-privileged container in the node cgroup namespace
# (KEP-5714). Must be called after start_crio.
function setup_node_cgroupns() {
	if ! is_cgroup_v2; then
		skip "test requires cgroup v2"
	fi
	if [[ -n "$CONTAINER_UID_MAPPINGS" ]]; then
		skip "cgroup namespace mode NODE cannot be used with user namespaces"
	fi

	# CRI-O rejects CgroupnsOptions for sandboxes, so a sandbox created
	# successfully means that crictl dropped the field as it does not know it.
	jq '	.metadata.name = "cgroupns-probe"
		| .metadata.uid = "cgroupns-probe-uid"
		| .linux.security_context.namespace_options.cgroupns_options = {"mode": 2}' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_cgroupns_probe.json
	if probe_id=$(crictl runp "$TESTDIR"/sandbox_cgroupns_probe.json 2> "$TESTDIR"/probe.err); then
		crictl rmp -f "$probe_id"
		skip "crictl does not support cgroupns_options"
	fi
	grep -q "cgroup namespace options must not be set for sandbox" "$TESTDIR"/probe.err

	# cgroupns_options.mode = NODE
	jq '.linux.security_context.namespace_options.cgroupns_options = {"mode": 2}' \
		"$TESTDATA"/container_sleep.json > "$newconfig"
}

@test "cgroupns NODE: fails with cgroup2-mount-hierarchy-rw annotation" {
	create_workload_with_allowed_annotation "cgroup2-mount-hierarchy-rw.crio.io"
	start_crio
	setup_node_cgroupns

	jq '.annotations."cgroup2-mount-hierarchy-rw.crio.io" = "true"' \
		"$TESTDATA"/sandbox_config.json > "$sboxconfig"
	pod_id=$(crictl runp "$sboxconfig")

	run ! crictl create "$pod_id" "$newconfig" "$sboxconfig"
	[[ "$output" == *"writable cgroup filesystem cannot be used with cgroup namespace mode NODE"* ]]
}

@test "cgroupns NODE: fails with cgroup mount mode READ_WRITE" {
	start_crio
	setup_node_cgroupns

	# cgroup_mount_mode = CGROUP_MOUNT_MODE_READ_WRITE
	jq '.linux.security_context.cgroup_mount_mode = 2' "$newconfig" > "$TESTDIR"/rw.json
	pod_id=$(crictl runp "$TESTDATA"/sandbox_config.json)

	run ! crictl create "$pod_id" "$TESTDIR"/rw.json "$TESTDATA"/sandbox_config.json
	[[ "$output" == *"cgroup mount mode READ_WRITE cannot be used with cgroup namespace mode NODE"* ]]
}

@test "cgroupns NODE: fails for systemd container" {
	start_crio
	setup_node_cgroupns

	# CRI-O mounts the cgroup filesystem writable for systemd on cgroup v2.
	jq '.command = ["/sbin/init"] | del(.args)' "$newconfig" > "$TESTDIR"/systemd.json
	pod_id=$(crictl runp "$TESTDATA"/sandbox_config.json)

	run ! crictl create "$pod_id" "$TESTDIR"/systemd.json "$TESTDATA"/sandbox_config.json
	[[ "$output" == *"writable cgroup filesystem cannot be used with cgroup namespace mode NODE"* ]]
}

@test "cgroupns NODE: shares the host cgroup namespace with read-only cgroupfs" {
	start_crio
	setup_node_cgroupns

	pod_id=$(crictl runp "$TESTDATA"/sandbox_config.json)
	ctr_id=$(crictl create "$pod_id" "$newconfig" "$TESTDATA"/sandbox_config.json)
	crictl start "$ctr_id"

	pid=$(crictl inspect "$ctr_id" | jq -r .info.pid)
	[[ "$(readlink /proc/"$pid"/ns/cgroup)" == "$(readlink /proc/"$CRIO_PID"/ns/cgroup)" ]]

	# shellcheck disable=SC2016
	output=$(crictl exec --sync "$ctr_id" awk '$2 == "/sys/fs/cgroup" { print $4 }' /proc/mounts)
	[[ -n "$output" ]]
	[[ ",$output," == *",ro,"* ]]
}

@test "privileged ctr keeps the host cgroup mount options" {
	if test -n "$CONTAINER_UID_MAPPINGS"; then
		skip "userNS already enabled globally"
	fi
	if ! is_cgroup_v2; then
		skip "test requires cgroup v2"
	fi
	host_cgroup_options=$(findmnt -no FS-OPTIONS /sys/fs/cgroup)
	if [[ "$host_cgroup_options" != *nsdelegate* ]]; then
		skip "host cgroup mount must have nsdelegate for this test"
	fi
	start_crio

	# A privileged container shares the host cgroup namespace. The kernel
	# applies its cgroup mount options to the host superblock.
	jq '	  .linux.security_context.privileged = true' \
		"$TESTDATA"/sandbox_config.json > "$sboxconfig"
	jq '	  .linux.security_context.privileged = true' \
		"$TESTDATA"/container_sleep.json > "$newconfig"
	crictl run "$newconfig" "$sboxconfig"

	output=$(findmnt -no FS-OPTIONS /sys/fs/cgroup)
	if [[ "$output" != "$host_cgroup_options" ]]; then
		echo "host cgroup mount options changed from '$host_cgroup_options' to '$output'"
		return 1
	fi
}
