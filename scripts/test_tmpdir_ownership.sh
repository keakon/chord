#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d /tmp/chord-test-tmpdir.XXXXXX)"
export TMPDIR="$tmp"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home" "$tmp/volumes"

cat >"$tmp/bin/diskutil" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
	info)
		# Models the macOS one-shot spawn/query hiccup that retry_capture must
		# absorb: a persistent failure and a fail-exactly-once failure.
		[[ "${MOCK_INFO_FAIL:-0}" == 1 ]] && exit 1
		if [[ "${MOCK_INFO_FAIL_ONCE:-0}" == 1 && -n "${MOCK_INFO_FAIL_MARK:-}" && ! -e "${MOCK_INFO_FAIL_MARK}" ]]; then
			: >"${MOCK_INFO_FAIL_MARK}"
			exit 1
		fi
		# Like diskutil, an ordinary directory is not a disk.
		if [[ "$3" == "$MOCK_MOUNT" && ! -e "$MOCK_MOUNTED_FILE" ]]; then
			printf 'Could not find disk: %s\n' "$3"
			exit 1
		fi
		printf 'mock plist for %s\n' "$3"
		;;
	erasevolume)
		mkdir -p "$(dirname "$MOCK_MOUNT")/$3"
		printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
		: >"$MOCK_MOUNTED_FILE"
		;;
	mount)
		shift
		target=""
		device=""
		while [[ $# -gt 0 ]]; do
			case "$1" in
				-mountPoint)
					target="$2"
					shift 2
					;;
				/dev/*)
					device="$1"
					shift
					;;
				*) shift ;;
			esac
		done
		[[ -n "$device" ]] || exit 2
		mode=-mountPoint
		if [[ -z "$target" ]]; then
			mode=default
			target="$MOCK_MOUNT"
		fi
		printf '%s %s %s\n' "$device" "$mode" "$target" >>"${MOCK_MOUNT_LOG:?}"
		if [[ "$mode" == -mountPoint && ! -d "$target" ]]; then
			echo "Mountpoint $target does not exist" >&2
			exit 1
		fi
		if [[ "$mode" == default ]]; then
			[[ "${MOCK_MOUNT_FAIL:-0}" != 1 && ! -e "$target" ]] || exit 1
			# Disk Arbitration creates the standard path even when the caller
			# cannot write to its parent.
			parent="$(dirname "$target")"
			restore_parent=0
			if [[ ! -w "$parent" ]]; then
				chmod u+w "$parent"
				restore_parent=1
			fi
			mkdir "$target"
			if [[ "$restore_parent" == 1 ]]; then
				chmod u-w "$parent"
			fi
		fi
		if [[ "${MOCK_MOUNT_CREATE_THEN_FAIL:-0}" == 1 ]]; then
			: >"$MOCK_MOUNTED_FILE"
			: >"$target/occupied-after-mount"
			exit 1
		fi
		[[ "${MOCK_MOUNT_FAIL:-0}" != 1 ]] || exit 1
		if [[ -n "${MOCK_MOUNT_UUID:-}" ]]; then
			printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_MOUNT_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
		fi
		: >"$MOCK_MOUNTED_FILE"
		;;
	eject)
		printf '%s\n' "$2" >>"$MOCK_EJECT_LOG"
		if [[ -n "${MOCK_REPLACE_ON_EJECT_UUID:-}" ]]; then
			printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_REPLACE_ON_EJECT_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
			exit 1
		fi
		[[ "${MOCK_EJECT_FAIL:-0}" != 1 ]] || exit 1
		# Models ejecting a disk that does not back the shared mount: the path is
		# another disk's volume and stays mounted.
		[[ "${MOCK_EJECT_KEEPS_MOUNT:-0}" != 1 ]] || exit 0
		if [[ -e "$MOCK_MOUNTED_FILE" && -d "$MOCK_MOUNT" ]]; then
			rmdir "$MOCK_MOUNT"
			rm -f "$MOCK_MOUNTED_FILE"
		fi
		;;
	*)
		exit 2
		;;
esac
EOF
cat >"$tmp/bin/plutil" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
input="$(cat)"
if [[ "$input" == "mock image plist" ]]; then
	case "$2" in
		images) printf '2\n' ;;
		images.0.image-path) printf 'ram://8388608\n' ;;
		images.0.system-entities) printf '3\n' ;;
		images.0.system-entities.0.dev-entry) printf '/dev/disk42\n' ;;
		images.0.system-entities.1.dev-entry) printf '/dev/disk47\n' ;;
		images.0.system-entities.2.dev-entry) printf '/dev/disk48\n' ;;
		images.1.image-path) printf '/tmp/test-image.dmg\n' ;;
		images.1.system-entities) printf '1\n' ;;
		images.1.system-entities.0.dev-entry) printf '/dev/disk49\n' ;;
		*) exit 2 ;;
	esac
	exit 0
fi
# Require stdin so a retry cannot pass using fixture-only output.
[[ "$input" == "mock plist for "* ]] || { echo "plutil received incomplete input" >&2; exit 2; }
path="${input#mock plist for }"
if [[ "$1" == "-convert" && "$2" == "xml1" ]]; then
	if [[ "${MOCK_DEVICE_MOUNT_POINT:-}" != "" || ( -e "$MOCK_MOUNTED_FILE" && -d "$MOCK_MOUNT" ) ]]; then
		printf '<plist><dict><key>MountPoint</key><string>%s</string></dict></plist>\n' "${MOCK_DEVICE_MOUNT_POINT:-$MOCK_MOUNT}"
	else
		printf '<plist><dict><key>DeviceNode</key><string>%s</string></dict></plist>\n' "$path"
	fi
	exit 0
fi
if [[ "${MOCK_FAIL_FIELD_ONCE:-}" == "$2" && ! -e "$MOCK_FAIL_FIELD_MARK" ]]; then
	: >"$MOCK_FAIL_FIELD_MARK"
	echo "transient plist failure" >&2
	exit 1
fi
[[ "${MOCK_FAIL_FIELD:-}" != "$2" ]] || exit 1
case "$2" in
	MountPoint)
		case "$path" in
			/dev/*)
				if [[ -n "${MOCK_DEVICE_MOUNT_POINT+x}" ]]; then
					printf '%s\n' "$MOCK_DEVICE_MOUNT_POINT"
				elif [[ -e "$MOCK_MOUNTED_FILE" && -d "$MOCK_MOUNT" ]]; then
					printf '%s\n' "$MOCK_MOUNT"
				else
					printf '\n'
				fi
				;;
			"$MOCK_MOUNT")
				if [[ -e "$MOCK_MOUNTED_FILE" ]]; then
					printf '%s\n' "${MOCK_REPORTED_SHARED_MOUNT:-$path}"
				else
					printf '\n'
				fi
				;;
			*)
				printf '%s\n' "${MOCK_REPORTED_MOUNT:-$path}"
				;;
			esac
		;;
	DeviceNode) sed -n '1p' "$MOCK_DEVICE_FILE" ;;
	VolumeUUID) sed -n '2p' "$MOCK_DEVICE_FILE" ;;
	ParentWholeDisk) sed -n '3p' "$MOCK_DEVICE_FILE" ;;
	APFSPhysicalStores)
		if [[ "$3" == raw ]]; then
			[[ "$4" == -expect && "$5" == array ]] || exit 2
			printf '%s\n' "${MOCK_STORE_COUNT:-1}"
		else
			printf '[{"APFSPhysicalStore":"%s"}]\n' "$MOCK_PHYSICAL_STORE"
		fi
		;;
	APFSPhysicalStores.0.APFSPhysicalStore) printf '%s\n' "$MOCK_PHYSICAL_STORE" ;;
	*) exit 2 ;;
esac
EOF
cat >"$tmp/bin/hdiutil" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == 'info -plist' ]]; then
	[[ "${MOCK_HDIUTIL_INFO_FAIL:-0}" != 1 ]] || exit 1
	printf 'mock image plist\n'
	exit 0
fi
[[ "${MOCK_HDIUTIL_ATTACH_FAIL:-0}" != 1 ]] || exit 1
printf 'attached\n' >>"$MOCK_HDIUTIL_LOG"
printf '/dev/disk42\n'
EOF
cat >"$tmp/bin/df" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == -Pk && $# == 2 ]] || exit 2
path="$2"
[[ "${MOCK_DF_FAIL_PATH:-}" != "$path" ]] || exit 1
if [[ "${MOCK_DF_FAIL_AFTER_RECLAIM_PATH:-}" == "$path" && -n "${MOCK_RECLAIM_MARK:-}" && -e "${MOCK_RECLAIM_MARK}" ]]; then
	exit 1
fi
capacity="${MOCK_DISK_CAPACITY:-4194304}"
available="${MOCK_DISK_AVAILABLE:-3194304}"
filesystem="${MOCK_DISK_FILESYSTEM:-/dev/mockdisk}"
if [[ "$path" == "${MOCK_RAM_DIR:-}" ]]; then
	filesystem="tmpfs"
	capacity="${MOCK_RAM_CAPACITY:-4194304}"
	available="${MOCK_RAM_AVAILABLE:-0}"
	if [[ -n "${MOCK_RECLAIM_MARK:-}" && -e "${MOCK_RECLAIM_MARK}" ]]; then
		available="${MOCK_RAM_AFTER_AVAILABLE:-0}"
	fi
elif [[ "$path" == /tmp ]]; then
	filesystem="${MOCK_TMP_FILESYSTEM:-/dev/mockdisk}"
	capacity="${MOCK_TMP_CAPACITY:-4194304}"
	available="${MOCK_TMP_AVAILABLE:-3194304}"
fi
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
printf '%s %s %s %s 25%% %s\n' "$filesystem" "$capacity" "$((capacity - available))" "$available" "$path"
EOF
# retry_capture pauses between attempts of a failed disk tool. The mocks fail
# on purpose and need no recovery time, so the pause is skipped; the retry
# count and the stderr handling stay under test.
cat >"$tmp/bin/sleep" <<'EOF'
#!/bin/sh
exit 0
EOF
chmod +x "$tmp/bin/"*

export PATH="$tmp/bin:$PATH"
export MOCK_MOUNT="$tmp/volumes/ChordTestRam"
export MOCK_DEVICE_FILE="$tmp/device"
export MOCK_MOUNTED_FILE="$tmp/mounted"
export MOCK_EJECT_LOG="$tmp/eject.log"
export MOCK_MOUNT_LOG="$tmp/mount.log"
export MOCK_HDIUTIL_LOG="$tmp/hdiutil.log"
export MOCK_INFO_FAIL_MARK="$tmp/info-fail-mark"
export MOCK_FAIL_FIELD_MARK="$tmp/plutil-fail-mark"
export MOCK_DEVICE="/dev/disk43s1"
export MOCK_UUID="00000000-0000-4000-8000-000000000042"
export MOCK_PARENT="disk43"
export MOCK_PHYSICAL_STORE="disk42"
export HOME="$tmp/home"
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
: >"$MOCK_EJECT_LOG"
: >"$MOCK_HDIUTIL_LOG"

source "$repo_root/scripts/test_tmpdir.sh"
if [[ "$(uname -s)" == Darwin ]]; then
	# devfs is mounted at /dev; an ordinary directory shares its parent's device.
	path_is_mount_point /dev || { echo "path_is_mount_point rejected /dev" >&2; exit 1; }
	mount_check=0
	path_is_mount_point "$tmp/volumes" || mount_check=$?
	[[ "$mount_check" == 1 ]] || { echo "path_is_mount_point accepted an ordinary directory: $mount_check" >&2; exit 1; }
	mount_check=0
	path_is_mount_point "$tmp/missing" || mount_check=$?
	[[ "$mount_check" == 2 ]] || { echo "path_is_mount_point verified a missing directory: $mount_check" >&2; exit 1; }
fi
# errexit_capture runs "$@" with errexit in force, as when the script runs
# main, and stores its stdout and status. Bash 4 and later ignore set -e inside
# a command substitution that is itself an if or || condition, so the capture
# must be a plain statement.
errexit_capture() {
	local err="$1"
	shift
	set +e
	errexit_output="$(set -e; "$@" 2>"${err}")"
	errexit_rc=$?
	set -e
}
mount_point="$MOCK_MOUNT"
path_is_mount_point() {
	if [[ "${1%/}" == "$MOCK_MOUNT" ]]; then
		[[ -e "$MOCK_MOUNTED_FILE" ]] && return 0
		return 1
	fi
	return 0
}
unmount_mock() {
	rmdir "$mount_point"
	rm -f "$MOCK_MOUNTED_FILE"
}
device_node_present() {
	[[ "${MOCK_DEVICE_ATTACHED:-1}" == 1 ]]
}
[[ "$owner_file" == "$HOME/Library/Caches/chord-test-tmpdir/test-tmpdir-owner" ]] || {
	echo "Chord does not use the shared owner record path: $owner_file" >&2
	exit 1
}

mkdir -p "$tmp/auto-ram" "$tmp/disk"
export MOCK_RAM_DIR="$tmp/auto-ram"
export MOCK_DISK_DIR="$tmp/disk"
export MOCK_RAM_CAPACITY=4194304
export MOCK_RAM_AVAILABLE=1048575
export MOCK_RAM_AFTER_AVAILABLE=1048576
export MOCK_DISK_CAPACITY=4194304
export MOCK_DISK_AVAILABLE=3194304
export MOCK_TMP_FILESYSTEM=tmpfs
export MOCK_RECLAIM_MARK="$tmp/reclaim-mark"
export MOCK_RUNNER_LOG="$tmp/runner.log"
printf 'leave untouched\n' >"$MOCK_RAM_DIR/unknown-file"
cat >"$tmp/bin/runner" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 2 && "$1" == --reclaim-work && "$2" == "$MOCK_RAM_DIR" ]] || exit 2
printf '%s\n%s\n' "$1" "$2" >"$MOCK_RUNNER_LOG"
: >"$MOCK_RECLAIM_MARK"
EOF
chmod +x "$tmp/bin/runner"

if volume_has_space $'tmpfs\t4194304\t1048575'; then
	echo "RAM threshold accepted space below one quarter of a 4 GiB volume" >&2
	exit 1
fi
volume_has_space $'tmpfs\t4194304\t1048576' || {
	echo "RAM threshold rejected exactly one quarter of a 4 GiB volume" >&2
	exit 1
}
if volume_has_space $'disk\t1000\t249'; then
	echo "small-volume threshold accepted less than one quarter" >&2
	exit 1
fi
volume_has_space $'disk\t1000\t250' || {
	echo "small-volume threshold rejected exactly one quarter" >&2
	exit 1
}
if volume_has_space $'disk\t8388608\t1048575'; then
	echo "1 GiB cap accepted space below its threshold" >&2
	exit 1
fi
volume_has_space $'disk\t8388608\t1048576' || {
	echo "1 GiB cap rejected exactly its threshold" >&2
	exit 1
}
is_memory_filesystem TMPFS || {
	echo "memory filesystem detection is not case-insensitive" >&2
	exit 1
}

TMPDIR="$MOCK_DISK_DIR"
export TMPDIR
if ! output="$(resolve_auto_tmpdir "$MOCK_RAM_DIR" "$tmp/bin/runner" 2>"$tmp/reclaim.err")" || [[ "$output" != "$MOCK_RAM_DIR" ]]; then
	echo "runner-reclaimed RAM space was not remeasured and reused: $output" >&2
	cat "$tmp/reclaim.err" >&2
	exit 1
fi
[[ "$(cat "$MOCK_RUNNER_LOG")" == $'--reclaim-work\n'"$MOCK_RAM_DIR" ]] || {
	echo "automatic low-space path did not invoke the configured runner" >&2
	exit 1
}
[[ "$(cat "$MOCK_RAM_DIR/unknown-file")" == "leave untouched" ]] || {
	echo "automatic selection removed an unknown RAM volume file" >&2
	exit 1
}

rm -f "$MOCK_RECLAIM_MARK"
if ! output="$(resolve_auto_tmpdir "$MOCK_RAM_DIR" 2>"$tmp/disk-fallback.err")" || [[ "$output" != "$MOCK_DISK_DIR" ]]; then
	echo "low-space RAM did not fall back to the independent TMPDIR disk: $output" >&2
	cat "$tmp/disk-fallback.err" >&2
	exit 1
fi

real_usable="$(declare -f usable)"
usable() {
	printf '%s\n' "$1" >>"$MOCK_USABLE_LOG"
	[[ "$1" == /tmp ]]
}
export MOCK_USABLE_LOG="$tmp/usable.log"
: >"$MOCK_USABLE_LOG"
export MOCK_TMP_FILESYSTEM=/dev/mockdisk
TMPDIR="$MOCK_RAM_DIR"
export TMPDIR
if ! output="$(resolve_auto_tmpdir "$MOCK_RAM_DIR" 2>"$tmp/tmpdir-same-volume.err")" || [[ "$output" != /tmp ]]; then
	echo "fallback selected TMPDIR on the low-space RAM volume instead of the independent /tmp disk: $output" >&2
	cat "$tmp/tmpdir-same-volume.err" >&2
	exit 1
fi
[[ "$(cat "$MOCK_USABLE_LOG")" == /tmp ]] || {
	echo "fallback probed TMPDIR on the low-space RAM volume" >&2
	exit 1
}
eval "$real_usable"

export MOCK_TMP_FILESYSTEM=tmpfs
TMPDIR="$MOCK_DISK_DIR"
export TMPDIR
if ! output="$(resolve_auto_tmpdir "$MOCK_RAM_DIR" 2>"$tmp/disk-tmpdir.err")" || [[ "$output" != "$MOCK_DISK_DIR" ]]; then
	echo "fallback rejected a usable disk TMPDIR when /tmp is tmpfs: $output" >&2
	cat "$tmp/disk-tmpdir.err" >&2
	exit 1
fi

TMPDIR="$MOCK_RAM_DIR"
export TMPDIR
if output="$(resolve_auto_tmpdir "$MOCK_RAM_DIR" 2>"$tmp/no-disk.err")"; then
	echo "low-space fallback succeeded without proving an independent disk volume: $output" >&2
	exit 1
fi
grep -qF 'no writable, executable disk temp directory' "$tmp/no-disk.err" || {
	echo "missing independent-disk failure was not explicit" >&2
	cat "$tmp/no-disk.err" >&2
	exit 1
}

rm -f "$MOCK_RUNNER_LOG"
export MOCK_DF_FAIL_PATH="$MOCK_RAM_DIR"
if resolve_auto_tmpdir "$MOCK_RAM_DIR" "$tmp/bin/runner" 2>"$tmp/df-fail.err"; then
	echo "automatic selection succeeded without measuring RAM volume capacity" >&2
	exit 1
fi
[[ ! -e "$MOCK_RUNNER_LOG" ]] || { echo "runner reclamation ran without a low-space measurement" >&2; exit 1; }
[[ "$(cat "$MOCK_RAM_DIR/unknown-file")" == "leave untouched" ]] || {
	echo "measurement failure removed an unknown RAM volume file" >&2
	exit 1
}
unset MOCK_DF_FAIL_PATH

rm -f "$MOCK_RUNNER_LOG"
export MOCK_DF_FAIL_AFTER_RECLAIM_PATH="$MOCK_RAM_DIR"
if resolve_auto_tmpdir "$MOCK_RAM_DIR" "$tmp/bin/runner" 2>"$tmp/remeasure-fail.err"; then
	echo "automatic selection fell back after failing to remeasure the RAM volume" >&2
	exit 1
fi
grep -qF 'refusing an unverified fallback' "$tmp/remeasure-fail.err" || {
	echo "post-reclamation measurement failure was not explicit" >&2
	cat "$tmp/remeasure-fail.err" >&2
	exit 1
}
[[ -e "$MOCK_RUNNER_LOG" ]] || { echo "post-reclamation measurement failure did not follow the runner attempt" >&2; exit 1; }
[[ "$(cat "$MOCK_RAM_DIR/unknown-file")" == "leave untouched" ]] || {
	echo "post-reclamation measurement failure removed an unknown RAM volume file" >&2
	exit 1
}
unset MOCK_DF_FAIL_AFTER_RECLAIM_PATH
rm -f "$MOCK_RECLAIM_MARK" "$MOCK_RUNNER_LOG"

mount_point="$MOCK_RAM_DIR"
TMPDIR="$MOCK_DISK_DIR"
export TMPDIR
before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/darwin-low-space.err")" || [[ "$output" != "$MOCK_DISK_DIR" ]]; then
	echo "Darwin resolver did not safely fall back from an existing low-space RAM mount: $output" >&2
	cat "$tmp/darwin-low-space.err" >&2
	exit 1
fi
uname() { printf 'Darwin\n'; }
if MOCK_DISK_FILESYSTEM=/dev/disk48s2 resolve_darwin_tmpdir >"$tmp/darwin-ram.out" 2>"$tmp/darwin-ram.err"; then
	echo "Darwin fallback accepted an APFS volume backed by a RAM image" >&2
	exit 1
fi
grep -qF 'no writable, executable disk temp directory' "$tmp/darwin-ram.err"
for device in /dev/disk3s5 /dev/disk49s1; do
	if ! output="$(MOCK_DISK_FILESYSTEM="$device" resolve_darwin_tmpdir 2>"$tmp/darwin-disk.err")" ||
		[[ "$output" != "$MOCK_DISK_DIR" ]]; then
		echo "Darwin fallback rejected a disk-backed volume ($device): $output" >&2
		cat "$tmp/darwin-disk.err" >&2
		exit 1
	fi
done
if MOCK_DISK_FILESYSTEM=/dev/disk48s2 MOCK_HDIUTIL_INFO_FAIL=1 resolve_darwin_tmpdir \
	>"$tmp/darwin-info-fail.out" 2>"$tmp/darwin-info-fail.err"; then
	echo "Darwin fallback accepted a volume after the RAM image probe failed" >&2
	exit 1
fi
grep -qF 'could not determine whether' "$tmp/darwin-info-fail.err"
unset -f uname
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == "$before_attach" ]] || {
	echo "Darwin resolver attached a new RAM disk while the existing mount was low on space" >&2
	exit 1
}
mount_point="$MOCK_MOUNT"
TMPDIR="$tmp"
export TMPDIR
unset MOCK_TMP_FILESYSTEM MOCK_USABLE_LOG

original_chord_tmpdir="${CHORD_TEST_TMPDIR-}"
original_chord_tmpdir_set="${CHORD_TEST_TMPDIR+x}"
export MOCK_DF_FAIL_PATH="$MOCK_DISK_DIR"
if ! CHORD_TEST_TMPDIR="$MOCK_DISK_DIR" main --runner "$tmp/bin/runner" >"$tmp/explicit.out" 2>"$tmp/explicit.err" ||
	! cmp -s "$tmp/explicit.out" <(printf '%s\n' "$MOCK_DISK_DIR"); then
	echo "explicit CHORD_TEST_TMPDIR did not return only the selected directory" >&2
	cat "$tmp/explicit.err" >&2
	exit 1
fi
unset MOCK_DF_FAIL_PATH
unset CHORD_TEST_TMPDIR
before_files="$(find "$MOCK_RAM_DIR" -type f -print | sort)"
if ! output="$(CHORD_TEST_TMPDIR="$MOCK_RAM_DIR" main --existing)" || [[ "$output" != "$MOCK_RAM_DIR" ]]; then
	echo "--existing did not return its existing read-only selection: $output" >&2
	exit 1
fi
[[ "$(find "$MOCK_RAM_DIR" -type f -print | sort)" == "$before_files" ]] || {
	echo "--existing changed files under its selected directory" >&2
	exit 1
}

rm -f "$MOCK_RECLAIM_MARK" "$MOCK_RUNNER_LOG"
export MOCK_RAM_AVAILABLE=1048575
original_mount_point="$mount_point"
mount_point="$MOCK_RAM_DIR"
uname() { printf 'Darwin\n'; }
if ! output="$(main --runner "$tmp/bin/runner" 2>"$tmp/runner-option.err")" || [[ "$output" != "$MOCK_RAM_DIR" ]]; then
	echo "main did not pass --runner to the low-space recovery path: $output" >&2
	cat "$tmp/runner-option.err" >&2
	exit 1
fi
unset -f uname
mount_point="$original_mount_point"
[[ "$(cat "$MOCK_RUNNER_LOG")" == $'--reclaim-work\n'"$MOCK_RAM_DIR" ]] || {
	echo "--runner was not invoked with the RAM work root" >&2
	exit 1
}
if [[ "$original_chord_tmpdir_set" == x ]]; then
	CHORD_TEST_TMPDIR="$original_chord_tmpdir"
	export CHORD_TEST_TMPDIR
fi
rm -f "$MOCK_RECLAIM_MARK" "$MOCK_RUNNER_LOG"
unset MOCK_RECLAIM_MARK MOCK_RUNNER_LOG

# retry_capture must absorb a one-shot failure of a short-lived command — the
# macOS spawn hiccup class that used to fail the whole release — and surface
# stderr only when every attempt has failed.
fail_once_state="$tmp/retry-fail-once"
rm -f "$fail_once_state"
flaky() {
	if [[ ! -e "$fail_once_state" ]]; then
		printf 'transient\n' >&2
		: >"$fail_once_state"
		return 7
	fi
	printf 'recovered %s\n' "$1"
}
if ! retried="$(retry_capture flaky arg 2>"$tmp/retry-transient.err")" || [[ "$retried" != "recovered arg" ]]; then
	echo "retry gave up on a one-shot failure" >&2
	exit 1
fi
[[ ! -s "$tmp/retry-transient.err" ]] || { echo "retry leaked a transient failure's stderr" >&2; exit 1; }
always_fails() {
	printf 'persistent\n' >&2
	return 3
}
if retried="$(retry_capture always_fails 2>"$tmp/retry-persistent.err")"; then
	echo "retry reported success for a persistent failure" >&2
	exit 1
fi
grep -qF 'persistent' "$tmp/retry-persistent.err" || {
	echo "retry hid the persistent failure's stderr" >&2
	cat "$tmp/retry-persistent.err" >&2
	exit 1
}

mkdir -p "$mount_point"
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
: >"$MOCK_MOUNTED_FILE"
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/unowned.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "resolver did not reuse an existing usable mount without the shared ownership record: $output" >&2
	exit 1
fi
[[ ! -s "$tmp/unowned.err" ]] || { echo "resolver warned while reusing an unowned mount" >&2; cat "$tmp/unowned.err" >&2; exit 1; }
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == 0 ]] || { echo "resolver created a second disk over an unowned mount" >&2; exit 1; }
if destroy_owned_ram_disk 2>"$tmp/unowned-destroy.err"; then
	echo "destroy accepted a mount without the shared ownership record" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == 0 ]] || { echo "unowned mount was ejected" >&2; exit 1; }

unmount_mock
if ! output="$(resolve_darwin_tmpdir)" || [[ "$output" != "$mount_point" ]]; then
	echo "RAM disk creation did not return the owned mount: $output" >&2
	exit 1
fi
[[ -f "$owner_file" ]] || { echo "Chord did not write the shared owner record" >&2; exit 1; }
grep -qx "$MOCK_PARENT" <(sed -n '3p' "$owner_file")
grep -qx "$MOCK_PHYSICAL_STORE" <(sed -n '4p' "$owner_file")
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == 1 ]]

if ! output="$(resolve_darwin_tmpdir)" || [[ "$output" != "$mount_point" ]]; then
	echo "owned RAM disk was not reused: $output" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == 1 ]]

MOCK_UUID="00000000-0000-4000-8000-000000000099"
export MOCK_UUID
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
if destroy_owned_ram_disk 2>"$tmp/mismatch.err"; then
	echo "destroy accepted a mismatched volume UUID" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == 0 ]] || { echo "mismatched volume was ejected" >&2; exit 1; }
MOCK_UUID="00000000-0000-4000-8000-000000000042"
export MOCK_UUID
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"

eject_count="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
MOCK_PHYSICAL_STORE="disk99"
export MOCK_PHYSICAL_STORE
if destroy_owned_ram_disk 2>"$tmp/store-mismatch.err"; then
	echo "destroy accepted a physical store that no longer backs the container" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$eject_count" ]] || { echo "physical store mismatch was ejected" >&2; exit 1; }
[[ -f "$owner_file" ]] || { echo "physical store mismatch discarded the shared owner record" >&2; exit 1; }
MOCK_PHYSICAL_STORE="disk42"
export MOCK_PHYSICAL_STORE

head -n 3 "$owner_file" >"$tmp/legacy-owner"
cat "$tmp/legacy-owner" >"$owner_file"
if destroy_owned_ram_disk 2>"$tmp/legacy.err"; then
	echo "destroy accepted a three-line owner record" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$eject_count" ]] || { echo "three-line owner record was ejected" >&2; exit 1; }
printf '%s\n%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" "$MOCK_PHYSICAL_STORE" >"$owner_file"

MOCK_EJECT_FAIL=1
export MOCK_EJECT_FAIL
if destroy_owned_ram_disk 2>"$tmp/eject.err"; then
	echo "destroy reported success after diskutil eject failed" >&2
	exit 1
fi
[[ -f "$owner_file" ]] || { echo "failed eject discarded the shared owner record" >&2; exit 1; }
MOCK_EJECT_FAIL=0
export MOCK_EJECT_FAIL
destroy_owned_ram_disk
[[ ! -e "$owner_file" ]] || { echo "successful eject retained the shared owner record" >&2; exit 1; }
[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/$MOCK_PHYSICAL_STORE" ]] || {
	echo "destroy did not eject the recorded physical store" >&2
	exit 1
}

rmdir "$owner_dir"
: >"$owner_dir"
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
if output="$(resolve_darwin_tmpdir 2>"$tmp/unwritable.err")"; then
	:
fi
if [[ "$output" == "$mount_point" || "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" != "$before_attach" ||
	-d "$mount_point" ]]; then
	echo "lock failure entered or selected the shared RAM disk: $output" >&2
	cat "$tmp/unwritable.err" >&2
	exit 1
fi
grep -qF 'cannot acquire the shared temp-dir lock' "$tmp/unwritable.err" || {
	echo "unwritable owner directory did not fail closed" >&2
	cat "$tmp/unwritable.err" >&2
	exit 1
}
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "record-less mount was ejected" >&2; exit 1; }
[[ ! -e "$owner_file" ]] || { echo "unwritable owner record path produced a record" >&2; exit 1; }
rm -f "$owner_dir"
mkdir -p "$owner_dir"

unmount_mock 2>/dev/null || true
MOCK_PHYSICAL_STORE="disk99"
export MOCK_PHYSICAL_STORE
MOCK_EJECT_KEEPS_MOUNT=1
export MOCK_EJECT_KEEPS_MOUNT
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
errexit_capture "$tmp/impostor.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]]; then
	echo "creation failed instead of falling back to a private mount" >&2
	cat "$tmp/impostor.err" >&2
	exit 1
fi
[[ "$output" == "$tmp/volumes/${volume_name}-"* ]] || { echo "shared mount was not backed by the attached disk, yet creation kept using it: $output" >&2; exit 1; }
[[ -d "$output" ]] || { echo "private mount does not exist: $output" >&2; exit 1; }
grep -qF "leaving ${mount_point} untouched and using ${output} instead" "$tmp/impostor.err" || {
	echo "private mount warning does not name the untouched shared path" >&2
	cat "$tmp/impostor.err" >&2
	exit 1
}
grep -qF "scripts/test_tmpdir.sh --release ${output}" "$tmp/impostor.err" || {
	echo "private mount warning does not say how to release it" >&2
	cat "$tmp/impostor.err" >&2
	exit 1
}
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 1))" ]] || { echo "the disk attached for the shared mount was not ejected" >&2; exit 1; }
[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/disk42" ]] || { echo "the wrong disk was ejected while falling back to a private mount" >&2; exit 1; }
if grep -qF 'was attached for' "$tmp/impostor.err"; then
	echo "private mount reported a disk it had already ejected" >&2
	cat "$tmp/impostor.err" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == "$((before_attach + 2))" ]] || { echo "private mount did not attach a second disk" >&2; exit 1; }
[[ -d "$mount_point" ]] || { echo "untouched shared mount disappeared" >&2; exit 1; }
[[ ! -e "$owner_file" ]] || { echo "private mount wrote the shared owner record" >&2; exit 1; }

before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
release_private_ram_disk "$mount_point" || { echo "releasing the shared mount failed" >&2; exit 1; }
release_private_ram_disk "$tmp/volumes/${volume_name}-manual" || { echo "releasing an unrelated path failed" >&2; exit 1; }
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "release ejected a disk that is not a private RAM disk" >&2; exit 1; }
release_private_ram_disk "$output" || { echo "private RAM disk was not released" >&2; exit 1; }
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 1))" ]] || { echo "release did not eject the private RAM disk" >&2; exit 1; }
[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/${MOCK_PHYSICAL_STORE}" ]] || { echo "release ejected something other than the private disk's physical store" >&2; exit 1; }
[[ -d "$mount_point" ]] || { echo "releasing the private disk took down the shared mount" >&2; exit 1; }

# A one-shot disk tool failure must not fail the release: the identity and
# physical-store queries are retried, so the eject still happens.
rm -f "$MOCK_INFO_FAIL_MARK"
MOCK_INFO_FAIL_ONCE=1
export MOCK_INFO_FAIL_ONCE
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
release_private_ram_disk "$output" || { echo "a one-shot disk tool failure failed the release" >&2; exit 1; }
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 1))" ]] || { echo "release did not eject after absorbing a one-shot failure" >&2; exit 1; }
[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/${MOCK_PHYSICAL_STORE}" ]] || { echo "retry path ejected the wrong disk" >&2; exit 1; }

MOCK_INFO_FAIL=1
export MOCK_INFO_FAIL
if release_private_ram_disk "$output" 2>"$tmp/info-fail.err"; then
	echo "release survived a persistent disk tool failure" >&2
	exit 1
fi
grep -qF "could not release the private RAM disk at ${output}" "$tmp/info-fail.err" || {
	echo "persistent disk tool failure did not produce the release warning" >&2
	cat "$tmp/info-fail.err" >&2
	exit 1
}
MOCK_INFO_FAIL=0
MOCK_INFO_FAIL_ONCE=0
export MOCK_INFO_FAIL MOCK_INFO_FAIL_ONCE

for field in MountPoint DeviceNode VolumeUUID ParentWholeDisk APFSPhysicalStores APFSPhysicalStores.0.APFSPhysicalStore; do
	rm -f "$MOCK_FAIL_FIELD_MARK"
	before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
	if ! MOCK_FAIL_FIELD_ONCE="$field" release_private_ram_disk "$output" 2>"$tmp/plutil-transient.err"; then
		echo "a one-shot $field plist failure failed the release" >&2
		cat "$tmp/plutil-transient.err" >&2
		exit 1
	fi
	[[ -e "$MOCK_FAIL_FIELD_MARK" ]] || { echo "$field failure was not injected" >&2; exit 1; }
	[[ ! -s "$tmp/plutil-transient.err" ]] || { echo "release leaked a transient plist failure" >&2; cat "$tmp/plutil-transient.err" >&2; exit 1; }
	[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 1))" ]] || { echo "release did not eject after retrying $field" >&2; exit 1; }
	[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/${MOCK_PHYSICAL_STORE}" ]] || { echo "plist retry ejected the wrong disk" >&2; exit 1; }

	before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
	if MOCK_FAIL_FIELD="$field" release_private_ram_disk "$output" 2>"$tmp/plutil-persistent.err"; then
		echo "release survived a persistent $field plist failure" >&2
		exit 1
	fi
	grep -qF "could not release the private RAM disk at ${output}" "$tmp/plutil-persistent.err" || {
		echo "persistent plist failure did not produce the release warning" >&2
		cat "$tmp/plutil-persistent.err" >&2
		exit 1
	}
	[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "persistent plist failure ejected a disk" >&2; exit 1; }
done

if MOCK_EJECT_FAIL=1 release_private_ram_disk "$output" 2>"$tmp/release.err"; then
	echo "a failed release reported success" >&2
	exit 1
fi
grep -qF "diskutil eject ${output}" "$tmp/release.err" || {
	echo "failed release does not say how to eject the private disk" >&2
	cat "$tmp/release.err" >&2
	exit 1
}
unset MOCK_EJECT_KEEPS_MOUNT

MOCK_PHYSICAL_STORE="disk42"
export MOCK_PHYSICAL_STORE
MOCK_FAIL_FIELD="DeviceNode"
export MOCK_FAIL_FIELD
unmount_mock
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/unidentifiable.err")"; then
	echo "creation failed instead of falling back to a private mount" >&2
	cat "$tmp/unidentifiable.err" >&2
	exit 1
fi
[[ "$output" == "$tmp/volumes/${volume_name}-"* ]] || { echo "unverifiable shared mount was used: $output" >&2; exit 1; }
grep -qF 'created RAM disk identity could not be verified' "$tmp/unidentifiable.err" || {
	echo "unverifiable shared mount was replaced without the expected warning" >&2
	cat "$tmp/unidentifiable.err" >&2
	exit 1
}
grep -qF 'stays attached; eject it manually with diskutil eject /dev/disk42' "$tmp/unidentifiable.err" || {
	echo "unverifiable shared mount did not say how to eject the disk it left attached" >&2
	cat "$tmp/unidentifiable.err" >&2
	exit 1
}
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "a mount was ejected while verifying identity" >&2; exit 1; }
[[ -d "$mount_point" ]] || { echo "unverifiable shared mount disappeared" >&2; exit 1; }
unset MOCK_FAIL_FIELD

unmount_mock
unset CHORD_TEST_TMPDIR
uname() { printf 'Darwin\n'; }
MOCK_REPORTED_SHARED_MOUNT="$tmp/other-mount" main --runner "$tmp/bin/runner" >"$tmp/private.out" 2>"$tmp/private.err"
unset -f uname
private=
IFS= read -r -d '' private <"$tmp/private.out" || {
	echo "runner creation did not return a NUL-delimited private volume identity" >&2
	cat "$tmp/private.err" >&2
	exit 1
}
[[ "$private" == "$tmp/volumes/${volume_name}-"* && -d "$private" ]] || {
	echo "expected a newly created private mount: $private" >&2
	exit 1
}
proof="$(printf '%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" "$MOCK_PHYSICAL_STORE")"
cmp -s "$tmp/private.out" <(printf '%s\0%s\n' "$private" "$proof") || {
	echo "private volume identity did not match the newly attached device" >&2
	exit 1
}
[[ -z "$(ls -A "$owner_dir")" ]] || { echo "private ownership was persisted" >&2; exit 1; }
grep -qF "leaving ${mount_point} untouched and using ${private} instead" "$tmp/private.err" || {
	echo "verified private selection did not report the mount it used" >&2
	cat "$tmp/private.err" >&2
	exit 1
}

before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
if main --release-owned "$private" "" 2>"$tmp/refuse.err" ||
	MOCK_STORE_COUNT=2 main --release-owned "$private" "$proof" 2>"$tmp/refuse.err" ||
	MOCK_PHYSICAL_STORE=disk99 main --release-owned "$private" "$proof" 2>"$tmp/refuse.err" ||
	MOCK_REPORTED_MOUNT="$tmp/other-mount" main --release-owned "$private" "$proof" 2>"$tmp/refuse.err"; then
	echo "automatic release accepted missing proof or a changed mount or APFS store" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "a mismatched disk was ejected" >&2; exit 1; }
if MOCK_REPLACE_ON_EJECT_UUID=00000000-0000-4000-8000-000000000099 main --release-owned "$private" "$proof" 2>"$tmp/replaced.err"; then
	echo "automatic release did not detect a replacement after eject failed" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 1))" ]] || {
	echo "automatic release retried eject after the volume UUID changed" >&2
	exit 1
}
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
MOCK_EJECT_KEEPS_MOUNT=1 main --release-owned "$private" "$proof"
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$((before_eject + 2))" &&
	"$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/$MOCK_PHYSICAL_STORE" && -d "$mount_point" ]] || {
	echo "automatic release did not eject exactly the owned private device" >&2
	exit 1
}

printf 'keep shared mount\n' >"$mount_point/shared-file"
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
uname() { printf 'Darwin\n'; }
if ! CHORD_TEST_PRIVATE_RAMDISK=1 CHORD_TEST_TMPDIR="$mount_point" main --runner "$tmp/bin/runner" \
	>"$tmp/explicit-private.out" 2>"$tmp/explicit-private.err"; then
	unset -f uname
	echo "explicit private RAM disk selection failed" >&2
	cat "$tmp/explicit-private.err" >&2
	exit 1
fi
unset -f uname
explicit_private=
IFS= read -r -d '' explicit_private <"$tmp/explicit-private.out" || {
	echo "explicit private mode did not return an ownership frame" >&2
	cat "$tmp/explicit-private.err" >&2
	exit 1
}
[[ "$explicit_private" == "$tmp/volumes/${volume_name}-"* && "$explicit_private" != "$mount_point" ]] || {
	echo "explicit private mode reused the configured shared mount: $explicit_private" >&2
	exit 1
}
cmp -s "$tmp/explicit-private.out" <(printf '%s\0%s\n' "$explicit_private" "$proof") || {
	echo "explicit private mode returned incorrect ownership evidence" >&2
	exit 1
}
[[ "$(cat "$mount_point/shared-file")" == "keep shared mount" &&
	"$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" &&
	"$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == "$((before_attach + 1))" ]] || {
	echo "explicit private mode changed or ejected the shared mount" >&2
	exit 1
}
MOCK_EJECT_KEEPS_MOUNT=1 main --release-owned "$explicit_private" "$proof"
[[ "$(cat "$mount_point/shared-file")" == "keep shared mount" ]] || {
	echo "releasing the explicit private mount affected the shared mount" >&2
	exit 1
}

before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
if ! CHORD_TEST_PRIVATE_RAMDISK=1 CHORD_TEST_TMPDIR="$mount_point" main >"$tmp/direct.out" 2>"$tmp/direct.err" ||
	! cmp -s "$tmp/direct.out" <(printf '%s\n' "$mount_point"); then
	echo "direct helper call did not preserve configured temp selection" >&2
	cat "$tmp/direct.err" >&2
	exit 1
fi
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == "$before_attach" ]] || {
	echo "direct helper call created a private RAM disk" >&2
	exit 1
}

before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
uname() { printf 'Linux\n'; }
if ! CHORD_TEST_PRIVATE_RAMDISK=1 CHORD_TEST_TMPDIR="$mount_point" main --runner "$tmp/bin/runner" \
	>"$tmp/non-darwin.out" 2>"$tmp/non-darwin.err" ||
	! cmp -s "$tmp/non-darwin.out" <(printf '%s\n' "$mount_point"); then
	unset -f uname
	echo "non-Darwin runner did not preserve configured temp selection" >&2
	cat "$tmp/non-darwin.err" >&2
	exit 1
fi
unset -f uname
[[ "$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')" == "$before_attach" ]] || {
	echo "non-Darwin runner created a private RAM disk" >&2
	exit 1
}

before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
if ! CHORD_TEST_PRIVATE_RAMDISK=1 CHORD_TEST_TMPDIR="$mount_point" MOCK_FAIL_FIELD=DeviceNode \
	main --runner "$tmp/bin/runner" >"$tmp/private-unverified.out" 2>"$tmp/private-unverified.err" ||
	[[ "$(cat "$tmp/private-unverified.out")" != /tmp ]]; then
	echo "private mode did not fall back to an independently verified disk after identity failure" >&2
	cat "$tmp/private-unverified.err" >&2
	exit 1
fi
grep -qF 'could not create and verify a private APFS RAM disk' "$tmp/private-unverified.err" || {
	echo "identity failure did not explain the disk fallback" >&2
	cat "$tmp/private-unverified.err" >&2
	exit 1
}
grep -qF 'ownership of private RAM disk' "$tmp/private-unverified.err" || {
	echo "identity failure was treated as a successful private selection" >&2
	cat "$tmp/private-unverified.err" >&2
	exit 1
}
grep -qF 'it was not selected and remains mounted' "$tmp/private-unverified.err" || {
	echo "identity failure did not say the unselected disk remains mounted" >&2
	cat "$tmp/private-unverified.err" >&2
	exit 1
}
if grep -qE "using [^[:space:]]*${volume_name}-[0-9]+-[0-9]+ instead" "$tmp/private-unverified.err"; then
	echo "identity failure claimed to use a private disk it did not select" >&2
	cat "$tmp/private-unverified.err" >&2
	exit 1
fi
[[ "$(cat "$mount_point/shared-file")" == "keep shared mount" &&
	"$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || {
	echo "identity failure modified or ejected the shared mount" >&2
	exit 1
}

before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
if ! CHORD_TEST_PRIVATE_RAMDISK=1 CHORD_TEST_TMPDIR="$mount_point" MOCK_HDIUTIL_ATTACH_FAIL=1 \
	main --runner "$tmp/bin/runner" >"$tmp/private-create-failed.out" 2>"$tmp/private-create-failed.err" ||
	[[ "$(cat "$tmp/private-create-failed.out")" != /tmp ]]; then
	echo "private creation failure did not use a disk-backed fallback" >&2
	cat "$tmp/private-create-failed.err" >&2
	exit 1
fi
grep -qF 'could not create and verify a private APFS RAM disk' "$tmp/private-create-failed.err" || {
	echo "private creation failure did not explain the disk fallback" >&2
	cat "$tmp/private-create-failed.err" >&2
	exit 1
}
[[ "$(cat "$mount_point/shared-file")" == "keep shared mount" &&
	"$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || {
	echo "private creation failure modified or ejected the shared mount" >&2
	exit 1
}

reset_shared_fixture() {
	rm -rf "$MOCK_MOUNT" "$owner_dir"
	rm -f "$MOCK_MOUNTED_FILE"
	mkdir -p "$owner_dir"
	export MOCK_DEVICE="/dev/disk43s1"
	export MOCK_UUID="00000000-0000-4000-8000-000000000042"
	export MOCK_PARENT="disk43"
	export MOCK_PHYSICAL_STORE="disk42"
	export MOCK_INFO_FAIL=0 MOCK_INFO_FAIL_ONCE=0 MOCK_FAIL_FIELD="" MOCK_DEVICE_ATTACHED=1
	export MOCK_EJECT_FAIL=0 MOCK_EJECT_KEEPS_MOUNT=0 MOCK_REPLACE_ON_EJECT_UUID=""
	export MOCK_HDIUTIL_ATTACH_FAIL=0 MOCK_HDIUTIL_INFO_FAIL=0 MOCK_DF_FAIL_PATH=""
	export MOCK_MOUNT_FAIL=0 MOCK_MOUNT_UUID="" MOCK_MOUNT_CREATE_THEN_FAIL=0
	unset MOCK_DEVICE_MOUNT_POINT MOCK_DISK_FILESYSTEM MOCK_TMP_FILESYSTEM MOCK_REPORTED_MOUNT MOCK_REPORTED_SHARED_MOUNT || true
	TMPDIR="$tmp"
	export TMPDIR
	printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
	: >"$MOCK_MOUNT_LOG"
	: >"$MOCK_EJECT_LOG"
	: >"$MOCK_HDIUTIL_LOG"
}

write_shared_owner() {
	printf '%s\n%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" "$MOCK_PHYSICAL_STORE" >"$owner_file"
}

log_lines() {
	if [[ -f "$1" ]]; then
		wc -l <"$1" | tr -d ' '
	else
		printf '0\n'
	fi
}

# A failure to create the shared lock must never enter the shared-volume
# mutation path.
reset_shared_fixture
saved_owner_dir="$owner_dir"
saved_owner_file="$owner_file"
saved_tmpdir_lock_dir="$tmpdir_lock_dir"
lock_blocker="$tmp/owner-dir-blocker"
printf 'not a directory\n' >"$lock_blocker"
owner_dir="$lock_blocker"
owner_file="$owner_dir/test-tmpdir-owner"
tmpdir_lock_dir="$owner_dir/test-tmpdir.lock"
errexit_capture "$tmp/lock-unavailable.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" == 0 ]]; then
	:
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && ! -d "$mount_point" &&
	"$output" != "$mount_point" ]] || {
	echo "lock failure entered or selected the shared RAM disk" >&2
	cat "$tmp/lock-unavailable.err" >&2
	exit 1
}
grep -qF 'cannot acquire the shared temp-dir lock' "$tmp/lock-unavailable.err" || {
	echo "lock failure did not explain the independent fallback" >&2
	cat "$tmp/lock-unavailable.err" >&2
	exit 1
}
owner_dir="$saved_owner_dir"
owner_file="$saved_owner_file"
tmpdir_lock_dir="$saved_tmpdir_lock_dir"
rm -f "$lock_blocker"

# A lock with no published owner is never treated as stale.
mkdir "$tmpdir_lock_dir"
if acquire_tmpdir_lock 2>"$tmp/lock-owner-pending.err"; then
	echo "acquired a lock while another owner record was pending" >&2
	exit 1
fi
[[ -d "$tmpdir_lock_dir" && ! -e "$tmpdir_lock_dir/pid" ]] || {
	echo "reclaimed a lock before its owner was published" >&2
	exit 1
}
rmdir "$tmpdir_lock_dir"

# Shells without BASHPID must still publish and release a live process PID.
(
	unset BASHPID
	if ! acquire_tmpdir_lock; then
		echo "lock acquisition failed without BASHPID" >&2
		exit 1
	fi
	lock_owner="$(cat "$tmpdir_lock_dir/pid")"
	if [[ ! "$lock_owner" =~ ^[0-9]+$ ]] || ! kill -0 "$lock_owner" 2>/dev/null; then
		echo "lock owner PID is not a live process without BASHPID: $lock_owner" >&2
		exit 1
	fi
	release_tmpdir_lock
)
[[ ! -e "$tmpdir_lock_dir" ]] || {
	echo "lock release without BASHPID left the lock behind" >&2
	exit 1
}

# Concurrent stale-lock reapers must still serialize lock owners.
mkdir "$tmpdir_lock_dir"
printf '99999999\n' >"$tmpdir_lock_dir/pid"
lock_order="$tmp/lock-order"
lock_holder() {
	local name="$1"
	sleep() { /bin/sleep "$@"; }
	if ! acquire_tmpdir_lock; then
		return 1
	fi
	printf '%s-start\n' "$name" >>"$lock_order"
	sleep 0.05
	printf '%s-end\n' "$name" >>"$lock_order"
	release_tmpdir_lock
}
( lock_holder first ) &
first_lock_pid=$!
( lock_holder second ) &
second_lock_pid=$!
wait "$first_lock_pid"
wait "$second_lock_pid"
lock_order_actual="$(cat "$lock_order")"
if [[ "$lock_order_actual" != $'first-start\nfirst-end\nsecond-start\nsecond-end' &&
	"$lock_order_actual" != $'second-start\nsecond-end\nfirst-start\nfirst-end' ]]; then
	echo "concurrent stale-lock reapers overlapped: $lock_order_actual" >&2
	exit 1
fi
[[ ! -e "$tmpdir_lock_dir" && ! -e "${tmpdir_lock_dir}.reaper" ]] || {
	echo "stale-lock cleanup left a lock directory behind" >&2
	exit 1
}

# A persistent disk query failure makes the recorded owner unverifiable; it
# must not attach another shared RAM disk.
reset_shared_fixture
write_shared_owner
export MOCK_INFO_FAIL=1
export MOCK_DEVICE_ATTACHED=1
if output="$(resolve_darwin_tmpdir 2>"$tmp/recover-unverified.err")"; then
	:
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && ! -d "$mount_point" &&
	"$output" != "$mount_point" && -f "$owner_file" ]] || {
	echo "unverifiable owner state created or selected another shared RAM disk" >&2
	cat "$tmp/recover-unverified.err" >&2
	exit 1
}
grep -qF 'cannot verify the attached RAM volume' "$tmp/recover-unverified.err" || {
	echo "unverifiable owner state did not fail closed" >&2
	cat "$tmp/recover-unverified.err" >&2
	exit 1
}

# An attached, unmounted owned volume is remounted at the managed path instead
# of attaching another RAM disk.
reset_shared_fixture
write_shared_owner
errexit_capture "$tmp/recover.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	echo "unmounted owned volume was not recovered: $output" >&2
	cat "$tmp/recover.err" >&2
	exit 1
fi
[[ -d "$mount_point" && "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 ]] || {
	echo "unmounted recovery attached a new disk or did not create the mount" >&2
	exit 1
}
grep -qxF "$MOCK_DEVICE default $MOCK_MOUNT" "$MOCK_MOUNT_LOG" || {
	echo "unmounted recovery did not let diskutil mount recreate the standard path" >&2
	cat "$MOCK_MOUNT_LOG" >&2
	exit 1
}
[[ -f "$owner_file" ]] || { echo "recovery discarded the owner record" >&2; exit 1; }

# Only root can create directories under /Volumes, so recovery must not create
# the mount point itself.
reset_shared_fixture
write_shared_owner
chmod 555 "$tmp/volumes"
errexit_capture "$tmp/recover-readonly-parent.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	chmod 755 "$tmp/volumes"
	echo "recovery under a read-only parent did not restore the volume: $output" >&2
	cat "$tmp/recover-readonly-parent.err" >&2
	exit 1
fi
chmod 755 "$tmp/volumes"
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 ]] || { echo "recovery under a read-only parent attached a new disk" >&2; exit 1; }

# An empty unmounted directory at the managed path is mounted over explicitly.
reset_shared_fixture
write_shared_owner
mkdir -p "$mount_point"
errexit_capture "$tmp/recover-empty-dir.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	echo "empty unmounted directory was not recovered: $output" >&2
	cat "$tmp/recover-empty-dir.err" >&2
	exit 1
fi
grep -qxF "$MOCK_DEVICE -mountPoint $MOCK_MOUNT" "$MOCK_MOUNT_LOG" || {
	echo "empty unmounted directory recovery did not call diskutil mount -mountPoint" >&2
	cat "$MOCK_MOUNT_LOG" >&2
	exit 1
}
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 ]] || { echo "empty directory recovery attached a new disk" >&2; exit 1; }

# A failed mount over an existing directory keeps the owned volume attached:
# the directory would block a replacement disk anyway.
reset_shared_fixture
write_shared_owner
mkdir -p "$mount_point"
export MOCK_MOUNT_FAIL=1 MOCK_TMP_FILESYSTEM=tmpfs
errexit_capture "$tmp/recover-empty-dir-fail.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$tmp" ]]; then
	echo "failed mount over an empty directory did not fall back: $output" >&2
	cat "$tmp/recover-empty-dir-fail.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_EJECT_LOG")" == 0 && "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && -f "$owner_file" && -d "$mount_point" ]] || {
	echo "failed mount over an empty directory ejected, replaced, or forgot the owned volume" >&2
	cat "$tmp/recover-empty-dir-fail.err" >&2
	exit 1
}
grep -qF 'leaving the volume attached' "$tmp/recover-empty-dir-fail.err" || {
	echo "failed mount over an empty directory was not explained" >&2
	cat "$tmp/recover-empty-dir-fail.err" >&2
	exit 1
}

# Without an owner record, an empty unmounted directory blocks creation of the
# shared disk instead of letting Disk Arbitration mount it somewhere else.
reset_shared_fixture
mkdir -p "$mount_point"
export MOCK_TMP_FILESYSTEM=tmpfs
errexit_capture "$tmp/empty-dir-no-owner.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$tmp" ]]; then
	echo "empty unmounted directory without an owner did not fall back: $output" >&2
	cat "$tmp/empty-dir-no-owner.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && "$(log_lines "$MOCK_MOUNT_LOG")" == 0 && -d "$mount_point" ]] || {
	echo "empty unmounted directory without an owner was mounted, replaced, or removed" >&2
	exit 1
}
grep -qF 'exists but is not a mounted volume' "$tmp/empty-dir-no-owner.err" || {
	echo "empty unmounted directory fallback was not explained" >&2
	cat "$tmp/empty-dir-no-owner.err" >&2
	exit 1
}

# A failed mount ejects the stale owned volume before creating a fresh one.
reset_shared_fixture
write_shared_owner
export MOCK_MOUNT_FAIL=1
errexit_capture "$tmp/recover-eject.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	echo "failed recovery did not eject and recreate: $output" >&2
	cat "$tmp/recover-eject.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 1 ]] || { echo "stale volume was not recreated once" >&2; exit 1; }
[[ "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/disk42" ]] || {
	echo "failed recovery did not eject the stale physical store" >&2
	exit 1
}
[[ -f "$owner_file" && -d "$mount_point" ]] || { echo "recreated volume lost its mount or owner" >&2; exit 1; }

# A failed mount with a failed eject falls back without attaching another disk.
reset_shared_fixture
write_shared_owner
export MOCK_MOUNT_FAIL=1 MOCK_EJECT_FAIL=1 MOCK_TMP_FILESYSTEM=tmpfs
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/recover-cleanup.err")" || [[ "$output" != "$tmp" ]]; then
	echo "failed mount cleanup did not fall back to the independent disk temp dir: $output" >&2
	cat "$tmp/recover-cleanup.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 ]] || { echo "failed cleanup still attached a new disk" >&2; exit 1; }
[[ -f "$owner_file" ]] || { echo "failed cleanup discarded the owner record" >&2; exit 1; }

# If another process mounts the path while mount fails, recheck before reuse.
reset_shared_fixture
write_shared_owner
export MOCK_MOUNT_CREATE_THEN_FAIL=1
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/mount-race.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "concurrent mount was not rechecked and reused: $output" >&2
	cat "$tmp/mount-race.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && "$(log_lines "$MOCK_EJECT_LOG")" == 0 ]] || {
	echo "concurrent mount caused eject or attach" >&2
	exit 1
}

# If mounting succeeds but exposes a different volume UUID, never accept or
# eject it: leave it untouched and fall back.
reset_shared_fixture
write_shared_owner
export MOCK_MOUNT_UUID="00000000-0000-4000-8000-000000000099" MOCK_TMP_FILESYSTEM=tmpfs
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/mount-wrong-uuid.err")" || [[ "$output" != "$tmp" ]]; then
	echo "mounted UUID mismatch was accepted instead of falling back: $output" >&2
	cat "$tmp/mount-wrong-uuid.err" >&2
	exit 1
fi
[[ -d "$mount_point" && "$(log_lines "$MOCK_EJECT_LOG")" == 0 && "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 ]] || {
	echo "mounted UUID mismatch was ejected or replaced" >&2
	exit 1
}

# An owner record that no longer matches the attached volume is not remounted;
# creation replaces the stale record.
reset_shared_fixture
write_shared_owner
MOCK_UUID="00000000-0000-4000-8000-000000000099"
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
export MOCK_UUID="00000000-0000-4000-8000-000000000042"
errexit_capture "$tmp/recover-mismatch.err" resolve_darwin_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	echo "mismatched attached volume prevented fresh creation: $output" >&2
	cat "$tmp/recover-mismatch.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_MOUNT_LOG")" == 0 && "$(log_lines "$MOCK_HDIUTIL_LOG")" == 1 ]] || {
	echo "mismatched attached volume was mounted or not replaced" >&2
	exit 1
}

# Destroy also cleans an attached-but-unmounted owned volume.
reset_shared_fixture
write_shared_owner
mkdir -p "$mount_point"
destroy_owned_ram_disk
[[ ! -e "$owner_file" && -d "$mount_point" && "$(tail -n 1 "$MOCK_EJECT_LOG")" == "/dev/disk42" ]] || {
	echo "destroy did not eject the unmounted owned volume without removing its mountpoint" >&2
	exit 1
}

# Destroy refuses an unmounted volume whose UUID changed, even if its mount
# point is absent.
reset_shared_fixture
write_shared_owner
MOCK_UUID="00000000-0000-4000-8000-000000000099"
printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
if destroy_owned_ram_disk 2>"$tmp/destroy-unmounted-mismatch.err"; then
	echo "destroy accepted a mismatched unmounted volume" >&2
	exit 1
fi
[[ -f "$owner_file" && "$(log_lines "$MOCK_EJECT_LOG")" == 0 ]] || {
	echo "destroy ejected or forgot a mismatched unmounted volume" >&2
	exit 1
}

# --ensure returns only a verified memory-backed directory on Darwin.
reset_shared_fixture
write_shared_owner
mkdir -p "$mount_point"
: >"$MOCK_MOUNTED_FILE"
uname() { printf 'Darwin\n'; }
export MOCK_DISK_FILESYSTEM="/dev/disk42s1"
if ! output="$(ensure_tmpdir 2>"$tmp/ensure-reuse.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "ensure did not accept a verified mounted RAM volume: $output" >&2
	cat "$tmp/ensure-reuse.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && "$(log_lines "$MOCK_EJECT_LOG")" == 0 ]] || {
	echo "ensure touched a mounted RAM volume" >&2
	exit 1
}

# --ensure recovers an unmounted owned volume.
reset_shared_fixture
write_shared_owner
mkdir -p "$mount_point"
export MOCK_DISK_FILESYSTEM="/dev/disk42s1"
errexit_capture "$tmp/ensure-recover.err" ensure_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" != 0 ]] || [[ "$output" != "$mount_point" ]]; then
	echo "ensure did not recover an unmounted owned volume: $output" >&2
	cat "$tmp/ensure-recover.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 0 && "$(log_lines "$MOCK_MOUNT_LOG")" == 1 ]] || {
	echo "ensure recovery did not remount the owned volume" >&2
	exit 1
}

# --ensure creates and records a new RAM disk.
reset_shared_fixture
rm -f "$owner_file"
export MOCK_DISK_FILESYSTEM="/dev/disk42s1"
if ! output="$(ensure_tmpdir 2>"$tmp/ensure-create.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "ensure did not create a verified RAM disk: $output" >&2
	cat "$tmp/ensure-create.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_HDIUTIL_LOG")" == 1 && -f "$owner_file" ]] || {
	echo "ensure creation did not attach and record ownership" >&2
	exit 1
}

# --ensure fails closed when the mounted filesystem is not memory-backed.
reset_shared_fixture
mkdir -p "$mount_point"
: >"$MOCK_MOUNTED_FILE"
export MOCK_DISK_FILESYSTEM="/dev/mockdisk"
if output="$(ensure_tmpdir 2>"$tmp/ensure-disk.err")"; then
	echo "ensure accepted a disk-backed filesystem: $output" >&2
	exit 1
elif [[ -n "$output" ]]; then
	echo "ensure emitted a directory on failure: $output" >&2
	exit 1
fi
grep -qF 'not a verified memory-backed filesystem' "$tmp/ensure-disk.err" || {
	echo "ensure disk failure was not explicit" >&2
	cat "$tmp/ensure-disk.err" >&2
	exit 1
}

# --ensure fails closed when a live process holds the shared lock.
reset_shared_fixture
mkdir -p "$tmpdir_lock_dir"
printf '%s\n' "$$" >"$tmpdir_lock_dir/pid"
errexit_capture "$tmp/ensure-locked.err" ensure_tmpdir
output="$errexit_output"
if [[ "$errexit_rc" == 0 ]]; then
	echo "ensure ignored a live lock: $output" >&2
	exit 1
elif [[ -n "$output" ]]; then
	echo "ensure emitted a directory while locked: $output" >&2
	exit 1
fi
rm -rf "$tmpdir_lock_dir"
unset -f uname

# --ensure fails closed when creation cannot attach a RAM disk.
reset_shared_fixture
uname() { printf 'Darwin\n'; }
export MOCK_HDIUTIL_ATTACH_FAIL=1
if output="$(ensure_tmpdir 2>"$tmp/ensure-attach-fail.err")"; then
	echo "ensure succeeded after attach failure: $output" >&2
	exit 1
elif [[ -n "$output" || -d "$mount_point" ]]; then
	echo "ensure attach failure left a selected or mounted directory" >&2
	exit 1
fi
unset -f uname

# --ensure on Linux validates only an existing tmpfs-backed directory and never
# invokes macOS disk tools.
reset_shared_fixture
export MOCK_RAM_AVAILABLE=2097152
before_mount="$(log_lines "$MOCK_MOUNT_LOG")"
before_eject="$(log_lines "$MOCK_EJECT_LOG")"
uname() { printf 'Linux\n'; }
if ! output="$(CHORD_TEST_TMPDIR="$MOCK_RAM_DIR" ensure_tmpdir 2>"$tmp/ensure-linux.err")" || [[ "$output" != "$MOCK_RAM_DIR" ]]; then
	echo "Linux ensure rejected a verified tmpfs directory: $output" >&2
	cat "$tmp/ensure-linux.err" >&2
	exit 1
fi
if output="$(CHORD_TEST_TMPDIR="$tmp" ensure_tmpdir 2>"$tmp/ensure-linux-disk.err")"; then
	echo "Linux ensure accepted a disk-backed directory: $output" >&2
	exit 1
elif [[ -n "$output" ]]; then
	echo "Linux ensure emitted a directory on failure: $output" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_MOUNT_LOG")" == "$before_mount" && "$(log_lines "$MOCK_EJECT_LOG")" == "$before_eject" ]] || {
	echo "Linux ensure invoked disk tools" >&2
	exit 1
}
unset -f uname

# Normal selection recovers the managed macOS path when it is configured but
# missing, and --existing never creates or mounts.
reset_shared_fixture
write_shared_owner
uname() { printf 'Darwin\n'; }
if ! output="$(CHORD_TEST_TMPDIR="$mount_point" main 2>"$tmp/managed-main.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "managed CHORD_TEST_TMPDIR was not recovered: $output" >&2
	cat "$tmp/managed-main.err" >&2
	exit 1
fi
[[ "$(log_lines "$MOCK_MOUNT_LOG")" == 1 ]] || { echo "managed selection did not mount the owned volume" >&2; exit 1; }
rm -rf "$mount_point"
if output="$(CHORD_TEST_TMPDIR="$mount_point" main --existing)"; then
	:
fi
[[ -z "$output" && ! -d "$mount_point" ]] || {
	echo "--existing created or returned a missing directory" >&2
	exit 1
}
unset -f uname

# Run the script as its own process, the way make test-fast does, so the shell
# that runs main applies errexit to the lock fallback with the real disk tools.
if [[ "$(command uname -s)" == Darwin ]]; then
	process_repo="$tmp/process-repo"
	process_home="$tmp/process-home"
	process_lock="$process_home/Library/Caches/chord-test-tmpdir/test-tmpdir.lock"
	mkdir -p "$process_repo/scripts" "$process_lock" "$tmp/process-bin"
	cp "$repo_root/scripts/test_tmpdir.sh" "$process_repo/scripts/"
	cp "$tmp/bin/sleep" "$tmp/process-bin/sleep"
	printf '%s\n' "$$" >"$process_lock/pid"
	run_script_process() {
		env -u CHORD_TEST_TMPDIR -u CHORD_TEST_PRIVATE_RAMDISK HOME="$process_home" TMPDIR="$tmp" \
			PATH="$tmp/process-bin:/usr/bin:/bin:/usr/sbin:/sbin" "$BASH" "$process_repo/scripts/test_tmpdir.sh" "$@"
	}
	set +e
	output="$(run_script_process 2>"$tmp/process-lock.err")"
	process_rc=$?
	set -e
	[[ "$process_rc" == 0 && -n "$output" && "$output" != /Volumes/ChordTestRam ]] &&
		grep -qF 'another process is updating' "$tmp/process-lock.err" || {
		echo "script process did not fall back while the shared lock was held: rc=$process_rc output=$output" >&2
		cat "$tmp/process-lock.err" >&2
		exit 1
	}
	set +e
	output="$(run_script_process --ensure 2>"$tmp/process-ensure-lock.err")"
	process_rc=$?
	set -e
	[[ "$process_rc" == 1 && -z "$output" ]] &&
		grep -qF 'temp-dir lock unavailable' "$tmp/process-ensure-lock.err" || {
		echo "script process --ensure did not fail closed while the shared lock was held: rc=$process_rc output=$output" >&2
		cat "$tmp/process-ensure-lock.err" >&2
		exit 1
	}
	[[ -d "$process_lock" && "$(cat "$process_lock/pid")" == "$$" ]] || {
		echo "script process disturbed a live lock" >&2
		exit 1
	}
fi

echo "Chord tempdir reuse and ownership tests passed"
