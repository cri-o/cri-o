#!/usr/bin/env bats

load helpers
load helpers_native

function setup() {
	if is_selinux_enforcing; then
		skip "native backend proof of concept requires SELinux permissive or disabled"
	fi

	setup_test
}

function teardown() {
	cleanup_test
}

@test "native registry reload retains blocking rules when the main file disappears" {
	prepare_native_crio

	cat > "$CONTAINER_REGISTRIES_CONF" << EOF_CONFIG
[[registry]]
location = "docker.io"
blocked = true
EOF_CONFIG
	start_crio_no_setup

	run ! crictl pull nginx
	[[ "$output" == *"no permitted endpoint for native image registry: docker.io/library/nginx:latest"* ]]
	run ! crictl pull library/nginx
	[[ "$output" == *"no permitted endpoint for native image registry: docker.io/library/nginx:latest"* ]]

	mv "$CONTAINER_REGISTRIES_CONF" "$TESTDIR/previous-registries.conf"
	run ! crictl pull nginx
	[[ "$output" == *"no permitted endpoint for native image registry: docker.io/library/nginx:latest"* ]]

	run "$CRIO_BINARY_PATH" status --socket "$CRIO_SOCKET" info
	[[ "$status" == 0 ]]
	[[ "$output" == *"registry reload error:"* ]]

	mv "$TESTDIR/previous-registries.conf" "$CONTAINER_REGISTRIES_CONF"
	run ! crictl pull nginx
	[[ "$output" == *"no permitted endpoint for native image registry: docker.io/library/nginx:latest"* ]]

	run "$CRIO_BINARY_PATH" status --socket "$CRIO_SOCKET" info
	[[ "$status" == 0 ]]
	[[ "$output" != *"registry reload error:"* ]]

	{
		printf 'unqualified-search-registries = []\n'
		cat "$CONTAINER_REGISTRIES_CONF"
	} > "$TESTDIR/empty-search-registries.conf"
	mv "$TESTDIR/empty-search-registries.conf" "$CONTAINER_REGISTRIES_CONF"

	run ! crictl pull nginx
	[[ "$output" == *"when unqualified-search-registries is explicitly empty"* ]]
	run ! crictl pull docker.io/library/nginx
	[[ "$output" == *"no permitted endpoint for native image registry: docker.io/library/nginx:latest"* ]]
}

@test "native startup warns about and ignores staged legacy settings" {
	prepare_native_crio
	# Exercise the file settings even when the userns shard exports overrides.
	unset CONTAINER_UID_MAPPINGS CONTAINER_GID_MAPPINGS

	cat > "$CRIO_CONFIG_DIR/98-legacy.conf" << EOF_CONFIG
[crio.image]
short_name_mode = "disabled"
[crio.runtime]
uid_mappings = "0:100000:65536"
gid_mappings = "0:100000:65536"
EOF_CONFIG
	start_crio_no_setup
	run grep -F "Settings for the inactive image backend are ignored" "$CRIO_LOG"
	[[ "$status" == 0 ]]
	[[ "$output" == *"crio.image.short_name_mode"* ]]
	[[ "$output" == *"crio.runtime.uid_mappings"* ]]
	[[ "$output" == *"crio.runtime.gid_mappings"* ]]

	local sandbox_config="$TESTDIR/native-sandbox.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$sandbox_config"

	local pod
	pod=$(crictl runp "$sandbox_config")
	crictl stopp "$pod"
	crictl rmp "$pod"
}
