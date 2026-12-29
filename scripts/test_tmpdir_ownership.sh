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
		printf 'mock plist for %s\n' "$3"
		;;
	erasevolume)
		mkdir -p "$(dirname "$MOCK_MOUNT")/$3"
		printf '%s\n%s\n%s\n' "$MOCK_DEVICE" "$MOCK_UUID" "$MOCK_PARENT" >"$MOCK_DEVICE_FILE"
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
		rmdir "$MOCK_MOUNT"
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
		images.0.system-entities) printf '2\n' ;;
		images.0.system-entities.0.dev-entry) printf '/dev/disk47\n' ;;
		images.0.system-entities.1.dev-entry) printf '/dev/disk48\n' ;;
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
if [[ "${MOCK_FAIL_FIELD_ONCE:-}" == "$2" && ! -e "$MOCK_FAIL_FIELD_MARK" ]]; then
	: >"$MOCK_FAIL_FIELD_MARK"
	echo "transient plist failure" >&2
	exit 1
fi
[[ "${MOCK_FAIL_FIELD:-}" != "$2" ]] || exit 1
case "$2" in
	MountPoint)
		if [[ "$path" == "$MOCK_MOUNT" ]]; then
			printf '%s\n' "${MOCK_REPORTED_SHARED_MOUNT:-$path}"
		else
			printf '%s\n' "${MOCK_REPORTED_MOUNT:-$path}"
		fi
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
export MOCK_EJECT_LOG="$tmp/eject.log"
export MOCK_HDIUTIL_LOG="$tmp/hdiutil.log"
export MOCK_INFO_FAIL_MARK="$tmp/info-fail-mark"
export MOCK_FAIL_FIELD_MARK="$tmp/plutil-fail-mark"
export MOCK_DEVICE="/dev/disk43s1"
export MOCK_UUID="00000000-0000-4000-8000-000000000042"
export MOCK_PARENT="disk43"
export MOCK_PHYSICAL_STORE="disk42"
export HOME="$tmp/home"
: >"$MOCK_EJECT_LOG"
: >"$MOCK_HDIUTIL_LOG"

source "$repo_root/scripts/test_tmpdir.sh"
mount_point="$MOCK_MOUNT"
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

rmdir "$mount_point"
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
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/unwritable.err")" || [[ "$output" != "$mount_point" ]]; then
	echo "creation dropped a mount it created when the owner record could not be written: $output" >&2
	exit 1
fi
grep -qF 'ownership could not be recorded' "$tmp/unwritable.err" || {
	echo "unwritable owner record was kept silently" >&2
	cat "$tmp/unwritable.err" >&2
	exit 1
}
grep -qF "eject it manually with diskutil eject /dev/disk42" "$tmp/unwritable.err" || {
	echo "record-less mount warning does not say how to eject it" >&2
	cat "$tmp/unwritable.err" >&2
	exit 1
}
[[ "$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')" == "$before_eject" ]] || { echo "record-less mount was ejected" >&2; exit 1; }
[[ ! -e "$owner_file" ]] || { echo "unwritable owner record path produced a record" >&2; exit 1; }
rm -f "$owner_dir"
mkdir -p "$owner_dir"

rmdir "$mount_point"
MOCK_PHYSICAL_STORE="disk99"
export MOCK_PHYSICAL_STORE
MOCK_EJECT_KEEPS_MOUNT=1
export MOCK_EJECT_KEEPS_MOUNT
before_eject="$(wc -l <"$MOCK_EJECT_LOG" | tr -d ' ')"
before_attach="$(wc -l <"$MOCK_HDIUTIL_LOG" | tr -d ' ')"
if ! output="$(resolve_darwin_tmpdir 2>"$tmp/impostor.err")"; then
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
rmdir "$mount_point"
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

rmdir "$mount_point"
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

echo "Chord tempdir reuse and ownership tests passed"
