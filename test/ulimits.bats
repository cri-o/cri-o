#!/usr/bin/env bats

load helpers

function setup() {
	setup_test
}

function teardown() {
	cleanup_test
}

@test "per-container ulimits are applied and override the defaults" {
	requires_crictl "1.38"
	cat <<EOF > "$CRIO_CONFIG_DIR/99-ulimits.conf"
[crio.runtime]
default_ulimits = ["nofile=2048:4096"]
EOF
	start_crio
	pod_id=$(crictl runp "$TESTDATA/sandbox_config.json")

	jq '.linux.security_context.ulimits = [{"name": "nofile", "soft": {"value": 1024}, "hard": {"value": 2048}}]' \
		"$TESTDATA/container_sleep.json" > "$TESTDIR/container_ulimits.json"
	ctr_id=$(crictl run "$TESTDIR/container_ulimits.json" "$TESTDATA/sandbox_config.json")

	crictl inspect "$ctr_id" | jq -e '.info.runtimeSpec.process.rlimits[] |
		select(.type == "RLIMIT_NOFILE") | .soft == 1024 and .hard == 2048'
	[[ $(crictl exec --sync "$ctr_id" sh -c 'ulimit -Sn') == 1024 ]]
	[[ $(crictl exec --sync "$ctr_id" sh -c 'ulimit -Hn') == 2048 ]]

	# Without CRI ulimits the default_ulimits apply.
	jq '.metadata.name = "podsandbox-sleep-default"' \
		"$TESTDATA/container_sleep.json" > "$TESTDIR/container_default.json"
	default_ctr_id=$(crictl run "$TESTDIR/container_default.json" "$TESTDATA/sandbox_config.json")
	[[ $(crictl exec --sync "$default_ctr_id" sh -c 'ulimit -Sn') == 2048 ]]
	[[ $(crictl exec --sync "$default_ctr_id" sh -c 'ulimit -Hn') == 4096 ]]
}
