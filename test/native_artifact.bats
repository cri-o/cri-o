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
	if [[ -n ${NATIVE_REGISTRY_PID:-} ]]; then
		kill "$NATIVE_REGISTRY_PID" 2> /dev/null || true
		wait "$NATIVE_REGISTRY_PID" 2> /dev/null || true
	fi

	cleanup_test
}

function push_artifact_blob() {
	local repository=$1 file=$2 digest=$3
	local response location
	response=$(curl -fsS -X POST -D - -o /dev/null "http://$repository/blobs/uploads/")
	location=$(awk 'tolower($1) == "location:" { sub(/\r$/, "", $2); print $2 }' <<< "$response")
	[[ -n "$location" ]]
	if [[ "$location" == /* ]]; then
		location="http://${repository%%/*}$location"
	fi
	local separator='?'
	if [[ "$location" == *\?* ]]; then
		separator='&'
	fi

	curl -fsS -X PUT -H 'Content-Type: application/octet-stream' \
		--data-binary "@$file" "${location}${separator}digest=$digest"
}

function push_native_artifact() {
	local repository=$1 tag=$2
	local config_file="$TESTDIR/artifact-config.json" layer_file="$TESTDIR/artifact.txt"
	local manifest_file="$TESTDIR/artifact-manifest.json"
	local manifest_media_type='application/vnd.oci.image.manifest.v1+json'
	printf '{}' > "$config_file"
	printf '%s\n' 'native fixture artifact' > "$layer_file"

	local config_digest layer_digest
	config_digest="sha256:$(sha256sum "$config_file" | cut -d ' ' -f1)"
	layer_digest="sha256:$(sha256sum "$layer_file" | cut -d ' ' -f1)"
	push_artifact_blob "$repository" "$config_file" "$config_digest"
	push_artifact_blob "$repository" "$layer_file" "$layer_digest"
	jq -cn \
		--arg manifest_type "$manifest_media_type" \
		--arg config "$config_digest" --argjson config_size "$(stat -c '%s' "$config_file")" \
		--arg layer "$layer_digest" --argjson layer_size "$(stat -c '%s' "$layer_file")" \
		'{
		  schemaVersion: 2,
		  mediaType: $manifest_type,
		  artifactType: "application/vnd.cri-o.test.artifact.v1",
		  config: {mediaType: "application/vnd.oci.empty.v1+json", digest: $config, size: $config_size},
		  layers: [{
		    mediaType: "text/plain", digest: $layer, size: $layer_size,
		    annotations: {"org.opencontainers.image.title": "artifact.txt"}
		  }]
		}' > "$manifest_file"
	curl -fsS -X PUT -H "Content-Type: $manifest_media_type" \
		--data-binary "@$manifest_file" "http://$repository/manifests/$tag"
}

@test "native CRI publishes, mounts and removes a local OCI artifact" {
	if ! command -v registry > /dev/null; then
		skip "requires Distribution"
	fi

	prepare_native_crio

	local registry_address
	registry_address="127.0.0.1:$(free_port)"
	cat > "$TESTDIR/registry.yml" << EOF
version: 0.1
storage:
  filesystem:
    rootdirectory: $TESTDIR/registry-data
http:
  addr: $registry_address
  relativeurls: true
EOF
	registry serve "$TESTDIR/registry.yml" > "$TESTDIR/registry.log" 2>&1 &
	NATIVE_REGISTRY_PID=$!
	retry 20 0.1 curl -fsS "http://$registry_address/v2/"

	local artifact="$registry_address/test/artifact:latest"
	push_native_artifact "$registry_address/v2/test/artifact" latest
	cat > "$TESTDIR/registries.conf" << EOF
[[registry]]
location = "$registry_address"
insecure = true
EOF
	cat > "$CRIO_CONFIG_DIR/100-native-registry.conf" << EOF
[crio.image]
registries_conf = "$TESTDIR/registries.conf"
registries_conf_dir = "$TESTDIR/no-registry-drop-ins"
EOF
	start_crio_no_setup

	crictl pull "$artifact"
	mv "$TESTDIR/native-policy.json" "$TESTDIR/previous-policy.json"
	crictl pull "$artifact"
	run "$CRIO_BINARY_PATH" status --socket "$CRIO_SOCKET" info
	[[ "$status" == 0 && "$output" == *"policy reload error:"* ]]
	mv "$TESTDIR/previous-policy.json" "$TESTDIR/native-policy.json"

	local details artifact_id
	details=$(crictl inspecti "$artifact")
	jq -e --arg artifact "$artifact" '.status.repoTags | index($artifact) != null' <<< "$details"
	artifact_id=$(jq -er '.status.id' <<< "$details")
	crictl inspecti "$artifact_id" | jq -e --arg id "$artifact_id" '.status.id == $id'
	local layer_digest
	layer_digest=$(jq -er '.layers[0].digest | sub("^sha256:"; "")' "$TESTDIR/artifact-manifest.json")
	chmod 0600 "$NATIVE_IMAGE_ROOT/store/blobs/sha256/$layer_digest"
	"$SECURITYPROFILE_BINARY" -r "unix://$CRIO_SOCKET" list | jq -e '(.profiles // []) | length == 0'

	local sandbox_config="$TESTDIR/native-sandbox.json" container_config="$TESTDIR/native-container.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$sandbox_config"
	jq --arg artifact "$artifact" \
		'.mounts = [{container_path: "/native-artifact", image: {image: $artifact}}]
		 | .linux.security_context.run_as_user = {value: 1000}' \
		"$TESTDATA/container_sleep.json" > "$container_config"
	local pod container
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$container_config" "$sandbox_config")
	crictl start "$container"
	[[ $(crictl exec "$container" /bin/id -u) == 1000 ]]
	[[ $(crictl exec "$container" /bin/cat /native-artifact/artifact.txt) == "native fixture artifact" ]]
	run crictl exec "$container" /bin/sh -c 'printf bad > /native-artifact/artifact.txt'
	[[ "$status" != 0 && "$output" == *"Read-only file system"* ]]

	local exit_status=0
	kill -KILL "$CRIO_PID"
	wait "$CRIO_PID" || exit_status=$?
	unset CRIO_PID
	[[ "$exit_status" == 137 ]]
	start_crio_no_setup

	crictl inspecti "$artifact_id" | jq -e --arg id "$artifact_id" '.status.id == $id'
	[[ $(crictl exec "$container" /bin/cat /native-artifact/artifact.txt) == "native fixture artifact" ]]
	run crictl rmi "$artifact"
	[[ "$status" != 0 ]]

	crictl stop --timeout 0 "$container"
	crictl rm "$container"
	crictl stopp "$pod"
	crictl rmp "$pod"

	crictl rmi "$artifact"
	run crictl inspecti "$artifact"
	[[ "$status" != 0 ]]
	crictl pull "$artifact"
	crictl rmi "$artifact_id"
	run crictl inspecti "$artifact"
	[[ "$status" != 0 ]]
	run crictl inspecti "$artifact_id"
	[[ "$status" != 0 ]]
}
