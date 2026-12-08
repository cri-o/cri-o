#!/usr/bin/env bats

load helpers

function setup() {
	NATIVE_ROOT="$BATS_TEST_TMPDIR/native"
	NATIVE_RUNROOT="$BATS_TEST_TMPDIR/native-run"
	LAYOUT="$BATS_TEST_TMPDIR/layout"
	CRIO_CONFIG="$BATS_TEST_TMPDIR/crio.conf"
	export CONTAINERS_STORAGE_CONF="$BATS_TEST_TMPDIR/storage.conf"

	printf 'invalid legacy storage configuration\n' > "$CONTAINERS_STORAGE_CONF"
	cat > "$CRIO_CONFIG" << EOF
[crio]
image_backend = "native"
[crio.store]
root = "$NATIVE_ROOT"
runroot = "$NATIVE_RUNROOT"
EOF
	mkdir -p "$LAYOUT/blobs/sha256" "$BATS_TEST_TMPDIR/rootfs"
	printf '%s\n' '{"imageLayoutVersion":"1.0.0"}' > "$LAYOUT/oci-layout"
	printf '%s\n' 'native storage fixture' > "$BATS_TEST_TMPDIR/rootfs/fixture"

	tar -C "$BATS_TEST_TMPDIR/rootfs" -cf "$BATS_TEST_TMPDIR/layer.tar" fixture
	gzip -c "$BATS_TEST_TMPDIR/layer.tar" > "$BATS_TEST_TMPDIR/layer.tar.gz"
	DIFF_ID=$(digest_file "$BATS_TEST_TMPDIR/layer.tar")
	local layer config manifest
	layer=$(add_blob "$BATS_TEST_TMPDIR/layer.tar.gz" application/vnd.oci.image.layer.v1.tar+gzip)
	jq -n --arg diff "$DIFF_ID" '{architecture: "amd64", os: "linux", rootfs: {type: "layers", diff_ids: [$diff]}}' > "$BATS_TEST_TMPDIR/config.json"
	config=$(add_blob "$BATS_TEST_TMPDIR/config.json" application/vnd.oci.image.config.v1+json)
	jq -n --argjson layer "$layer" --argjson config "$config" '{schemaVersion: 2, config: $config, layers: [$layer]}' > "$BATS_TEST_TMPDIR/manifest.json"
	manifest=$(add_blob "$BATS_TEST_TMPDIR/manifest.json" application/vnd.oci.image.manifest.v1+json)
	jq -n --argjson manifest "$manifest" '{schemaVersion: 2, manifests: [$manifest + {annotations: {"org.opencontainers.image.ref.name": "test"}}]}' > "$LAYOUT/index.json"
}

function digest_file() {
	local result
	result=$(sha256sum "$1")
	printf 'sha256:%s\n' "${result%% *}"
}

function add_blob() {
	local digest size
	digest=$(digest_file "$1")
	size=$(wc -c < "$1")
	cp "$1" "$LAYOUT/blobs/sha256/${digest#sha256:}"
	jq -n --arg mediaType "$2" --arg digest "$digest" --argjson size "$size" '{$mediaType, $digest, $size}'
}

function native_command() {
	"$CRIO_BINARY_PATH" --config "$CRIO_CONFIG" --config-dir "$BATS_TEST_TMPDIR/no-drop-ins" "$@"
}

@test "native image import, quick check and force wipe are independent of legacy storage" {
	run native_command image import --repository registry.example/crio/fixture "$LAYOUT"
	[[ "$status" == 0 ]]
	[[ "$output" == *"registry.example/crio/fixture:test"* ]]
	[[ $(cat "$NATIVE_ROOT/layers/${DIFF_ID#sha256:}/diff/fixture") == "native storage fixture" ]]
	[[ $(jq '.manifests | length' "$NATIVE_ROOT/store/index.json") == 2 ]]

	native_command check --quick

	rm "$NATIVE_ROOT/layers/${DIFF_ID#sha256:}/meta.json"
	run native_command check --quick
	[[ "$status" != 0 ]]
	[[ "$output" == *"read layer"* ]]

	local sandbox
	sandbox=$(printf '%064d' 1)
	mkdir -p "$NATIVE_ROOT/containers/$sandbox" "$NATIVE_RUNROOT/containers/$sandbox"
	printf '%s\n' '{"status":"stopped"}' > "$NATIVE_ROOT/containers/$sandbox/state.json"
	touch "$NATIVE_RUNROOT/containers/$sandbox/pending-cni-cleanup"

	native_command wipe
	[[ -e "$NATIVE_ROOT/containers/$sandbox/state.json" ]]

	native_command wipe --force
	[[ -f "$NATIVE_ROOT/lock" ]]
	[[ ! -e "$NATIVE_ROOT/containers" && ! -e "$NATIVE_RUNROOT/containers" ]]
	[[ $(jq '.manifests | length' "$NATIVE_ROOT/store/index.json") == 0 ]]
	native_command check --quick
}

@test "native import does not publish an invalid image" {
	local layer
	layer=$(digest_file "$BATS_TEST_TMPDIR/layer.tar.gz")
	printf 'unexpected bytes\n' >> "$LAYOUT/blobs/sha256/${layer#sha256:}"
	run native_command image import --repository registry.example/crio/fixture "$LAYOUT"
	[[ "$status" != 0 ]]
	[[ $(jq '.manifests | length' "$NATIVE_ROOT/store/index.json") == 0 ]]
	[[ ! -e "$NATIVE_ROOT/layers/${DIFF_ID#sha256:}" ]]
}

@test "native import accepts an OCI layout tar archive and takes the store lock" {
	local archive="$BATS_TEST_TMPDIR/oci.tar"
	tar -C "$LAYOUT" -cf "$archive" .

	native_command image import --repository registry.example/crio/fixture "$archive"
	native_command check --quick

	exec 4<> "$NATIVE_ROOT/lock"
	flock -n -x 4
	run native_command image import --repository registry.example/crio/fixture "$archive"
	[[ "$status" != 0 ]]
	[[ "$output" == *"lock native store"* ]]
}

@test "image backend selection follows file, drop-in and CLI precedence" {
	local drop_ins="$BATS_TEST_TMPDIR/drop-ins"
	mkdir -p "$drop_ins"
	printf '[crio]\nimage_backend = "invalid"\n' > "$drop_ins/10-backend"

	run "$CRIO_BINARY_PATH" --config "$CRIO_CONFIG" --config-dir "$drop_ins" config
	[[ "$status" != 0 ]]
	[[ "$output" == *"invalid image_backend"* ]]

	run "$CRIO_BINARY_PATH" --config "$CRIO_CONFIG" --config-dir "$drop_ins" --image-backend native config
	[[ "$status" == 0 ]]
	[[ "$output" == *'image_backend = "native"'* ]]
	[[ "$output" == *"root = \"$NATIVE_ROOT\""* ]]
}

@test "separate native image storage checks the pairing and wipes under both locks" {
	local image_root="$BATS_TEST_TMPDIR/images"
	printf 'imagestore = "%s"\n' "$image_root" >> "$CRIO_CONFIG"

	native_command image import --repository registry.example/crio/fixture "$LAYOUT"
	[[ ! -e "$NATIVE_ROOT/store" ]]
	[[ -d "$image_root/layers/${DIFF_ID#sha256:}/diff" ]]
	cmp "$NATIVE_ROOT/store-id" "$image_root/store-id"
	native_command check --quick

	mv "$image_root" "$image_root.saved"
	mkdir "$image_root"
	run native_command image import --repository registry.example/crio/fixture "$LAYOUT"
	[[ "$status" != 0 ]]
	[[ ! -e "$image_root/lock" ]]
	rmdir "$image_root"
	mv "$image_root.saved" "$image_root"

	exec 4<> "$image_root/lock"
	flock -n -x 4
	run native_command wipe --force
	[[ "$status" != 0 ]]
	[[ -e "$image_root/store/index.json" ]]
	flock -u 4

	native_command wipe --force
	[[ ! -e "$NATIVE_ROOT/store-id" ]]
	[[ ! -e "$image_root/store-id" ]]
	[[ ! -e "$image_root/layers" ]]
	[[ -f "$NATIVE_ROOT/lock" && -f "$image_root/lock" ]]

	native_command image import --repository registry.example/crio/fixture "$LAYOUT"
	native_command check --quick
}
