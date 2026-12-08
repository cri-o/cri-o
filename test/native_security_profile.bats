#!/usr/bin/env bats

load helpers
load helpers_native

function setup() {
	if is_selinux_enforcing; then
		skip "native backend proof of concept requires SELinux permissive or disabled"
	fi
	if ! "$CHECKSECCOMP_BINARY"; then
		skip "seccomp is not enabled"
	fi
	if ! command -v registry > /dev/null; then
		skip "requires Distribution"
	fi

	setup_test
}

function teardown() {
	stop_profile_registry
	cleanup_test
}

function stop_profile_registry() {
	if [[ -n ${PROFILE_REGISTRY_PID:-} ]]; then
		kill "$PROFILE_REGISTRY_PID" 2> /dev/null || true
		wait "$PROFILE_REGISTRY_PID" 2> /dev/null || true
		unset PROFILE_REGISTRY_PID
	fi
}

function securityprofile() {
	"$SECURITYPROFILE_BINARY" -r "unix://$CRIO_SOCKET" "$@"
}

function profile_blob_digest() {
	local file=$1
	printf 'sha256:%s\n' "$(sha256sum "$file" | cut -d ' ' -f1)"
}

function push_profile_blob() {
	local repository=$1 file=$2 digest=$3 location
	location=$(curl -fsS -X POST -D - -o /dev/null "http://$repository/blobs/uploads/" |
		awk 'tolower($1) == "location:" { sub(/\r$/, "", $2); print $2 }')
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

function push_native_profile() {
	local repository=$1
	local config="$TESTDIR/profile-config.json" layer="$TESTDIR/seccomp.json"
	local manifest="$TESTDIR/profile-manifest.json"
	local media='application/vnd.oci.image.manifest.v1+json'
	printf '{}' > "$config"
	cat > "$layer" << 'EOF'
{
  "defaultAction": "SCMP_ACT_ALLOW",
  "syscalls": [{
    "names": ["chmod", "fchmod", "fchmodat", "fchmodat2"],
    "action": "SCMP_ACT_ERRNO",
    "errnoRet": 1
  }]
}
EOF
	local config_digest layer_digest
	config_digest=$(profile_blob_digest "$config")
	layer_digest=$(profile_blob_digest "$layer")
	push_profile_blob "$repository" "$config" "$config_digest"
	push_profile_blob "$repository" "$layer" "$layer_digest"
	jq -cn \
		--arg media "$media" \
		--arg config "$config_digest" --argjson config_size "$(stat -c '%s' "$config")" \
		--arg layer "$layer_digest" --argjson layer_size "$(stat -c '%s' "$layer")" \
		'{
		  schemaVersion: 2,
		  mediaType: $media,
		  artifactType: "application/vnd.cncf.seccomp-profile.config.v1+json",
		  config: {mediaType: "application/vnd.oci.empty.v1+json", digest: $config, size: $config_size},
		  layers: [{
		    mediaType: "application/json", digest: $layer, size: $layer_size,
		    annotations: {"org.opencontainers.image.title": "seccomp.json"}
		  }]
		}' > "$manifest"
	curl -fsS -X PUT -H "Content-Type: $media" \
		--data-binary "@$manifest" "http://$repository/manifests/release"
	profile_blob_digest "$manifest"
}

@test "native CRI caches, applies and removes a registry security profile" {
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
	PROFILE_REGISTRY_PID=$!
	retry 20 0.1 curl -fsS "http://$registry_address/v2/"

	local repository="$registry_address/test/seccomp" digest ref tagged alias
	digest=$(push_native_profile "$registry_address/v2/test/seccomp")
	ref="$repository@$digest"
	tagged="$repository:release"
	alias="$tagged@$digest"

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
	mkdir -p "$TESTDIR/native-policies"
	jq -cn --arg repo "$repository" '{
	  default: [{type: "insecureAcceptAnything"}],
	  transports: {docker: {($repo): [{type: "reject"}]}}
	}' > "$TESTDIR/native-policies/restricted.json"
	create_runtime_with_allowed_annotation native-seccomp "seccomp-profile.kubernetes.cri-o.io"
	start_crio_no_setup

	run securityprofile features
	[[ "$output" == "seccomp_profile_oci=true" ]]
	run securityprofile pull "$ref"
	[[ "$output" == "cached=false" ]]
	crictl images -o json | jq -e --arg ref "$ref" '[.images[].repoDigests[]? | select(. == $ref)] | length == 0'

	local sandbox="$TESTDIR/profile-sandbox.json" container_config="$TESTDIR/profile-container.json"
	jq '.linux.security_context.namespace_options.network = 2 | del(.linux.security_context.selinux_options)' \
		"$TESTDATA/sandbox_config.json" > "$sandbox"
	jq --arg ref "$ref" '.linux.security_context.seccomp = {profile_type: 3, oci_ref: $ref}' \
		"$TESTDATA/container_sleep.json" > "$container_config"

	local annotation_sandbox="$TESTDIR/annotation-sandbox.json" pod ctr
	jq --arg ref "$tagged" '.metadata.name = "annotated-profile" |
	  .annotations["seccomp-profile.kubernetes.cri-o.io/POD"] = $ref' "$sandbox" > "$annotation_sandbox"
	pod=$(crictl runp "$annotation_sandbox")
	ctr=$(crictl create "$pod" "$TESTDATA/container_sleep.json" "$annotation_sandbox")
	crictl start "$ctr"
	run ! crictl exec "$ctr" chmod 700 /tmp
	[[ "$output" == *"Operation not permitted"* ]]
	crictl exec "$ctr" /bin/ls /

	stop_profile_registry
	run securityprofile pull "$alias"
	[[ "$output" == "cached=true" ]]
	securityprofile list | jq -e --arg digest "$digest" --arg ref "$ref" --arg alias "$alias" \
		'.profiles | length == 1 and .[0].digest == $digest and (.[0].refs | sort) == ([$ref, $alias] | sort)'

	run ! securityprofile pull -namespace restricted "$ref"
	[[ "$output" == *"SignatureValidationFailed"* ]]
	local restricted="$TESTDIR/restricted-sandbox.json"
	jq '.metadata.name = "restricted-profile" | .metadata.namespace = "restricted"' "$sandbox" > "$restricted"
	pod=$(crictl runp "$restricted")
	run ! securityprofile create "$pod" "$container_config" "$restricted"
	[[ "$output" == *"FailedPrecondition"*"signature policy of namespace"* ]]

	pod=$(crictl runp "$sandbox")
	ctr=$(securityprofile create "$pod" "$container_config" "$sandbox")
	crictl start "$ctr"
	run ! crictl exec "$ctr" chmod 700 /tmp
	[[ "$output" == *"Operation not permitted"* ]]
	crictl exec "$ctr" /bin/ls /

	securityprofile remove "$digest"
	securityprofile remove "$digest"
	securityprofile list | jq -e '(.profiles // []) | length == 0'
	crictl inspecti "$tagged" | jq -e --arg ref "$ref" '.status.repoDigests | index($ref) != null'
	local missing="$TESTDIR/missing-profile-container.json"
	jq '.metadata.name = "missing-profile"' "$container_config" > "$missing"
	run ! securityprofile create "$pod" "$missing" "$sandbox"
	[[ "$output" == *"has not been pulled"* ]]
}
