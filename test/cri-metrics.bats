#!/usr/bin/env bats
# vim: set syntax=sh:

load helpers

function setup() {
	setup_test
}

function teardown() {
	cleanup_test
}

# wait_for_metric polls crictl metricsp until the given metric name appears
function wait_for_metric() {
	local metric_name="$1"
	local timeout=60
	local i

	for i in $(seq 1 $timeout); do
		if crictl metricsp 2> /dev/null | grep -q "$metric_name"; then
			return 0
		fi
		sleep 1
	done

	echo "Timed out waiting for metric: $metric_name" >&2
	crictl metricsp || true
	return 1
}

function metrics_setup() {
	# start sandbox
	POD_ID=$(crictl runp "$TESTDATA/sandbox_config.json")
	# Make sure we get a non-empty metrics response
	crictl metricsp | grep "podSandboxId"

	# set memory.min for container_spec_memory_reservation_limit_bytes
	jq --arg TESTDATA "$TESTDATA" '.mounts = [{
            host_path: $TESTDATA,
            container_path: "/testdata",
          }] | .linux.resources.unified["memory.min"] = "134217728"' \
		"$TESTDATA/container_sleep.json" > "$TESTDIR/container_metrics.json"
	CONTAINER_ID=$(crictl create "$POD_ID" "$TESTDIR/container_metrics.json" "$TESTDATA/sandbox_config.json")
	crictl start "$CONTAINER_ID"

	# assert container metrics are present
	crictl metricsp | grep "container_last_seen"
	# assert metadata is there
	crictl metricsp | grep "$CONTAINER_ID"
}

@test "empty included_pod_metrics returns always-on metrics and doesn't return any not-included metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = []
EOF

	start_crio_no_setup

	alwaysOn=(
		container_last_seen
	)

	for desc in $(crictl metricdescs | jq -r ".descriptors.[].name"); do
		# check if the desc is in alwaysOn
		[[ " ${alwaysOn[*]} " == *" $desc "* ]]
	done
}

@test "container memory metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
    "cpu",
    "hugetlb",
    "memory",
    "oom",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	cmd='for i in {1..10}; do dd if=/dev/zero of=/dev/null bs=10M count=1; done'
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "$cmd"
	# wait a bit for metrics sync - tests are more flaky without this
	sleep 1

	# The metrics endpoint and the cgroup files are sampled at slightly
	# different times, so the memory values can drift by a small amount between
	# the two reads. Allow a 1 KiB tolerance on the memory comparisons instead
	# of requiring an exact match to avoid flaky failures.
	MEMORY_METRIC_TOLERANCE=1024

	# assert container_memory_usage_bytes == cgroup memory.usage_in_bytes(cgroup v1) or memory.current(cgroup v2)
	if is_cgroup_v2; then
		cgroup_memory_usage=$(cat "$CTR_CGROUP"/memory.current)
	else
		cgroup_memory_usage=$(cat "$CTR_CGROUP"/memory.usage_in_bytes)
	fi
	metrics_memory_usage=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_usage_bytes") | .value.value | tonumber')
	usage_diff=$((metrics_memory_usage - cgroup_memory_usage))
	[[ ${usage_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	# assert container_memory_working_set_bytes ==
	#    cgroup memory.usage_in_bytes - cgroup memory.stat:total_inactive_file(cgroup v1) or memory.current - memory.stat:inactive_file(cgroup v2)
	if is_cgroup_v2; then
		cgroup_memory_inactive_file=$(grep -w inactive_file < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
		cgroup_memory_usage=$(cat "$CTR_CGROUP"/memory.current)
	else
		cgroup_memory_inactive_file=$(grep -w total_inactive_file < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
		cgroup_memory_usage=$(cat "$CTR_CGROUP"/memory.usage_in_bytes)
	fi

	metrics_memory_working_set=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_working_set_bytes") | .value.value | tonumber')
	# Mirror the production clamp in computeMemoryMetricValues: usage and
	# inactive_file are read separately, so the raw subtraction can transiently
	# go negative while the exported metric is clamped to zero. Clamp here too
	# so the comparison stays within tolerance.
	if [[ $cgroup_memory_usage -lt $cgroup_memory_inactive_file ]]; then
		cgroup_memory_working_set=0
	else
		cgroup_memory_working_set=$((cgroup_memory_usage - cgroup_memory_inactive_file))
	fi
	working_set_diff=$((metrics_memory_working_set - cgroup_memory_working_set))
	[[ ${working_set_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	# assert container_memory_rss == cgroup memory.stat:total_rss(cgroup v1) or memory.stat:anon(cgroup v2)
	if is_cgroup_v2; then
		# for cgroupv2, rss is memory.stat:anon
		cgroup_memory_rss=$(grep -w anon < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	else
		cgroup_memory_rss=$(grep -w total_rss "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	fi
	metrics_memory_rss=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_rss") | .value.value | tonumber')
	rss_diff=$((metrics_memory_rss - cgroup_memory_rss))
	[[ ${rss_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	cmd="myarray=(); touch /dev/tmpfile; for i in {1..100}; do myarray+=(\"$(date)\"); date >> /dev/tmpfile; done"
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "$cmd"

	# assert container_memory_cache == cgroup memory.stat:cache(cgroup v1) or memory.stat:file(cgroup v2)
	if is_cgroup_v2; then
		cgroup_memory_cache=$(grep -w file < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	else
		cgroup_memory_cache=$(grep -w cache < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	fi
	metrics_memory_cache=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_cache") | .value.value | tonumber')
	cache_diff=$((metrics_memory_cache - cgroup_memory_cache))
	[[ ${cache_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	# assert container_memory_swap == cgroup memory.swap.current(cgroup v2).
	# or for cgroup v1, container_memory_swap == cgroup memory.memsw.usage_in_bytes - cgroup memory.usage_in_bytes
	# (why?) because cgroup v1 reports swap as usage+swap in memory.memsw.usage_in_bytes, while crio reports only the swap value

	# TODO: find a suitable command/script to use to increase the swap value in the cgroup

	# assert  container_memory_mapped_file == cgroup memory.stat:file_mapped (cgroup v2)
	# or cgroup memory.stat:total_mapped_file (cgroup v1 hierarchy)
	# or cgroup memory.stat:mapped_file (cgroup v1)

	# TODO: find a suitable command/script to use to increase the mapped file count in the cgroup
}

@test "container memoryExtra metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "memory",
    "memoryExtra",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	cmd='for i in {1..10}; do dd if=/dev/zero of=/dev/null bs=10M count=1; done'
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "$cmd"
	# wait a bit for metrics sync - tests are more flaky without this
	sleep 1

	# The metrics endpoint and the cgroup files are sampled at slightly
	# different times, so the memory values can drift by a small amount between
	# the two reads. Allow a 1 KiB tolerance on the memory comparisons instead
	# of requiring an exact match to avoid flaky failures.
	MEMORY_METRIC_TOLERANCE=1024

	metrics=$(crictl metricsp)

	# assert container_memory_active_anon_bytes == cgroup memory.stat:active_anon(cgroup v2)
	# or cgroup memory.stat:total_active_anon(cgroup v1 hierarchy)
	if is_cgroup_v2; then
		cgroup_active_anon=$(grep -w active_anon < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
		cgroup_inactive_anon=$(grep -w inactive_anon < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	else
		cgroup_active_anon=$(grep -w total_active_anon < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
		cgroup_inactive_anon=$(grep -w total_inactive_anon < "$CTR_CGROUP"/memory.stat | awk '{print $2}')
	fi

	metrics_active_anon=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_active_anon_bytes") | .value.value | tonumber')
	active_anon_diff=$((metrics_active_anon - cgroup_active_anon))
	[[ ${active_anon_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	# assert container_memory_inactive_anon_bytes == cgroup memory.stat:inactive_anon(cgroup v2)
	# or cgroup memory.stat:total_inactive_anon(cgroup v1 hierarchy)
	metrics_inactive_anon=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_inactive_anon_bytes") | .value.value | tonumber')
	inactive_anon_diff=$((metrics_inactive_anon - cgroup_inactive_anon))
	[[ ${inactive_anon_diff#-} -le $MEMORY_METRIC_TOLERANCE ]]

	# assert the THP metrics are emitted. Their values depend on whether THP is
	# enabled on the host, and cgroup v1 has no THP accounting at all, so only
	# assert the metrics are present rather than checking a specific value.
	for metric in \
		container_memory_anon_thp_bytes \
		container_memory_shmem_thp_bytes \
		container_memory_file_thp_bytes; do
		echo "$metrics" | jq -e ".podMetrics[0].containerMetrics[0].metrics[] | select(.name == \"$metric\")"
	done

	# assert the THP metrics read zero on cgroup v1, which does not account for them
	if ! is_cgroup_v2; then
		for metric in \
			container_memory_anon_thp_bytes \
			container_memory_shmem_thp_bytes \
			container_memory_file_thp_bytes; do
			value=$(echo "$metrics" | jq ".podMetrics[0].containerMetrics[0].metrics[] | select(.name == \"$metric\") | .value.value | tonumber")
			[[ $value == "0" ]]
		done
	fi
}

@test "memoryExtra metrics are excluded when only memory is included" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "memory",
]
EOF
	start_crio_no_setup

	descs=$(crictl metricdescs | jq -r ".descriptors.[].name")

	# assert the cAdvisor equivalent memory metrics are still included
	grep -q "^container_memory_working_set_bytes$" <<< "$descs"
	grep -q "^container_memory_usage_bytes$" <<< "$descs"

	# assert the memoryExtra metrics are not included without the memoryExtra value
	for metric in \
		container_memory_active_anon_bytes \
		container_memory_inactive_anon_bytes \
		container_memory_anon_thp_bytes \
		container_memory_shmem_thp_bytes \
		container_memory_file_thp_bytes; do
		! grep -q "^$metric$" <<< "$descs"
	done
}

@test "container memory cgroupv1-specific metrics" {
	if is_cgroup_v2; then
		skip "skip test for cgroup v2"
	fi

	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
    "cpu",
    "hugetlb",
    "memory",
    "oom",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	# The idea here is to create multiple background processes that should end up consuming kernel memory
	cmd="for i in $(seq 1 1000); do sleep 2 & done; wait;"
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "$cmd"
	# wait a bit for metrics sync - tests are more flaky without this
	sleep 1

	# assert container_memory_kernel_usage_bytes == cgroup memory.kmem.usage_in_bytes
	cgroup_memory_kernel_usage=$(cat "$CTR_CGROUP"/memory.kmem.usage_in_bytes) &&
		metrics_memory_kernel_usage=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_kernel_usage") | .value.value | tonumber')
	[[ $metrics_memory_kernel_usage == "$cgroup_memory_kernel_usage" ]]

	cmd='for i in {1..10}; do dd if=/dev/zero of=/dev/null bs=10M count=1; done'
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "$cmd"

	# assert container_memory_max_usage_bytes == cgroup memory.max_usage_in_bytes
	metrics=$(crictl metricsp) &&
		cgroup_memory_max_usage_bytes=$(cat "$CTR_CGROUP"/memory.max_usage_in_bytes)
	metrics_memory_max_usage_bytes=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_max_usage_bytes") | .value.value | tonumber')
	[[ $metrics_memory_max_usage_bytes == "$cgroup_memory_max_usage_bytes" ]]

	# assert container_memory_failcnt == cgroup memory.failcnt
	metrics=$(crictl metricsp) &&
		cgroup_memory_failcnt=$(cat "$CTR_CGROUP"/memory.failcnt) &&
		metrics_memory_failcnt=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_memory_failcnt") | .value.value | tonumber')
	[[ $metrics_memory_failcnt == "$cgroup_memory_failcnt" ]]
}

@test "container hugetlb metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
	"disk",
    "hugetlb",
    "memory",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	# allocate static huge pages
	old_pages=$(cat /proc/sys/vm/nr_hugepages)
	if [[ $old_pages == "0" ]]; then
		echo 1 | tee /proc/sys/vm/nr_hugepages

		bats::on_failure() {
			echo 0 | tee /proc/sys/vm/nr_hugepages
		}
	fi

	# make use of the huge page in the container
	crictl exec --sync "$CONTAINER_ID" /usr/bin/cp /testdata/usehugetlb.c /
	crictl exec --sync "$CONTAINER_ID" /usr/bin/gcc /usehugetlb.c -o /usr/bin/usehugetlb
	crictl exec --sync "$CONTAINER_ID" /usr/bin/usehugetlb &

	# wait until the huge page is being consumed
	until [[ $(cat "$CTR_CGROUP"/hugetlb.2MB.rsvd.current) == "2097152" ]]; do
		sleep 1
	done

	metrics=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[]')

	# assert container_hugetlb_usage_bytes{pagesize="2MB"} == 2MB
	metrics_hugetlb_usage_2mb=$(echo "$metrics" | jq 'select(.name == "container_hugetlb_usage_bytes" and any(.labelValues[]; . == "2MB")) | .value.value | tonumber')
	[[ $metrics_hugetlb_usage_2mb == "2097152" ]]

	# assert container_hugetlb_max_usage_bytes{pagesize="2MB"} == 0(cgroup v2) or 2MB(cgroup v1)
	# cgroup v2 does not support hugetlb max usage stats
	metrics_hugetlb_max_usage_2mb=$(echo "$metrics" | jq 'select(.name == "container_hugetlb_max_usage_bytes" and any(.labelValues[]; . == "2MB")) | .value.value | tonumber')
	if is_cgroup_v2; then
		cgroup_hugetlb_max_usage_2mb=0
	else
		cgroup_hugetlb_max_usage_2mb=2097152
	fi
	[[ $metrics_hugetlb_max_usage_2mb == "$cgroup_hugetlb_max_usage_2mb" ]]

	# assert container_hugetlb_usage_bytes{pagesize="1GB"} == 0
	metrics_hugetlb_usage_1gb=$(echo "$metrics" | jq 'select(.name == "container_hugetlb_usage_bytes" and any(.labelValues[]; . == "1GB")) | .value.value | tonumber')
	[[ $metrics_hugetlb_usage_1gb == "0" ]]

	# assert container_hugetlb_max_usage_bytes{pagesize="1GB"} == 0
	metrics_hugetlb_max_usage_1gb=$(echo "$metrics" | jq 'select(.name == "container_hugetlb_max_usage_bytes" and any(.labelValues[]; . == "1GB")) | .value.value | tonumber')
	[[ $metrics_hugetlb_max_usage_1gb == "0" ]]

	# cleanup
	if [[ $old_pages == "0" ]]; then
		echo 0 | tee /proc/sys/vm/nr_hugepages
	fi
}

@test "container disk metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
	"disk",
    "memory",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	wait_for_metric "container_fs_usage_bytes"

	metrics=$(crictl metricsp)

	# assert container_fs_usage_bytes is present
	fs_usage=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_usage_bytes") | .value.value | tonumber')
	[[ "$fs_usage" -gt 0 ]]

	# assert container_fs_limit_bytes is present
	fs_limit=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_limit_bytes") | .value.value | tonumber')
	[[ "$fs_limit" -gt 0 ]]

	# assert container_fs_inodes_free is present
	fs_inodes_free=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_inodes_free") | .value.value | tonumber')
	[[ "$fs_inodes_free" -gt 0 ]]

	# assert container_fs_inodes_total is present
	fs_inodes_total=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_inodes_total") | .value.value | tonumber')
	[[ "$fs_inodes_total" -gt 0 ]]

	# Validate that inodes_total >= inodes_free (basic sanity check)
	[[ "$fs_inodes_total" -ge "$fs_inodes_free" ]]

	# Test inode metrics by creating many small files
	# Create 50 small files to consume inodes
	crictl exec --sync "$CONTAINER_ID" mkdir -p /var/lib/mydisktest
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "for i in \$(seq 1 50); do touch /var/lib/mydisktest/inode_test_file_\$i; done"
	crictl exec --sync "$CONTAINER_ID" sync
	# wait a bit for metrics sync - tests are more flaky without this
	sleep 1

	# Poll for inode metrics to be updated
	local timeout=60 # Set a reasonable timeout in seconds
	local new_fs_inodes_free=0
	local found_inode_decrease=false
	for ((i = 0; i < timeout; i++)); do
		new_fs_inodes_free=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_inodes_free") | .value.value | tonumber')
		if [[ "$new_fs_inodes_free" -lt "$fs_inodes_free" ]]; then
			found_inode_decrease=true
			break
		fi
		sleep 1
	done

	if ! $found_inode_decrease; then
		echo "Free inode count did not decrease within $timeout seconds after creating files"
		exit 1
	fi

	# Verify inode metrics consistency after file creation
	new_metrics=$(crictl metricsp)
	new_fs_inodes_total=$(echo "$new_metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_inodes_total") | .value.value | tonumber')
	# Total inodes should remain the same
	[[ "$new_fs_inodes_total" -eq "$fs_inodes_total" ]]
	# Free inodes should be less than before
	[[ "$new_fs_inodes_free" -lt "$fs_inodes_free" ]]
	# Ensure total >= free still holds
	[[ "$new_fs_inodes_total" -ge "$new_fs_inodes_free" ]]

	# Generate disk usage and validate increase
	crictl exec --sync "$CONTAINER_ID" mkdir -p /var/lib/mydisktest
	crictl exec --sync "$CONTAINER_ID" dd if=/dev/zero of=/var/lib/mydisktest/bloatfile bs=1M count=10
	crictl exec --sync "$CONTAINER_ID" sync

	# Allow a 1 KiB tolerance on the disk usage comparison to avoid flaky failures
	# due to filesystem metadata update timing and block allocation granularity.
	DISK_METRIC_TOLERANCE=1024

	# Polling loop for metrics to be updated
	local timeout=60 # Set a reasonable timeout in seconds
	local new_fs_usage=0
	local found_increase=false
	for ((i = 0; i < timeout; i++)); do
		new_fs_usage=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_usage_bytes") | .value.value | tonumber')
		usage_diff=$((new_fs_usage - fs_usage))
		if [[ $usage_diff -gt $DISK_METRIC_TOLERANCE ]]; then
			found_increase=true
			break
		fi
		sleep 1
	done

	if ! $found_increase; then
		echo "Disk usage did not increase within $timeout seconds"
		exit 1
	fi

	stop_crio
}

@test "container disk io metrics" {
	# TODO: Investigate the disk I/O metrics failure on Ubuntu 26.04 and re-enable this test.
	if (
		. /etc/os-release
		[[ "$ID" == ubuntu && "$VERSION_ID" == 26.04 ]]
	); then
		skip "Disk I/O metrics on Ubuntu 26.04 are pending investigation"
	fi
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
	"diskIO",
    "memory",
]
EOF

	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	# Test inode metrics by creating many small files
	# Create 50 small files to consume inodes
	crictl exec --sync "$CONTAINER_ID" mkdir -p /var/lib/mydisktest
	crictl exec --sync "$CONTAINER_ID" /bin/sh -c "for i in \$(seq 1 10); do echo hi >> /var/lib/mydisktest/inode_test_file_\$i; done"
	crictl exec --sync "$CONTAINER_ID" sync

	metrics=$(crictl metricsp)

	fs_reads_bytes=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_reads_bytes_total") | .value.value | tonumber' | sort -n | tail -n 1)
	[[ "$fs_reads_bytes" != "" ]] # reads are difficult if we've just written, the file is cached in memory

	fs_writes_bytes=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_writes_bytes_total") | .value.value | tonumber' | sort -n | tail -n 1)
	[[ "$fs_writes_bytes" -gt 0 ]]

	fs_reads=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_reads_total") | .value.value | tonumber' | sort -n | tail -n 1)
	[[ "$fs_reads" != "" ]] # reads are difficult if we've just written, the file is cached in memory

	fs_writes=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_fs_writes_total") | .value.value | tonumber' | sort -n | tail -n 1)
	[[ "$fs_writes" -gt 0 ]]

	blkio=$(echo "$metrics" | jq '.podMetrics[0].containerMetrics[0].metrics[] | select(.name == "container_blkio_device_usage_total") | .value.value | tonumber' | sort -n | tail -n 1)
	[[ "$blkio" != "" ]]
}

@test "container process metrics" {
	SOFT_ULIMIT=1000
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) CONTAINER_DEFAULT_ULIMITS="nofile=$SOFT_ULIMIT:1025" setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
    "memory",
    "process",
]
EOF
	# TODO: having the crun subcgroup breaks this collection
	# remove this when that is fixed
	unset CONTAINER_RUNTIMES
	sed -i '/privileged_without_host_devices = false/a default_annotations = { "run.oci.systemd.subgroup" = "" }' "$CRIO_CUSTOM_CONFIG"

	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	metrics=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[]')

	metrics_container_processes=$(echo "$metrics" | jq 'select(.name == "container_processes") | .value.value | tonumber')
	[[ $metrics_container_processes == "1" ]]

	metrics_container_threads=$(echo "$metrics" | jq 'select(.name == "container_threads") | .value.value | tonumber')
	[[ $metrics_container_threads == "1" ]]

	metrics_file_descriptors=$(echo "$metrics" | jq 'select(.name == "container_file_descriptors") | .value.value | tonumber')
	[[ "$metrics_file_descriptors" == "3" ]]

	metrics_sockets=$(echo "$metrics" | jq 'select(.name == "container_sockets") | .value.value | tonumber')
	[[ "$metrics_sockets" == "0" ]]

	if is_cgroup_v2; then
		cgroup_threads_max=$(cat "$CTR_CGROUP"/pids.max)
	else
		cgroup_threads_max=$(cat "$CTR_CGROUP"/pids.limit)
	fi

	metrics_threads_max=$(echo "$metrics" | jq 'select(.name == "container_threads_max") | .value.value | tonumber')
	if [[ "$cgroup_threads_max" == "max" ]]; then
		# limit is infinity if value is zero
		[[ "$metrics_threads_max" == "0" ]]
	else
		[[ "$cgroup_threads_max" == "$metrics_threads_max" ]]
	fi

	metrics_ulimits_soft=$(echo "$metrics" | jq 'select(.name == "container_ulimits_soft") | .value.value | tonumber')

	[[ "$metrics_ulimits_soft" == "$SOFT_ULIMIT" ]]
}

@test "container last seen metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
    "memory",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	metrics=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[]')

	metrics_last_seen=$(echo "$metrics" | jq 'select(.name == "container_last_seen") | .value.value | tonumber')
	[[ $metrics_last_seen != "0" ]]
}

@test "container spec metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
    "memory",
    "spec",
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	metrics=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[]')

	metrics_cpu_period=$(echo "$metrics" | jq 'select(.name == "container_spec_cpu_period") | .value.value | tonumber')
	[[ "$metrics_cpu_period" == "10000" ]]
	metrics_cpu_shares=$(echo "$metrics" | jq 'select(.name == "container_spec_cpu_shares") | .value.value | tonumber')
	[[ "$metrics_cpu_shares" == "512" ]]
	metrics_cpu_quota=$(echo "$metrics" | jq 'select(.name == "container_spec_cpu_quota") | .value.value | tonumber')
	[[ "$metrics_cpu_quota" == "20000" ]]
	metrics_memory_limit_bytes=$(echo "$metrics" | jq 'select(.name == "container_spec_memory_limit_bytes") | .value.value | tonumber')
	[[ $metrics_memory_limit_bytes == "268435456" ]]
	metrics_memory_swap_limit_bytes=$(echo "$metrics" | jq 'select(.name == "container_spec_memory_swap_limit_bytes") | .value.value | tonumber')
	[[ "$metrics_memory_swap_limit_bytes" == "268435456" || "$metrics_memory_swap_limit_bytes" == "" ]]
	metrics_start_time=$(echo "$metrics" | jq 'select(.name == "container_start_time_seconds") | .value.value | tonumber')
	[[ "$metrics_start_time" != "0" && "$metrics_start_time" != "" ]]
	if is_cgroup_v2; then
		metrics_memory_reservation_limit_bytes=$(echo "$metrics" | jq 'select(.name == "container_spec_memory_reservation_limit_bytes") | .value.value | tonumber')
		[[ $metrics_memory_reservation_limit_bytes == "134217728" ]]
	fi
}

@test "container pressure metrics" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "pressure"
]
EOF
	start_crio_no_setup
	check_images

	metrics_setup
	set_container_pod_cgroup_root "" "$CONTAINER_ID"

	metrics=$(crictl metricsp | jq '.podMetrics[0].containerMetrics[0].metrics[]')

	# Check if pressure metrics exist and have valid values
	container_pressure_cpu_stalled_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_cpu_stalled_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_cpu_stalled_seconds_total" != "" ]]

	container_pressure_cpu_waiting_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_cpu_waiting_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_cpu_waiting_seconds_total" != "" ]]

	container_pressure_memory_stalled_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_memory_stalled_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_memory_stalled_seconds_total" != "" ]]

	container_pressure_memory_waiting_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_memory_waiting_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_memory_waiting_seconds_total" != "" ]]

	container_pressure_io_stalled_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_io_stalled_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_io_stalled_seconds_total" != "" ]]

	container_pressure_io_waiting_seconds_total=$(echo "$metrics" | jq 'select(.name == "container_pressure_io_waiting_seconds_total") | .value.value | tonumber')
	[[ "$container_pressure_io_waiting_seconds_total" != "" ]]
}

@test "non-hostNetwork pod metrics match interfaces in the pod's network namespace" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
]
EOF
	start_crio_no_setup
	check_images

	# create a non-hostNetwork pod with a container so we can exec into it
	POD_ID=$(crictl runp "$TESTDATA/sandbox_config.json")
	CTR_ID=$(crictl create "$POD_ID" "$TESTDATA/container_sleep.json" "$TESTDATA/sandbox_config.json")
	crictl start "$CTR_ID"

	wait_for_metric "container_network_receive_bytes_total"

	metrics=$(crictl metricsp)

	# metrics must match the pod's own interfaces, not the host's
	pod_metric_ifaces=$(echo "$metrics" | jq -r --arg id "$POD_ID" \
		'[.podMetrics[] | select(.podSandboxId == $id) | .metrics[] | select(.name == "container_network_receive_bytes_total") | .labelValues[-1]] | unique | .[]' | sed '/^$/d' | sort)
	pod_actual_ifaces=$(crictl exec --sync "$CTR_ID" ls /sys/class/net/ | sed '/^$/d' | sort)
	[[ "$pod_metric_ifaces" == "$pod_actual_ifaces" ]]
}

@test "hostNetwork pod metrics exclude pod-owned interfaces" {
	CONTAINER_ENABLE_METRICS="true" CONTAINER_METRICS_PORT=$(free_port) setup_crio
	cat << EOF > "$CRIO_CONFIG"
[crio.stats]
collection_period = 0
included_pod_metrics = [
    "network",
]
EOF
	start_crio_no_setup
	check_images

	# create a non-hostNetwork pod with a container so we can exec into it
	POD_ID=$(crictl runp "$TESTDATA/sandbox_config.json")
	CTR_ID=$(crictl create "$POD_ID" "$TESTDATA/container_sleep.json" "$TESTDATA/sandbox_config.json")
	crictl start "$CTR_ID"

	wait_for_metric "container_network_receive_bytes_total"

	# find the host-side veth peer for the pod's eth0 by reading the
	# iflink index from inside the container and resolving it on the host
	peer_idx=$(crictl exec "$CTR_ID" cat /sys/class/net/eth0/iflink)
	host_veth=$(ip -o link | awk -F'[ :]+' -v idx="$peer_idx" '$1 == idx {print $2}' | sed 's/@.*//')
	[[ -n "$host_veth" ]]

	# create a hostNetwork pod
	jq '.metadata.name = "podsandbox2"
		| .metadata.uid = "redhat-test-crio-2"
		| .linux.security_context.namespace_options.network = 2
		| del(.annotations)
		| del(.hostname)' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox_hostnetwork.json
	HOST_POD_ID=$(crictl runp "$TESTDIR/sandbox_hostnetwork.json")

	metrics=$(crictl metricsp)

	# collect the hostNetwork pod's metric interfaces
	host_pod_metric_ifaces=$(echo "$metrics" | jq -r --arg id "$HOST_POD_ID" \
		'[.podMetrics[] | select(.podSandboxId == $id) | .metrics[] | select(.name == "container_network_receive_bytes_total") | .labelValues[6]] | unique | .[]')

	# the hostNetwork pod must report at least lo
	[[ -n "$host_pod_metric_ifaces" ]]

	# the pod's host-side veth must not appear in hostNetwork metrics
	if echo "$host_pod_metric_ifaces" | grep -qx "$host_veth"; then
		echo "hostNetwork metrics unexpectedly contain pod veth: $host_veth"
		return 1
	fi
}
