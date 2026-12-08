#!/usr/bin/env bash

# setup_crio generates isolated runtime and CNI configuration. Images are
# imported offline below, so this test does not create a legacy image store.
function setup_images() {
    :
}

function prepare_native_crio() {
    setup_crio

    NATIVE_ROOT="$TESTDIR/native"
    NATIVE_IMAGE_ROOT="$TESTDIR/native-images"
    local native_policy="$TESTDIR/native-policy.json"
    printf '%s\n' '{"default":[{"type":"insecureAcceptAnything"}]}' >"$native_policy"
    cat >"$CRIO_CONFIG_DIR/99-native.conf" <<EOF
[crio]
image_backend = "native"
version_file = "$TESTDIR/version"
log_dir = "$TESTDIR/pods"
[crio.store]
root = "$NATIVE_ROOT"
runroot = "$TESTDIR/native-run"
imagestore = "$NATIVE_IMAGE_ROOT"
[crio.image]
signature_policy = "$native_policy"
signature_policy_dir = "$TESTDIR/native-policies"
namespaced_auth_dir = "$TESTDIR/native-auth"
[crio.runtime]
disable_hostport_mapping = true
selinux = false
EOF

    # Convert existing local CI fixtures to OCI layouts with their registry
    # tags. Neither the copy nor the daemon requires registry access.
    local pause_image
    pause_image=$(awk -F '"' '/^pause_image = / {print $2; exit}' "$CRIO_CONFIG")
    local pause_repository="${pause_image%:*}" pause_tag="${pause_image##*:}"
    copy_fixture_to_layout "$ARTIFACTS_PATH/pause-image" "$TESTDIR/pause" "$pause_tag"
    copy_fixture_to_layout "$ARTIFACTS_PATH/fedora_crio-ci-image" "$TESTDIR/workload" latest

    export CONTAINERS_STORAGE_CONF="$TESTDIR/legacy-storage.conf"
    cat >"$CONTAINERS_STORAGE_CONF" <<EOF
[storage]
driver = "overlay"
graphroot = "$TESTDIR/crio"
runroot = "$TESTDIR/crio-run"
EOF
    export CONTAINER_REGISTRIES_CONF="$TESTDIR/registries.conf"
    export CONTAINER_REGISTRIES_CONF_DIR="$TESTDIR/no-registry-drop-ins"
    printf 'unqualified-search-registries = []\n' >"$CONTAINER_REGISTRIES_CONF"
    native_crio image import --repository "$pause_repository" "$TESTDIR/pause"
    native_crio image import --repository quay.io/crio/fedora-crio-ci "$TESTDIR/workload"
    native_crio check --quick
}

function copy_fixture_to_layout() {
    "$COPYIMG_BINARY" --signature-policy "$SIGNATURE_POLICY" \
        --import-from="dir:$1" --export-to="oci:$2:$3"
}

function native_crio() {
    "$CRIO_BINARY_PATH" -c "$CRIO_CONFIG" -d "$CRIO_CONFIG_DIR" "$@"
}
