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

	if [[ -n ${NATIVE_VFAT_MOUNT:-} ]]; then
		umount "$NATIVE_VFAT_MOUNT"
	fi

	cleanup_test
}

@test "native CRI restores a running workload and reports split storage usage" {
	prepare_native_crio
	start_crio_no_setup

	local sandbox_config="$TESTDIR/native-sandbox.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$sandbox_config"

	local pod container
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config")
	crictl start "$container"
	crictl exec "$container" /bin/sh -c 'printf "%s" "native fixture" > /native-fixture'

	local overlay_path="$NATIVE_ROOT/containers/$container"
	[[ $(cat "$overlay_path/diff/native-fixture") == "native fixture" ]]
	[[ $(curl -fsS --unix-socket "$CRIO_SOCKET" "http://localhost/containers/$container" | jq -r .root) == "$overlay_path/merged" ]]
	crictl stats --output json "$container" | jq -e '.stats[0].writableLayer.usedBytes.value | tonumber > 0'
	crictl stats --output json "$container" | jq -e '.stats[0].writableLayer.inodesUsed.value | tonumber > 0'
	local fsinfo
	fsinfo=$(crictl imagefsinfo --output json)
	jq -e --arg image_path "$NATIVE_IMAGE_ROOT" --arg state_path "$NATIVE_ROOT" \
		'.status.imageFilesystems[0].fsId.mountpoint == $image_path and .status.containerFilesystems[0].fsId.mountpoint == $state_path' \
		<<< "$fsinfo" || {
		printf '%s\n' "$fsinfo"
		return 1
	}

	stop_crio_no_clean ""
	start_crio_no_setup
	[[ $(crictl exec "$container" /bin/cat /native-fixture) == "native fixture" ]]
	[[ ! -e "$TESTDIR/crio" ]]

	crictl stop --timeout 0 "$container"
	crictl rm "$container"
	crictl stopp "$pod"
	crictl rmp "$pod"
}

@test "native CRI retains an unrestored running container under a restored sandbox" {
	if [[ "$RUNTIME_TYPE" == vm ]]; then
		skip "requires a host OCI workload and monitor"
	fi

	prepare_native_crio
	prepare_recording_native_cni
	start_crio_no_setup

	local sandbox_config="$TESTDIR/native-sandbox.json"
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"
	local pod container pid
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config")
	crictl start "$container"
	pid=$(crictl inspect "$container" | jq -er '.info.pid | select(. > 0)')
	"$RUNTIME_BINARY_PATH" --root "$RUNTIME_ROOT" state "$container" | jq -e '.status == "running"'

	local container_dir="$NATIVE_ROOT/containers/$container"
	local pod_dir="$NATIVE_ROOT/containers/$pod" netns
	netns=$(jq -er '.linux.namespaces[] | select(.type == "network") | .path' "$pod_dir/config.json")
	stop_crio_no_clean ""
	mv "$container_dir/config.json" "$TESTDIR/container-spec.json"
	start_crio_no_setup

	crictl inspectp "$pod" | jq -e --arg pod "$pod" '.status.id == $pod'
	retry 20 0.25 grep -F "process $pid is still active" "$CRIO_LOG"
	kill -0 "$pid"
	[[ -d "$container_dir" ]]
	CRICTL_TIMEOUT=2s run ! crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config"
	grep -F "error reserving ctr name" "$CRIO_LOG"

	run ! crictl stopp "$pod"
	[[ "$output" == *"unrestored container $container"*"process $pid is still active"* ]]
	[[ -e "$netns" && -d "$pod_dir" && ! -e "$TESTDIR/completed-del" ]]

	kill -KILL "$pid"
	retry 40 0.25 test ! -e "$container_dir"
	run ! "$RUNTIME_BINARY_PATH" --root "$RUNTIME_ROOT" state "$container"
	[[ ! -e "$CONTAINER_EXITS_DIR/$container" ]]
	local replacement
	replacement=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config")
	[[ "$replacement" != "$container" ]]
	crictl rm "$replacement"
	crictl stopp "$pod"
	crictl rmp "$pod"
}

@test "native CRI pulls from an authenticated local OCI registry" {
	if ! command -v registry > /dev/null || ! command -v skopeo > /dev/null; then
		skip "requires Distribution and skopeo"
	fi

	prepare_native_crio

	local registry_address
	registry_address="127.0.0.1:$(free_port)"
	local auth="native-ci:native-ci-password"
	local cred_file="$TESTDIR/registry-htpasswd"
	# shellcheck disable=SC2016
	printf '%s\n' 'native-ci:$2a$10$nK2UrqOiUYmodGvM2HEhiOxYN6H6Z.UV8FbkjvAcOflxTQW2YSLhq' > "$cred_file"
	cat > "$TESTDIR/registry.yml" << EOF
version: 0.1
log:
  formatter: json
storage:
  filesystem:
    rootdirectory: $TESTDIR/registry-data
http:
  addr: $registry_address
  relativeurls: true
auth:
  htpasswd:
    realm: CRI-O native integration tests
    path: $cred_file
EOF
	registry serve "$TESTDIR/registry.yml" > "$TESTDIR/registry.log" 2>&1 &
	NATIVE_REGISTRY_PID=$!
	retry 20 0.1 curl -fsS -u "$auth" "http://$registry_address/v2/"

	local remote_image="$registry_address/test/image:latest"
	local layout="$TESTDIR/pause" tag
	if [[ -n ${PULL_IN_A_CGROUP:-} ]]; then
		layout="$TESTDIR/workload"
	fi
	tag=$(jq -er '.manifests[0].annotations["org.opencontainers.image.ref.name"]' "$layout/index.json")
	skopeo copy --dest-tls-verify=false --dest-creds "$auth" \
		"oci:$layout:$tag" "docker://$remote_image"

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

	if [[ -n ${PULL_IN_A_CGROUP:-} ]]; then
		crictl rmi "quay.io/crio/fedora-crio-ci:latest"
	fi

	run crictl pull "$remote_image"
	[[ "$status" != 0 ]]
	crictl pull --creds "$auth" "$remote_image"

	if [[ -n ${PULL_IN_A_CGROUP:-} ]]; then
		local blob_reads before
		blob_reads='[split("\n")[] | fromjson? | objects | select(."http.request.method" == "GET" and ((."http.request.uri" // "") | contains("/blobs/")))] | length'
		before=$(jq -Rs "$blob_reads" "$TESTDIR/registry.log")
		((before > 1))
		crictl pull --creds "$auth" "$remote_image"
		[[ $(jq -Rs "$blob_reads" "$TESTDIR/registry.log") == "$before" ]]
	fi

	crictl inspecti "$remote_image" | jq -e --arg image "$remote_image" '.status.repoTags | index($image) != null'
	crictl rmi "$remote_image"
	run crictl inspecti "$remote_image"
	[[ "$status" != 0 ]]
	[[ ! -e "$TESTDIR/crio" ]]
}

function sign_native_workload() {
	local repository="$1"
	local layout="$TESTDIR/workload" manifest_digest payload_digest attachment_digest
	manifest_digest=$(jq -er '.manifests[0].digest' "$layout/index.json")

	openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$TESTDIR/signing.key"
	openssl pkey -in "$TESTDIR/signing.key" -pubout -out "$TESTDIR/signing.pub"
	jq -cn --arg ref "$repository:latest" --arg digest "$manifest_digest" \
		'{critical:{type:"cosign container image signature",identity:{"docker-reference":$ref},image:{"docker-manifest-digest":$digest}},optional:null}' \
		> "$TESTDIR/payload"
	local signature
	signature=$(openssl dgst -sha256 -sign "$TESTDIR/signing.key" "$TESTDIR/payload" | openssl base64 -A)
	payload_digest=$(sha256sum "$TESTDIR/payload" | cut -d ' ' -f 1)
	cp "$TESTDIR/payload" "$layout/blobs/sha256/$payload_digest"

	jq -cn --arg sig "$signature" --arg digest "sha256:$payload_digest" \
		--argjson size "$(stat -c %s "$TESTDIR/payload")" \
		'{schemaVersion:2,mediaType:"application/vnd.oci.image.manifest.v1+json",
		    layers:[{mediaType:"application/vnd.dev.cosign.simplesigning.v1+json",digest:$digest,size:$size,
		            annotations:{"dev.cosignproject.cosign/signature":$sig}}]}' > "$TESTDIR/attachment"
	attachment_digest=$(sha256sum "$TESTDIR/attachment" | cut -d ' ' -f 1)
	cp "$TESTDIR/attachment" "$layout/blobs/sha256/$attachment_digest"
	local subject_tag
	subject_tag=$(tr : - <<< "$manifest_digest")
	jq --arg digest "sha256:$attachment_digest" --arg tag "$subject_tag.sig" \
		--argjson size "$(stat -c %s "$TESTDIR/attachment")" \
		'.manifests += [{mediaType:"application/vnd.oci.image.manifest.v1+json",digest:$digest,size:$size,
		               annotations:{"org.opencontainers.image.ref.name":$tag}}]' \
		"$layout/index.json" > "$TESTDIR/layout-index"
	mv "$TESTDIR/layout-index" "$layout/index.json"
	native_crio image import --backend native --repository "$repository" "$layout"

	jq -cn --arg repository "$repository" --arg key "$TESTDIR/signing.pub" \
		'{default:[{type:"insecureAcceptAnything"}],transports:{docker:{($repository):[{type:"sigstoreSigned",keyPath:$key}]}}}' \
		> "$TESTDIR/native-policy.json"
	SIGNED_WORKLOAD_DIGEST="$manifest_digest"
}

function prepare_recording_native_cni() {
	local network="native-ci-${TESTDIR##*/}"
	cat > "$CRIO_CONFIG_DIR/98-native-cni.conf" << EOF
[crio.network]
cni_default_network = "$network"
EOF
	cat > "$CRIO_CNI_CONFIG/00-native-ci.conf" << EOF
{"cniVersion":"0.3.1","name":"$network","type":"native-ci","testDir":"$TESTDIR"}
EOF
	cat > "$CRIO_CNI_PLUGIN/native-ci" << 'EOF'
#!/usr/bin/env bash
set -eu
config=$(cat)
case "$CNI_COMMAND" in
    ADD) printf '%s\n' '{"cniVersion":"0.3.1"}' ;;
    DEL)
        directory=$(jq -er .testDir <<< "$config")
        if [[ -f "$directory/fail-del" ]]; then
            printf '%s\n' '{"cniVersion":"0.3.1","code":100,"msg":"test CNI DEL failure"}'
            exit 1
        fi
        printf '%s\n' "$CNI_CONTAINERID" >> "$directory/completed-del"
        ;;
    VERSION) printf '%s\n' '{"cniVersion":"0.3.1","supportedVersions":["0.3.1"]}' ;;
esac
EOF
	chmod 0755 "$CRIO_CNI_PLUGIN/native-ci"
}

function stop_fixture_pod_monitor() {
	if [[ "$RUNTIME_TYPE" == pod ]]; then
		local pid started
		read -r pid started < <(jq -er '.containerMonitorProcess | [(.pid | select(. > 0)), .startTime] | @tsv' "$1")
		# conmon-rs stays up for the pod, even after its last workload stops.
		if [[ $(ps -p "$pid" -o stat=) != Z* && $(awk '{ print $22 }' "/proc/$pid/stat" 2> /dev/null) == "$started" ]]; then
			kill -TERM "$pid"
		fi
		# shellcheck disable=SC2016
		retry 20 0.25 bash -c '[[ ! -e "/proc/$1/stat" || $(ps -p "$1" -o stat=) == Z* ]]' _ "$pid"
	fi
}

@test "native CRI preserves unrestored sandboxes until workloads stop and CNI DEL succeeds" {
	prepare_native_crio
	prepare_recording_native_cni
	start_crio_no_setup

	local sandbox_config="$TESTDIR/native-sandbox.json"
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"
	local pod container
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config")
	crictl start "$container"

	local pod_dir="$NATIVE_ROOT/containers/$pod" container_dir="$NATIVE_ROOT/containers/$container"
	local netns
	netns=$(jq -er '.linux.namespaces[] | select(.type == "network") | .path' "$pod_dir/config.json")
	stop_crio_no_clean ""
	mv "$pod_dir/config.json" "$TESTDIR/pod-spec.json"

	start_crio_no_setup
	retry 20 0.25 grep -F 'is still active' "$CRIO_LOG"
	[[ -d "$pod_dir" && -d "$container_dir" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]

	stop_crio_no_clean ""
	cp "$TESTDIR/pod-spec.json" "$pod_dir/config.json"
	start_crio_no_setup
	crictl stop --timeout 0 "$container"
	stop_crio_no_clean ""
	stop_fixture_pod_monitor "$container_dir/state.json"

	printf '{' > "$pod_dir/config.json"
	touch "$TESTDIR/fail-del"
	start_crio_no_setup
	retry 20 0.25 grep -F 'test CNI DEL failure' "$CRIO_LOG"
	[[ -d "$pod_dir" && -d "$container_dir" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]

	rm "$TESTDIR/fail-del"
	retry 20 0.25 grep -Fx "$pod" "$TESTDIR/completed-del"
	retry 20 0.25 test ! -e "$pod_dir"
	[[ ! -e "$container_dir" && ! -e "$netns" ]]
}

@test "removing the native drop-in tears down the previous custom store" {
	prepare_native_crio
	prepare_recording_native_cni

	cat > "$CRIO_CONFIG_DIR/97-infra.conf" << EOF
[crio.runtime]
drop_infra_ctr = false
EOF
	start_crio_no_setup

	local sandbox_config="$TESTDIR/native-sandbox.json"
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"

	local pod pid
	pod=$(crictl runp "$sandbox_config")
	pid=$(crictl inspectp "$pod" | jq -er '.info.pid | select(. > 0)')
	kill -0 "$pid"
	[[ -d "$NATIVE_ROOT/containers/$pod" ]]
	stop_crio_no_clean ""

	rm "$CRIO_CONFIG_DIR/99-native.conf"
	start_crio_no_setup

	grep -Fx "$pod" "$TESTDIR/completed-del"
	[[ ! -e "$NATIVE_ROOT/containers/$pod" ]]
	[[ ! -e "/proc/$pid" ]]
	[[ $(crictl pods -o json | jq '.items | length') == 0 ]]
}

@test "native backend switch retries CNI cleanup and can roll back" {
	prepare_native_crio
	unset CONTAINERS_STORAGE_CONF

	local native_config="$CRIO_CONFIG_DIR/99-native.conf"
	local registries="$TESTDIR/migration-registries.conf"
	local workload_repository="quay.io/crio/fedora-crio-ci"
	printf 'unqualified-search-registries = []\n[[registry]]\nlocation = "%s"\nblocked = true\n' \
		"$workload_repository" > "$registries"
	export CONTAINER_REGISTRIES_CONF="$registries"
	export CONTAINER_REGISTRIES_CONF_DIR="$TESTDIR/no-registry-drop-ins"

	cat > "$CRIO_CONFIG_DIR/100-native-migration.conf" << EOF
[crio.image]
registries_conf = "$registries"
registries_conf_dir = "$TESTDIR/no-registry-drop-ins"
[crio.runtime]
drop_infra_ctr = false
EOF
	prepare_recording_native_cni

	local pause_image
	pause_image=$(awk -F '"' '/^pause_image = / {print $2; exit}' "$CRIO_CONFIG")
	setup_img "$pause_image"
	local podman_container=""
	local -a podman=(podman --root "$TESTDIR/crio" --runroot "$TESTDIR/crio-run" --storage-driver overlay)
	if command -v podman > /dev/null; then
		podman_container=$("${podman[@]}" create --network none --pull never "$pause_image")
	fi

	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	native_crio check --backend native
	start_crio_no_setup

	local sandbox_config="$TESTDIR/migration-sandbox.json"
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"
	local legacy_pod legacy_pid
	legacy_pod=$(crictl runp "$sandbox_config")
	legacy_pid=$(crictl inspectp "$legacy_pod" | jq -er '.info.pid | select(. > 0)')

	local native_workload_ref=""
	if command -v openssl > /dev/null; then
		sign_native_workload "$workload_repository"
		native_workload_ref="$workload_repository@$SIGNED_WORKLOAD_DIGEST"
	fi

	stop_crio_no_clean ""

	# Reproduce an upgrade from a release that never wrote a backend
	# record. The legacy sandbox lives in containers/storage's volatile
	# records after the old daemon exits.
	local volatile_records="$TESTDIR/crio/overlay-containers/volatile-containers.json"
	jq -e --arg id "$legacy_pod" 'any(.[]; .id == $id)' "$volatile_records"
	rm "$NATIVE_ROOT/backend"

	sed -i 's/image_backend = "legacy"/image_backend = "native"/' "$native_config"

	local unavailable_store="$CRIO_CONFIG_DIR/97-unavailable-store.conf"
	cat > "$unavailable_store" << EOF
[crio.store]
additional_stores = ["$TESTDIR/missing-images"]
EOF
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"open target native storage before teardown"* ]]
	[[ "$output" == *"resolve additional image store"* ]]
	kill -0 "$legacy_pid"
	jq -e --arg id "$legacy_pod" 'any(.[]; .id == $id)' "$volatile_records"
	[[ ! -e "$TESTDIR/completed-del" && ! -e "$NATIVE_ROOT/backend" ]]
	rm "$unavailable_store"

	touch "$TESTDIR/fail-del"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"test CNI DEL failure"* ]]
	[[ ! -e "$NATIVE_ROOT/backend" ]]
	rm "$TESTDIR/fail-del"

	start_crio_no_setup
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == native ]]
	grep -Fx "$legacy_pod" "$TESTDIR/completed-del"
	local native_pod
	native_pod=$(crictl runp "$sandbox_config")
	if [[ -n "$native_workload_ref" ]]; then
		local container_config="$TESTDIR/migration-container.json" container
		jq --arg ref "$native_workload_ref" \
			'.image.image = $ref | .image.user_specified_image = $ref' \
			"$TESTDATA/container_sleep.json" > "$container_config"
		container=$(crictl create "$native_pod" "$container_config" "$sandbox_config")
		crictl start "$container"
		[[ $(crictl exec "$container" /bin/echo signed-offline) == signed-offline ]]
	fi
	stop_crio_no_clean ""

	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	start_crio_no_setup
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == legacy ]]
	grep -Fx "$native_pod" "$TESTDIR/completed-del"
	[[ $(crictl pods -o json | jq '.items | length') == 0 ]]
	if [[ -n "$podman_container" ]]; then
		"${podman[@]}" container exists "$podman_container"
		"${podman[@]}" rm "$podman_container"
	fi
}

@test "native backend switch cleans unrestored legacy sandboxes only after processes and CNI stop" {
	prepare_native_crio
	prepare_recording_native_cni

	local native_config="$CRIO_CONFIG_DIR/99-native.conf"
	local sandbox_config="$TESTDIR/legacy-sandbox.json"
	local pause_image
	pause_image=$(awk -F '"' '/^pause_image = / {print $2; exit}' "$CRIO_CONFIG")
	setup_img "$pause_image"
	setup_img quay.io/crio/fedora-crio-ci:latest
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"

	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	start_crio_no_setup

	local pod container
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$sandbox_config")
	crictl start "$container"

	local graph="$TESTDIR/crio/overlay-containers"
	local pod_spec="$graph/$pod/userdata/config.json"
	local pod_state="$TESTDIR/crio-run/overlay-containers/$pod/userdata/state.json"
	if [[ -e "$graph/$pod/userdata/state.json" ]]; then
		pod_state="$graph/$pod/userdata/state.json"
	fi
	local container_spec="$graph/$container/userdata/config.json" netns pid
	netns=$(jq -er '.linux.namespaces[] | select(.type == "network") | .path' "$pod_spec")
	pid=$(crictl inspect "$container" | jq -er '.info.pid | select(. > 0)')
	stop_crio_no_clean ""
	sed -i 's/image_backend = "legacy"/image_backend = "native"/' "$native_config"

	# A valid OCI spec with missing runtime state reaches a partial sandbox restore.
	mv "$pod_state" "$TESTDIR/legacy-pod-state.json"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"error reading sandbox state from disk"* && "$output" == *"is still active"* ]]
	kill -0 "$pid"
	[[ -d "$graph/$pod" && -d "$graph/$container" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]
	mv "$TESTDIR/legacy-pod-state.json" "$pod_state"

	# A failed workload restore is guarded even when the sandbox itself restored.
	cp "$container_spec" "$TESTDIR/legacy-container-spec.json"
	printf '{' > "$container_spec"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"check unrestored container $container"* && "$output" == *"is still active"* ]]
	kill -0 "$pid"
	[[ -d "$graph/$pod" && -d "$graph/$container" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]
	mv "$TESTDIR/legacy-container-spec.json" "$container_spec"

	mv "$pod_spec" "$TESTDIR/legacy-pod-spec.json"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"is still active"* ]]
	[[ -d "$graph/$pod" && -d "$graph/$container" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == legacy ]]

	cp "$TESTDIR/legacy-pod-spec.json" "$pod_spec"
	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	start_crio_no_setup
	[[ $(crictl exec "$container" /bin/echo running) == running ]]
	crictl stop --timeout 0 "$container"
	stop_crio_no_clean ""
	stop_fixture_pod_monitor "$(dirname "$container_spec")/state.json"

	rm "$pod_spec"
	touch "$TESTDIR/fail-del"
	sed -i 's/image_backend = "legacy"/image_backend = "native"/' "$native_config"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"test CNI DEL failure"* ]]
	[[ -d "$graph/$pod" && -d "$graph/$container" && -e "$netns" ]]
	[[ ! -e "$TESTDIR/completed-del" ]]
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == legacy ]]

	rm "$TESTDIR/fail-del"
	start_crio_no_setup
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == native ]]
	grep -Fx "$pod" "$TESTDIR/completed-del"
	[[ ! -e "$graph/$pod" && ! -e "$graph/$container" && ! -e "$netns" ]]
}

@test "native backend preflights a drained legacy node without a backend record" {
	prepare_native_crio

	cat >> "$CONTAINERS_STORAGE_CONF" << EOF
[storage.options]
size = "32G"
EOF

	[[ ! -e "$NATIVE_ROOT/backend" ]]
	[[ ! -e "$TESTDIR/crio" ]]
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"preflight before switching image backend"* ]]
	[[ "$output" == *"legacy storage quota size is unsupported by native storage"* ]]
	[[ ! -e "$NATIVE_ROOT/backend" ]]
	[[ ! -e "$TESTDIR/crio" ]]
}

@test "native backend preflight rejects an unusable writable overlay and preserves the legacy sandbox" {
	if ! command -v mkfs.vfat > /dev/null; then
		skip "requires mkfs.vfat"
	fi

	prepare_native_crio
	prepare_recording_native_cni
	cat > "$CRIO_CONFIG_DIR/100-native-infra.conf" << EOF
[crio.runtime]
drop_infra_ctr = false
EOF

	local native_config="$CRIO_CONFIG_DIR/99-native.conf"
	local sandbox_config="$TESTDIR/legacy-sandbox.json"
	local pause_image
	pause_image=$(awk -F '"' '/^pause_image = / {print $2; exit}' "$CRIO_CONFIG")
	setup_img "$pause_image"
	jq 'del(.linux.security_context.selinux_options)' "$TESTDATA/sandbox_config.json" > "$sandbox_config"

	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	start_crio_no_setup

	local pod pid
	pod=$(crictl runp "$sandbox_config")
	pid=$(crictl inspectp "$pod" | jq -er '.info.pid | select(. > 0)')
	stop_crio_no_clean ""

	local upper="$NATIVE_ROOT/containers"
	truncate -s 16M "$TESTDIR/upper.vfat"
	mkfs.vfat "$TESTDIR/upper.vfat"
	mkdir -p "$upper"
	if ! mount -t vfat -o loop "$TESTDIR/upper.vfat" "$upper"; then
		skip "requires a disposable vfat loop mount"
	fi
	NATIVE_VFAT_MOUNT="$upper"

	run native_crio check --backend native
	[[ "$status" != 0 ]]
	[[ "$output" == *"native backend preflight: probe writable native overlay"* ]]
	[[ "$output" == *"$upper"* ]]

	sed -i 's/image_backend = "legacy"/image_backend = "native"/' "$native_config"
	run timeout 20s "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR"
	[[ "$status" != 0 && "$status" != 124 ]]
	[[ "$output" == *"open target native storage before teardown: probe writable native overlay"* ]]
	kill -0 "$pid"
	[[ -d "$TESTDIR/crio/overlay-containers/$pod" && ! -e "$TESTDIR/completed-del" ]]
	[[ $(jq -r .backend "$NATIVE_ROOT/backend") == legacy ]]

	umount "$NATIVE_VFAT_MOUNT"
	unset NATIVE_VFAT_MOUNT

	sed -i 's/image_backend = "native"/image_backend = "legacy"/' "$native_config"
	native_crio check --backend native
	start_crio_no_setup
	[[ $(crictl inspectp "$pod" | jq -r .status.state) == SANDBOX_READY ]]
}

@test "native CRI boots a signed digest-pinned workload offline" {
	if ! command -v openssl > /dev/null; then
		skip "requires openssl"
	fi

	prepare_native_crio

	local repository="quay.io/crio/fedora-crio-ci"
	sign_native_workload "$repository"

	# Any missing image would require an explicitly blocked registry.
	printf '[[registry]]\nlocation = "%s"\nblocked = true\n' "$repository" > "$TESTDIR/registries.conf"
	cat > "$CRIO_CONFIG_DIR/100-native-offline.conf" << EOF
[crio.image]
registries_conf = "$TESTDIR/registries.conf"
registries_conf_dir = "$TESTDIR/no-registry-drop-ins"
EOF
	start_crio_no_setup

	local sandbox_config="$TESTDIR/offline-sandbox.json" container_config="$TESTDIR/offline-container.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$sandbox_config"
	jq --arg ref "$repository@$SIGNED_WORKLOAD_DIGEST" '.image.image = $ref | .image.user_specified_image = $ref' \
		"$TESTDATA/container_sleep.json" > "$container_config"
	local pod container
	pod=$(crictl runp "$sandbox_config")
	container=$(crictl create "$pod" "$container_config" "$sandbox_config")
	crictl start "$container"
	[[ $(crictl exec "$container" /bin/echo signed-offline) == signed-offline ]]
	crictl stop --timeout 0 "$container"
	crictl rm "$container"

	jq --arg ref "$repository:unsigned" '.image.user_specified_image = $ref' "$container_config" > "$TESTDIR/unsigned-container.json"
	run crictl create "$pod" "$TESTDIR/unsigned-container.json" "$sandbox_config"
	[[ "$status" != 0 ]]
	[[ "$output" == *"policy"* || "$output" == *"signature"* ]]

	crictl stopp "$pod"
	crictl rmp "$pod"
}

@test "native CRI passes basic critest lifecycle and image operations with a local registry" {
	if [[ ${RUN_NATIVE_CRITEST:-0} != 1 ]]; then
		skip "requires RUN_NATIVE_CRITEST=1"
	fi
	if ! command -v critest > /dev/null || ! command -v registry > /dev/null || ! command -v skopeo > /dev/null; then
		skip "requires critest, Distribution and skopeo"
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

	# Keep the fixture's image ID distinct from the sandbox pause image.
	local layout="$TESTDIR/critest-image" manifest config
	copy_fixture_to_layout "$ARTIFACTS_PATH/pause-image" "$layout" fixture
	manifest=$(jq -er '.manifests[0].digest | split(":")[1]' "$layout/index.json")
	config=$(jq -er '.config.digest | split(":")[1]' "$layout/blobs/sha256/$manifest")
	jq '.config.Labels["io.cri-o.critest"] = "image-service"' \
		"$layout/blobs/sha256/$config" > "$TESTDIR/critest-config"
	config=$(sha256sum "$TESTDIR/critest-config" | cut -d ' ' -f 1)
	cp "$TESTDIR/critest-config" "$layout/blobs/sha256/$config"
	jq --arg digest "sha256:$config" --argjson size "$(stat -c %s "$TESTDIR/critest-config")" \
		'.config |= (.digest = $digest | .size = $size)' "$layout/blobs/sha256/$manifest" > "$TESTDIR/critest-manifest"
	manifest=$(sha256sum "$TESTDIR/critest-manifest" | cut -d ' ' -f 1)
	cp "$TESTDIR/critest-manifest" "$layout/blobs/sha256/$manifest"
	jq --arg digest "sha256:$manifest" --argjson size "$(stat -c %s "$TESTDIR/critest-manifest")" \
		'.manifests[0] |= (.digest = $digest | .size = $size)' "$layout/index.json" > "$TESTDIR/critest-index"
	mv "$TESTDIR/critest-index" "$layout/index.json"

	local image
	for image in test-image-tag:test test-image-tag:all test-image-latest:latest; do
		skopeo copy --dest-tls-verify=false "oci:$layout:fixture" "docker://$registry_address/$image"
	done

	cat > "$TESTDIR/registries.conf" << EOF
[[registry]]
prefix = "gcr.io/k8s-staging-cri-tools"
location = "$registry_address"
insecure = true
EOF
	cat > "$CRIO_CONFIG_DIR/100-native-critest.conf" << EOF
[crio.image]
registries_conf = "$TESTDIR/registries.conf"
registries_conf_dir = "$TESTDIR/no-registry-drop-ins"
EOF
	printf '%s\n' 'defaultTestContainerImage: quay.io/crio/fedora-crio-ci:latest' > "$TESTDIR/critest-images.yaml"
	# The critest start case runs top without a terminal.
	cat > "$TESTDIR/critest-top" << 'EOF'
#!/bin/sh
exec /usr/bin/top -b "$@"
EOF
	chmod 0755 "$TESTDIR/critest-top"
	mkdir -p "$TESTDIR/containers"
	printf '%s\n' "$TESTDIR/critest-top:/usr/local/bin/top" >> "$TESTDIR/containers/mounts.conf"

	start_crio_no_setup

	critest --runtime-endpoint "unix://${CRIO_SOCKET}" --image-endpoint "unix://${CRIO_SOCKET}" \
		--test-images-file "$TESTDIR/critest-images.yaml" --ginkgo.no-color --ginkgo.timeout 3m \
		--ginkgo.focus 'Image Manager (public image with(out)? tag|image status should support all kinds of references)|Container runtime should support basic operations on container runtime should support (creating container|starting container|stopping container|removing (created|running|stopped) container)'
}
