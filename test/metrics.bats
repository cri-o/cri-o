#!/usr/bin/env bats
# vim: set syntax=sh:

load helpers

function setup() {
	setup_test
}

function teardown() {
	cleanup_test
}

@test "metrics with default host and port" {
	HOST="127.0.0.1"
	PORT="9090"

	# Start CRI-O with default host and port.
	CONTAINER_ENABLE_METRICS=true start_crio

	# The metrics endpoint should not listen on all available interfaces.
	if host_and_port_listens "::" $PORT; then
		echo "Metrics endpoint should not listen on all interfaces" >&3
		return 1
	fi

	curl -sf "http://${HOST}:${PORT}/metrics" | grep crio_operations
}

@test "metrics with custom host using localhost and random port" {
	HOST="localhost"
	PORT=$(free_port)

	# Start CRI-O using a custom host of "localhost",
	# which should be the same as "127.0.0.1", so the
	# same as default.
	CONTAINER_ENABLE_METRICS=true CONTAINER_METRICS_HOST=$HOST CONTAINER_METRICS_PORT=$PORT start_crio

	crictl run "$TESTDATA"/container_redis.json "$TESTDATA"/sandbox_config.json

	curl -sf "http://localhost:${PORT}/metrics" | grep crio_operations
}

@test "secure metrics with random port" {
	openssl req -new -newkey rsa:4096 -days 365 -nodes -x509 \
		-subj "/C=US/ST=State/L=City/O=Org/CN=Name" \
		-keyout "$TESTDIR/key.pem" \
		-out "$TESTDIR/cert.pem"

	# start crio with custom port
	PORT=$(free_port)

	CONTAINER_ENABLE_METRICS=true \
		CONTAINER_METRICS_CERT="$TESTDIR/cert.pem" \
		CONTAINER_METRICS_KEY="$TESTDIR/key.pem" \
		CONTAINER_METRICS_PORT=$PORT \
		start_crio

	crictl run "$TESTDATA"/container_redis.json "$TESTDATA"/sandbox_config.json

	# get metrics
	curl -sfk "https://localhost:$PORT/metrics" | grep crio_operations

	# remove the watched cert
	rm "$TESTDIR/cert.pem"

	# serving metrics should still work
	curl -sfk "https://localhost:$PORT/metrics" | grep crio_operations
}

@test "secure metrics with random port and missing cert/key" {
	# start crio with custom port
	PORT=$(free_port)

	CONTAINER_ENABLE_METRICS=true \
		CONTAINER_METRICS_CERT="$TESTDIR/sub/dir/cert.pem" \
		CONTAINER_METRICS_KEY="$TESTDIR/another/dir/key.pem" \
		CONTAINER_METRICS_PORT=$PORT \
		start_crio

	crictl run "$TESTDATA"/container_redis.json "$TESTDATA"/sandbox_config.json

	# get metrics
	curl -sfk "https://localhost:$PORT/metrics" | grep crio_operations
}

@test "default runtime metric" {
	PORT=$(free_port)

	# Command line flags (and the environment variables bound to them) win over
	# the config files on reload, so set the initial default runtime in a
	# drop-in instead to be able to change it below.
	# CONTAINER_RUNTIMES is built from CONTAINER_DEFAULT_RUNTIME, so unset both
	# and declare the runtime here, like create_runtime_with_allowed_annotation.
	INITIAL_RUNTIME="$CONTAINER_DEFAULT_RUNTIME"
	unset CONTAINER_DEFAULT_RUNTIME
	unset CONTAINER_RUNTIMES
	cat << EOF > "$CRIO_CONFIG_DIR/000-initialRuntime.conf"
[crio.runtime]
default_runtime = "$INITIAL_RUNTIME"
[crio.runtime.runtimes.$INITIAL_RUNTIME]
runtime_path = "$RUNTIME_BINARY_PATH"
runtime_root = "$RUNTIME_ROOT"
runtime_type = "$RUNTIME_TYPE"
EOF

	CONTAINER_ENABLE_METRICS=true CONTAINER_METRICS_PORT=$PORT start_crio

	# Check that the default runtime metric is present
	METRIC=$(curl -sf "http://localhost:$PORT/metrics" | grep "^container_runtime_crio_default_runtime{runtime=\"${INITIAL_RUNTIME}\"}")
	[[ "$METRIC" == "container_runtime_crio_default_runtime{runtime=\"${INITIAL_RUNTIME}\"} 1" ]]

	# reload with new runtime
	cat << EOF > "$CRIO_CONFIG_DIR/999-newRuntime.conf"
[crio.runtime]
default_runtime = "new"
[crio.runtime.runtimes.new]
runtime_path = "$RUNTIME_BINARY_PATH"
EOF

	reload_crio
	wait_for_log '"Configuration reload completed"'

	# Check that the new default runtime metric is present
	METRIC=$(curl -sf "http://localhost:$PORT/metrics" | grep "^container_runtime_crio_default_runtime{runtime=\"new\"}")
	[[ "$METRIC" == "container_runtime_crio_default_runtime{runtime=\"new\"} 1" ]]
	# and the old is not
	run curl -sf "http://localhost:$PORT/metrics" | grep -v "^container_runtime_crio_default_runtime{runtime=\"${BACKUP_RUNTIME}\"}"
}

# TODO: deflake and re-enable the test
#@test "metrics container oom" {
#	PORT=$(free_port)
#	CONTAINER_ENABLE_METRICS=true CONTAINER_METRICS_PORT=$PORT start_crio
#
#	jq '.linux.resources.memory_limit_in_bytes = 15728640
#        | .command = ["sh", "-c", "sleep 5; dd if=/dev/zero of=/dev/null bs=20M"]' \
#		"$TESTDATA/container_config.json" > "$TESTDIR/config.json"
#	CTR_ID=$(crictl run "$TESTDIR/config.json" "$TESTDATA/sandbox_config.json")
#
#	# Wait for container to OOM.
#	EXPECTED_EXIT_STATUS=137 wait_until_exit "$CTR_ID"
#	if ! crictl inspect "$CTR_ID" | jq -e '.status.reason == "OOMKilled"'; then
#		# The container has exited but it was not OOM-killed.
#		# Provide some details to debug the issue.
#		echo "--- crictl inspect :: ---"
#		crictl inspect --output yaml "$CTR_ID" | grep -A40 'status:'
#		echo "--- --- ---"
#		# Most probably it's a conmon bug.
#		if [ "$RUNTIME_TYPE" == "oci" ]; then
#			echo "--- conmon log :: ---"
#			journalctl -t conmon --grep "${CTR_ID::20}"
#			echo "--- --- ---"
#		fi
#		# Systemd should have caught the OOM event.
#		if [[ "$CONTAINER_CGROUP_MANAGER" == "systemd" ]]; then
#			echo "--- systemd log :: ---"
#			journalctl --unit "crio-${CTR_ID}.scope"
#			echo "--- --- ---"
#		fi
#
#		# Alas, we have utterly failed.
#		false
#	fi
#
#	METRIC=$(curl -sf "http://localhost:$PORT/metrics" | grep '^container_runtime_crio_containers_oom_total')
#	[[ "$METRIC" == 'container_runtime_crio_containers_oom_total 1' ]]
#
#	METRIC=$(curl -sf "http://localhost:$PORT/metrics" | grep 'crio_containers_oom{')
#	[[ "$METRIC" == 'container_runtime_crio_containers_oom{name="k8s_container1_podsandbox1_redhat.test.crio_redhat-test-crio_1"} 1' ]]
#
#	# should cleanup the metrics after removal
#	crictl rmp -fa
#	! curl -sf "http://localhost:$PORT/metrics" | grep 'crio_containers_oom{'
#}
