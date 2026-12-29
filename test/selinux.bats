#!/usr/bin/env bats

load helpers

function setup() {
	setup_test
}

function teardown() {
	cleanup_test
}

@test "selinux label level=s0 is sufficient" {
	start_crio

	jq '	  .linux.security_context.selinux_options = {"level": "s0"}' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDATA"/container_redis.json "$TESTDIR"/sandbox.json)
	crictl start "$ctr_id"
}

@test "selinux skips relabeling if TrySkipVolumeSELinuxLabel annotation is present" {
	if ! is_selinux_enforcing; then
		skip "not enforcing"
	fi

	# RHEL/CentOS 7's container-selinux package replaces container_file_t with svirt_sandbox_file_t
	# under the hood. This causes the annotation to not work correctly.
	if is_rhel_7; then
		skip "fails on RHEL 7 or earlier"
	fi

	VOLUME="$TESTDIR"/dir
	FILE="$VOLUME"/file
	mkdir "$VOLUME"
	touch "$FILE"

	setup_crio
	create_runtime_with_allowed_annotation "selinux" "try-skip-volume-selinux-label.crio.io"
	start_crio_no_setup

	jq '	  .linux.security_context.selinux_options = {"level": "s0:c200,c100"}
		|  .annotations["try-skip-volume-selinux-label.crio.io"] = "true"' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	jq --arg path "$VOLUME" \
		'  .mounts = [ {
			host_path: $path,
			container_path: "/tmp/path",
			selinux_relabel: true
		} ]' \
		"$TESTDATA"/container_redis.json > "$TESTDIR"/container.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)

	crictl rm "$ctr_id"

	# shellcheck disable=SC2010
	oldlabel=$(ls -Z "$FILE" | grep -o '[a-z,_]*_u:[a-z,_]*_r:[a-z,_]*_t:[c,s,0-9,:,\,]* ')

	# Label file, but not top dir. This will show us the directory was not relabeled (as expected)
	chcon --reference "$TESTDIR"/container.json "$FILE" # || \

	# shellcheck disable=SC2010
	label=$(ls -Z "$FILE" | grep -o '[a-z,_]*_u:[a-z,_]*_r:[a-z,_]*_t:[c,s,0-9,:,\,]* ')
	[[ "$oldlabel" != "$label" ]]

	# Recreate. Since top level is already labeled right, there won't be a relabel.
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)
	# shellcheck disable=SC2010
	newlabel=$(ls -Z "$FILE" | grep -o '[a-z,_]*_u:[a-z,_]*_r:[a-z,_]*_t:[c,s,0-9,:,\,]* ')
	[[ "$label" == "$newlabel" ]]

	crictl rm "$ctr_id"

	# Recreate with same context but categories in different order.  Also should not relabel.
	toplabel="system_u:object_r:container_file_t:s0:c100,c200"
	chcon "$toplabel" "$VOLUME"
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)
	# shellcheck disable=SC2010
	newlabel=$(ls -Z "$FILE" | grep -o '[a-z,_]*_u:[a-z,_]*_r:[a-z,_]*_t:[c,s,0-9,:,\,]* ')
	[[ "$label" == "$newlabel" ]]

}

@test "selinux skips relabeling for super privileged container" {
	if ! is_selinux_enforcing; then
		skip "not enforcing"
	fi
	VOLUME="$TESTDIR"/dir
	mkdir -p "$VOLUME"

	# shellcheck disable=SC2012
	OLDLABEL=$(ls -dZ "$VOLUME" | awk '{ printf $1 }')

	start_crio

	jq '.linux.security_context.selinux_options = {"type": "spc_t"}' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	jq --arg path "$VOLUME" \
		'.mounts = [{
			host_path: $path,
			container_path: "/tmp/path",
			selinux_relabel: true
		}]' \
		"$TESTDATA"/container_redis.json > "$TESTDIR"/container.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)

	crictl rm "$ctr_id"

	# shellcheck disable=SC2012
	NEWLABEL=$(ls -dZ "$VOLUME" | awk '{ printf $1 }')

	[[ "$OLDLABEL" == "$NEWLABEL" ]]
}

@test "systemd container gets container_init_t when no SELinux type is set" {
	skip_if_selinux_disabled

	start_crio

	# Default sandbox_config.json sets a type; that is a user override and must
	# not be present for CRI-O to apply container_init_t.
	jq 'del(.linux.security_context.selinux_options.type)' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	jq '	  .command = ["/sbin/init"]
		| .args = []' \
		"$TESTDATA"/container_sleep.json > "$TESTDIR"/container.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)

	label=$(crictl inspect "$ctr_id" | jq -r '.info.runtimeSpec.process.selinuxLabel')
	[[ "$label" == *":container_init_t:"* ]]
	grep -q "Automatic SELinux container_init_t labeling based on container entrypoint is deprecated in v1.39" "$CRIO_LOG"
}

@test "systemd container keeps an explicit SELinux type" {
	skip_if_selinux_disabled

	start_crio

	jq 'del(.linux.security_context.selinux_options.type)' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	jq '	  .command = ["/sbin/init"]
		| .args = []
		| .linux.security_context.selinux_options.type = "container_t"' \
		"$TESTDATA"/container_sleep.json > "$TESTDIR"/container.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDIR"/container.json "$TESTDIR"/sandbox.json)

	label=$(crictl inspect "$ctr_id" | jq -r '.info.runtimeSpec.process.selinuxLabel')
	[[ "$label" == *":container_t:"* ]]
	[[ "$label" != *":container_init_t:"* ]]
	run ! grep -q "Automatic SELinux container_init_t labeling based on container entrypoint is deprecated" "$CRIO_LOG"
}

@test "non-systemd container does not get container_init_t" {
	skip_if_selinux_disabled

	start_crio

	jq 'del(.linux.security_context.selinux_options.type)' \
		"$TESTDATA"/sandbox_config.json > "$TESTDIR"/sandbox.json

	pod_id=$(crictl runp "$TESTDIR"/sandbox.json)
	ctr_id=$(crictl create "$pod_id" "$TESTDATA"/container_sleep.json "$TESTDIR"/sandbox.json)

	label=$(crictl inspect "$ctr_id" | jq -r '.info.runtimeSpec.process.selinuxLabel')
	[[ "$label" != *":container_init_t:"* ]]
	run ! grep -q "Automatic SELinux container_init_t labeling based on container entrypoint is deprecated" "$CRIO_LOG"
}
