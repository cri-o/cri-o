#!/usr/bin/env bats

load helpers
load helpers_native

function setup() {
	if [[ $RUNTIME_TYPE == pod ]] || is_selinux_enforcing; then
		skip "native checkpoint requires an OCI runtime and SELinux permissive or disabled"
	fi

	setup_test
	has_criu
}

function teardown() {
	cleanup_test
}

function export_native_checkpoint() {
	CONTAINER_DROP_INFRA_CTR=false CONTAINER_CHECKPOINT_RESTORE_LEVEL=checkpoint_restore prepare_native_crio
	start_crio_no_setup

	CHECKPOINT_SANDBOX="$TESTDIR/checkpoint-sandbox.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$CHECKPOINT_SANDBOX"

	local pod container
	pod=$(crictl runp "$CHECKPOINT_SANDBOX")
	container=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$CHECKPOINT_SANDBOX")
	crictl start "$container"
	crictl exec "$container" /bin/sh -c 'printf "%s" "checkpoint fixture" >/native-checkpoint; rm /etc/issue'

	CHECKPOINT_ARCHIVE="$TESTDIR/checkpoint.tar"
	crictl checkpoint --export="$CHECKPOINT_ARCHIVE" "$container"
	crictl rm -f "$container"
	crictl rmp -f "$pod"
}

function create_native_checkpoint_restore() {
	local input="$1" pod restore_config="$TESTDIR/restore.json"
	jq --arg archive "$input" '.image.image = $archive | .image.user_specified_image = $archive' \
		"$TESTDATA/container_sleep.json" > "$restore_config"
	pod=$(crictl runp "$CHECKPOINT_SANDBOX")
	crictl create "$pod" "$restore_config" "$CHECKPOINT_SANDBOX"
}

function assert_native_checkpoint_restored() {
	local container="$1"
	crictl start "$container"
	crictl inspect "$container" | jq -e '.info.restored == true'
	[[ $(crictl exec "$container" /bin/cat /native-checkpoint) == "checkpoint fixture" ]]
	crictl exec "$container" /bin/sh -c 'test ! -e /etc/issue'
	[[ ! -e "$NATIVE_ROOT/containers/$container/checkpoint-input.tar" ]]
}

@test "native CRI restores archive changes after a daemon restart" {
	export_native_checkpoint
	local container
	container=$(create_native_checkpoint_restore "$CHECKPOINT_ARCHIVE")
	rm -- "$CHECKPOINT_ARCHIVE"

	stop_crio_no_clean ""
	start_crio_no_setup
	assert_native_checkpoint_restored "$container"

	run ! crictl start "$container"
	[[ $(crictl exec "$container" /bin/cat /native-checkpoint) == "checkpoint fixture" ]]
}

@test "native CRI cancels a restore stopped before Start" {
	export_native_checkpoint
	local container
	container=$(create_native_checkpoint_restore "$CHECKPOINT_ARCHIVE")
	crictl stop --timeout 0 "$container"
	[[ ! -e "$NATIVE_ROOT/containers/$container/checkpoint-input.tar" ]]

	stop_crio_no_clean ""
	start_crio_no_setup
	crictl inspect "$container" | jq -e '.status.state == "CONTAINER_EXITED"'
	run ! crictl start "$container"
	crictl rm "$container"
}

@test "native CRI restores a checkpoint imported as an OCI image" {
	export_native_checkpoint

	local repository="registry.example/test/checkpoint"
	local layout="$TESTDIR/checkpoint-layout" blobs="$TESTDIR/checkpoint-layout/blobs/sha256"
	mkdir -p "$blobs"
	printf '%s\n' '{"imageLayoutVersion":"1.0.0"}' > "$layout/oci-layout"

	local layer config manifest layer_size config_size manifest_size
	layer=$(sha256sum "$CHECKPOINT_ARCHIVE" | cut -d ' ' -f 1)
	layer_size=$(wc -c < "$CHECKPOINT_ARCHIVE")
	cp "$CHECKPOINT_ARCHIVE" "$blobs/$layer"
	jq -cn --arg digest "sha256:$layer" '{rootfs:{type:"layers",diff_ids:[$digest]}}' > "$layout/config"
	config=$(sha256sum "$layout/config" | cut -d ' ' -f 1)
	config_size=$(wc -c < "$layout/config")
	mv "$layout/config" "$blobs/$config"
	jq -cn --arg layer "sha256:$layer" --arg config "sha256:$config" \
		--argjson layerSize "$layer_size" --argjson configSize "$config_size" \
		'{
			schemaVersion:2,
			config:{mediaType:"application/vnd.oci.image.config.v1+json",digest:$config,size:$configSize},
			layers:[{mediaType:"application/vnd.oci.image.layer.v1.tar",digest:$layer,size:$layerSize}],
			annotations:{"io.kubernetes.cri-o.annotations.checkpoint.name":"sleeper"}
		}' > "$layout/manifest"
	manifest=$(sha256sum "$layout/manifest" | cut -d ' ' -f 1)
	manifest_size=$(wc -c < "$layout/manifest")
	mv "$layout/manifest" "$blobs/$manifest"
	jq -cn --arg digest "sha256:$manifest" --argjson size "$manifest_size" \
		'{schemaVersion:2,manifests:[{
			mediaType:"application/vnd.oci.image.manifest.v1+json",digest:$digest,size:$size,
			annotations:{"org.opencontainers.image.ref.name":"latest"}
		}]}' > "$layout/index.json"

	stop_crio_no_clean ""
	native_crio image import --repository "$repository" "$layout"
	start_crio_no_setup

	local container
	container=$(create_native_checkpoint_restore "$repository:latest")
	crictl rmi "$repository:latest"
	assert_native_checkpoint_restored "$container"
}
