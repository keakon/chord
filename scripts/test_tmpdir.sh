#!/usr/bin/env bash
# Resolve a memory-backed temp directory for local test runs.
#
# The Go test suite is dominated by durable writes: every persistence write does
# an fsync, which on a real disk costs milliseconds and cannot be hidden by
# parallelism. Pointing TMPDIR at a memory-backed filesystem keeps the same code
# paths and durability semantics while removing that latency.
#
# Selection order:
#   1. $CHORD_TEST_TMPDIR
#   2. .chord/test-tmpdir (repo-local, untracked) — first non-empty, non-comment line
#   3. platform default: /dev/shm on Linux; a reused-or-created APFS RAM disk on macOS
# On macOS, a missing managed mount restores an attached-but-unmounted owned RAM
# volume before creating another one. Linux never mounts or formats a filesystem.
# Automatically selected RAM volumes require min(1 GiB, one quarter of volume
# capacity) free; when supplied, the runner reclaims owned work before disk fallback.
#
# Prints the chosen directory, or nothing when no memory-backed filesystem is
# available. Low-space resolution fails when no independent usable disk path is
# available. Windows has no built-in memory filesystem and Go ignores TMPDIR
# there; point TMP or TEMP at a RAM disk or fast SSD instead (see CONTRIBUTING.md).
#
# Usage:
#   scripts/test_tmpdir.sh            # print the directory to use
#   scripts/test_tmpdir.sh --existing # print an existing configured directory without probing or creating one
#   scripts/test_tmpdir.sh --ensure   # print a verified RAM-backed directory; never fall back to disk
#   scripts/test_tmpdir.sh --destroy  # tear down the macOS RAM disk this may create, mounted or attached
#   scripts/test_tmpdir.sh --release DIR  # manually release an unused private RAM disk
#   scripts/test_tmpdir.sh --runner PATH  # reclaim work; append NUL + identity only for a new private volume

set -euo pipefail

volume_name="ChordTestRam"
# 4 GiB expressed in 512-byte sectors, the unit `ram://` expects. Sized for a
# cold Go build cache, where the build work dir holds every compiled package
# archive and can exceed 1 GiB. The disk is sparse, so only written data is
# backed by memory.
size_sectors=$((4 * 1024 * 1024 * 1024 / 512))
mount_point="/Volumes/${volume_name}"
owner_dir="${HOME:-}/Library/Caches/chord-test-tmpdir"
owner_file="${owner_dir}/test-tmpdir-owner"
tmpdir_lock_dir="${owner_dir}/test-tmpdir.lock"
tmpdir_lock_held=0
tmpdir_lock_owner_pid=""

# usable reports whether dir can back TMPDIR for go test: it must exist, be
# writable, and allow executing files, because Go builds the test binary inside
# TMPDIR and execs it. A noexec mount (the default inside containers, and often
# for /dev/shm) is writable but fails there with "fork/exec ...: permission
# denied".
usable() {
	local dir="${1:-}"
	[[ -n "$dir" && -d "$dir" && -w "$dir" ]] || return 1
	local probe ok=1
	probe="$(mktemp "${dir%/}/chord-exec-probe.XXXXXX" 2>/dev/null)" || return 1
	if (set +e; printf '#!/bin/sh\nexit 0\n' >"${probe}" && chmod +x "${probe}" && "${probe}") >/dev/null 2>&1; then
		ok=0
	fi
	rm -f "${probe}"
	return "${ok}"
}

existing_tmpdir() {
	local dir repo_root conf configured
	if [[ -n "${CHORD_TEST_TMPDIR:-}" && -d "${CHORD_TEST_TMPDIR}" && -r "${CHORD_TEST_TMPDIR}" && -x "${CHORD_TEST_TMPDIR}" ]]; then
		printf '%s\n' "${CHORD_TEST_TMPDIR}"
		return 0
	fi
	repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
	conf="${repo_root}/.chord/test-tmpdir"
	if [[ -f "${conf}" ]]; then
		configured="$(grep -vE '^[[:space:]]*(#|$)' "${conf}" | head -n1 | tr -d '[:space:]' || true)"
		if [[ -n "${configured}" && -d "${configured}" && -r "${configured}" && -x "${configured}" ]]; then
			printf '%s\n' "${configured}"
			return 0
		fi
	fi
	case "$(uname -s)" in
		Linux)
			[[ -d /dev/shm && -r /dev/shm && -x /dev/shm ]] && printf '%s\n' /dev/shm
			;;
		Darwin)
			[[ -d "${mount_point}" && -r "${mount_point}" && -x "${mount_point}" ]] && printf '%s\n' "${mount_point}"
			;;
	esac
	return 0
}

# volume_stats prints the filesystem, capacity, and available space in 1K
# blocks. POSIX df output keeps these columns fixed with -P, including on macOS.
volume_stats() {
	local dir="$1" output
	output="$(df -Pk "${dir}" 2>/dev/null)" || return 1
	awk '
		NR == 2 && NF >= 5 && $1 != "" && $2 ~ /^[0-9]+$/ && $2 > 0 && $4 ~ /^[0-9]+$/ {
			print $1 "\t" $2 "\t" $4
			found = 1
			exit
		}
		END {
			if (!found) {
				exit 1
			}
		}
	' <<<"${output}"
}

# volume_has_space applies min(1 GiB, one quarter of the volume capacity).
# df -Pk reports 1K blocks, so round the quarter up to avoid accepting a value
# that is below the mathematical threshold.
volume_has_space() {
	local stats="$1" filesystem capacity available threshold
	IFS=$'\t' read -r filesystem capacity available <<<"${stats}"
	[[ "${capacity}" =~ ^[0-9]+$ && "${available}" =~ ^[0-9]+$ ]] || return 2
	(( capacity > 0 )) || return 2
	threshold=$((capacity / 4 + (capacity % 4 != 0)))
	if (( threshold > 1024 * 1024 )); then
		threshold=$((1024 * 1024))
	fi
	(( available >= threshold ))
}

is_memory_filesystem() {
	local filesystem
	filesystem="$(tr '[:upper:]' '[:lower:]' <<<"$1")"
	case "${filesystem}" in
		tmpfs | ramfs | shm | shmfs | devtmpfs) return 0 ;;
		/dev/disk*)
			if [[ "$(uname -s)" == Darwin ]]; then
				is_darwin_ram_image "${filesystem}"
				return $?
			fi
			;;
	esac
	return 1
}

# APFS volumes on RAM and file-backed images both look like ordinary block
# devices in df. hdiutil lists the synthesized disks with the backing image.
is_darwin_ram_image() {
	local device="$1" disk info count origin entities entry i j
	[[ "${device}" =~ ^/dev/disk[0-9]+(s[0-9]+)*$ ]] || return 1
	disk="${device%%s[0-9]*}"
	info="$(retry_capture hdiutil info -plist)" || return 2
	count="$(extract_plist_field "${info}" images raw -expect array)" || return 2
	for ((i = 0; i < count; i++)); do
		origin="$(extract_plist_field "${info}" "images.${i}.image-path" raw -expect string)" || return 2
		[[ "${origin}" == ram://* ]] || continue
		entities="$(extract_plist_field "${info}" "images.${i}.system-entities" raw -expect array)" || return 2
		for ((j = 0; j < entities; j++)); do
			entry="$(extract_plist_field "${info}" "images.${i}.system-entities.${j}.dev-entry" raw -expect string)" || return 2
			[[ "${entry%%s[0-9]*}" == "${disk}" ]] && return 0
		done
	done
	return 1
}

disk_tmpdir() {
	local ram_dir="$1" ram_filesystem="$2" candidate candidate_stats candidate_filesystem
	for candidate in /tmp "${TMPDIR:-}"; do
		[[ -n "${candidate}" && -d "${candidate}" ]] || continue
		[[ "${candidate}" != "${ram_dir}" ]] || continue
		candidate_stats="$(volume_stats "${candidate}")" || continue
		IFS=$'\t' read -r candidate_filesystem _ _ <<<"${candidate_stats}"
		[[ "${candidate_filesystem}" != "${ram_filesystem}" ]] || continue
		volume_has_space "${candidate_stats}" || continue
		if is_memory_filesystem "${candidate_filesystem}"; then
			continue
		elif [[ $? != 1 ]]; then
			echo "warning: could not determine whether ${candidate} is RAM-backed; skipping it" >&2
			continue
		fi
		usable "${candidate}" || continue
		printf '%s\n' "${candidate}"
		return 0
	done

	echo "error: no writable, executable disk temp directory with sufficient free space is available independently of ${ram_dir}; checked TMPDIR and /tmp" >&2
	return 1
}

# Reclaim only runner-owned work, then recheck before falling back. The script
# never removes files from an automatically discovered temp volume itself.
resolve_auto_tmpdir() {
	local ram_dir="$1" runner="${2:-}" ram_stats ram_filesystem current_stats current_filesystem
	ram_stats="$(volume_stats "${ram_dir}")" || {
		echo "error: cannot measure free space on automatic RAM temp dir ${ram_dir}; refusing to reclaim work or guess an independent fallback" >&2
		return 1
	}
	IFS=$'\t' read -r ram_filesystem _ _ <<<"${ram_stats}"
	if volume_has_space "${ram_stats}"; then
		if usable "${ram_dir}"; then
			printf '%s\n' "${ram_dir}"
			return 0
		fi
		echo "warning: ${ram_dir} has sufficient space but is not a usable test temp dir" >&2
		disk_tmpdir "${ram_dir}" "${ram_filesystem}"
		return $?
	fi

	echo "warning: ${ram_dir} has less than min(1 GiB, one quarter of volume capacity) available" >&2
	if [[ -n "${runner}" ]]; then
		if [[ -x "${runner}" ]]; then
			if ! "${runner}" --reclaim-work "${ram_dir}" >/dev/null; then
				echo "warning: test-runner could not reclaim work under ${ram_dir}; checking available space again" >&2
			fi
			if current_stats="$(volume_stats "${ram_dir}")"; then
				IFS=$'\t' read -r current_filesystem _ _ <<<"${current_stats}"
				if [[ "${current_filesystem}" != "${ram_filesystem}" ]]; then
					echo "error: ${ram_dir} changed filesystems while reclaiming work; refusing an unverified temp selection" >&2
					return 1
				fi
				if volume_has_space "${current_stats}"; then
					if usable "${ram_dir}"; then
						printf '%s\n' "${ram_dir}"
						return 0
					fi
					echo "warning: ${ram_dir} has sufficient space but is not a usable test temp dir after work reclamation" >&2
				fi
			else
				echo "error: could not remeasure free space on ${ram_dir} after work reclamation; refusing an unverified fallback" >&2
				return 1
			fi
		else
			echo "warning: test-runner ${runner} is not executable; skipping work reclamation" >&2
		fi
	fi

	disk_tmpdir "${ram_dir}" "${ram_filesystem}"
}

# retry_capture runs "$@" until it exits zero and prints only that run's
# stdout. macOS disk tools round-trip through system daemons, and even their
# spawn can fail once while the machine is under load — the same one-shot
# flake class GitHub documents for hdiutil (actions/runner-images#7522). A
# single hiccup must not flip a decision, so failed attempts are retried
# briefly; each attempt's stderr is set aside and printed only when every
# attempt has failed, keeping expected probe noise out of callers that capture
# stderr while leaving real breakage diagnosable.
retry_capture() {
	local attempt out err rc=1
	err="$(mktemp)" || return 1
	for attempt in 1 2 3; do
		if out="$("$@" 2>"${err}")"; then
			rm -f "${err}"
			printf '%s\n' "${out}"
			return 0
		else
			# $? must be read inside the else branch: after a bare if/fi whose
			# condition failed, the compound command's own status resets to 0.
			rc=$?
		fi
		[[ "${attempt}" -lt 3 ]] && sleep 0.25
	done
	cat "${err}" >&2
	rm -f "${err}"
	return "${rc}"
}

# Open stdin inside each retry; a failed plutil call may have consumed it.
extract_plist_field() {
	local info="$1" field="$2" format="$3"
	shift 3
	plutil -extract "${field}" "${format}" "$@" -o - - <<<"${info}"
}

device_node_present() {
	[[ -e "$1" ]]
}

directory_is_empty() {
	[[ -d "$1" && ! -L "$1" && -r "$1" && -x "$1" ]] || return 1
	(
		shopt -s nullglob dotglob
		local entries=("$1"/*)
		[[ "${#entries[@]}" -eq 0 ]]
	)
}

# path_is_mount_point reports whether dir is the root of a mounted filesystem:
# 0 when it is, 1 when it lives on its parent's filesystem, and 2 when either
# device cannot be read. diskutil info fails for an ordinary directory, so this
# separates an unmounted directory from an unverifiable mount state.
path_is_mount_point() {
	local dir="${1%/}" dir_device parent_device
	[[ -n "${dir}" && "${dir}" == /* ]] || return 2
	dir_device="$(stat -f %d "${dir}" 2>/dev/null)" || return 2
	parent_device="$(stat -f %d "${dir%/*}/" 2>/dev/null)" || return 2
	[[ "${dir_device}" =~ ^[0-9]+$ && "${parent_device}" =~ ^[0-9]+$ ]] || return 2
	[[ "${dir_device}" != "${parent_device}" ]]
}

mounted_identity() {
	local dir="${1:-${mount_point}}"
	[[ -d "${dir}" ]] || return 1
	local info mount device uuid parent mount_check=0
	path_is_mount_point "${dir}" || mount_check=$?
	if [[ "${mount_check}" != 0 ]]; then
		return "${mount_check}"
	fi
	info="$(retry_capture diskutil info -plist "${dir}")" || return 2
	mount="$(retry_capture extract_plist_field "${info}" MountPoint raw)" || return 2
	[[ "${mount}" == "${dir}" ]] || return 1
	device="$(retry_capture extract_plist_field "${info}" DeviceNode raw)" || return 2
	uuid="$(retry_capture extract_plist_field "${info}" VolumeUUID raw)" || return 2
	parent="$(retry_capture extract_plist_field "${info}" ParentWholeDisk raw)" || return 2
	[[ "${device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 2
	[[ ${#uuid} -eq 36 && "${uuid}" =~ ^[[:xdigit:]-]+$ ]] || return 2
	[[ "${parent}" =~ ^disk[0-9]+$ ]] || return 2
	printf '%s\n%s\n%s\n' "${device}" "${uuid}" "${parent}"
}

# physical_stores_of prints the APFS physical store list of a whole-disk
# container. Both the disk query and the plist extraction go through
# retry_capture: a one-shot failure here used to read as "the mount is not
# backed by this run's disk" and silently derailed creation or destruction.
physical_stores_of() {
	local parent="${1:-}" info
	info="$(retry_capture diskutil info -plist "/dev/${parent}")" || return 1
	retry_capture extract_plist_field "${info}" APFSPhysicalStores json -expect array
}

# APFS puts a formatted RAM disk's volume in a synthesized container: the
# attached device (diskN) is the container's physical store, while the mounted
# volume reports diskN+1 as its parent. Verify that relationship instead of
# requiring the two identifiers to match.
parent_has_physical_store() {
	local parent="${1:-}" device="${2:-}" stores
	[[ "${parent}" =~ ^disk[0-9]+$ && "${device}" =~ ^disk[0-9]+$ ]] || return 2
	stores="$(physical_stores_of "${parent}")" || return 2
	printf '%s' "${stores}" | grep -Eq "\"APFSPhysicalStore\"[[:space:]]*:[[:space:]]*\"${device}\""
}

release_tmpdir_lock() {
	if [[ "${tmpdir_lock_held}" == 1 ]]; then
		local pid=""
		if [[ -f "${tmpdir_lock_dir}/pid" && ! -L "${tmpdir_lock_dir}/pid" ]]; then
			IFS= read -r pid <"${tmpdir_lock_dir}/pid" || true
		fi
		if [[ -n "${pid}" && "${pid}" == "${tmpdir_lock_owner_pid}" ]]; then
			rm -f "${tmpdir_lock_dir}/pid"
			rmdir "${tmpdir_lock_dir}" 2>/dev/null || true
		fi
		tmpdir_lock_held=0
		tmpdir_lock_owner_pid=""
	fi
}

# acquire_tmpdir_lock serializes mount, recovery, creation, and destruction of
# the shared volume across Chord sessions. It returns 1 when the owner directory
# cannot host a lock and 2 when another live process keeps the lock.
acquire_tmpdir_lock() {
	[[ -n "${owner_dir}" && ! -L "${owner_dir}" ]] || return 1
	mkdir -p "${owner_dir}" 2>/dev/null || return 1
	chmod 700 "${owner_dir}" 2>/dev/null || return 1
	local attempts=0 pid can_reclaim=0 owner_pid owner_pid_file reaper_lock_dir
	reaper_lock_dir="${tmpdir_lock_dir}.reaper"
	owner_pid_file="$(mktemp "${owner_dir}/.test-tmpdir-lock.XXXXXX")" || return 1
	if [[ -n "${BASHPID:-}" ]]; then
		owner_pid="${BASHPID}"
		if ! printf '%s\n' "${owner_pid}" >"${owner_pid_file}"; then
			rm -f "${owner_pid_file}"
			return 1
		fi
	else
		# macOS ships Bash 3.2, which lacks BASHPID.
		if ! sh -c 'printf "%s\n" "${PPID}" >"$1"' _ "${owner_pid_file}"; then
			rm -f "${owner_pid_file}"
			return 1
		fi
		if ! IFS= read -r owner_pid <"${owner_pid_file}" || [[ ! "${owner_pid}" =~ ^[0-9]+$ ]]; then
			rm -f "${owner_pid_file}"
			return 1
		fi
	fi
	while ! mkdir "${tmpdir_lock_dir}" 2>/dev/null; do
		if [[ ! -d "${tmpdir_lock_dir}" || -L "${tmpdir_lock_dir}" ]]; then
			rm -f "${owner_pid_file}"
			return 1
		fi
		pid=""
		if [[ -f "${tmpdir_lock_dir}/pid" && ! -L "${tmpdir_lock_dir}/pid" ]]; then
			IFS= read -r pid <"${tmpdir_lock_dir}/pid" || true
		fi
		can_reclaim=0
		if [[ "${pid}" =~ ^[0-9]+$ ]] && kill -0 "${pid}" 2>/dev/null; then
			can_reclaim=0
		elif [[ "${pid}" =~ ^[0-9]+$ ]]; then
			can_reclaim=1
		fi
		if ((can_reclaim)); then
			# Recheck under a second guard; never rename the lock directory,
			# because another stale reaper could otherwise move its replacement.
			if mkdir "${reaper_lock_dir}" 2>/dev/null; then
				(
					trap 'rmdir "${reaper_lock_dir}" 2>/dev/null || true' EXIT
					trap 'exit 1' HUP INT TERM
					pid=""
					if [[ -f "${tmpdir_lock_dir}/pid" && ! -L "${tmpdir_lock_dir}/pid" ]]; then
						IFS= read -r pid <"${tmpdir_lock_dir}/pid" || true
					fi
					if [[ "${pid}" =~ ^[0-9]+$ ]] && ! kill -0 "${pid}" 2>/dev/null; then
						rm -f "${tmpdir_lock_dir}/pid"
						rmdir "${tmpdir_lock_dir}" 2>/dev/null || true
					fi
				)
			fi
			continue
		fi
		attempts=$((attempts + 1))
		if ((attempts >= 100)); then
			echo "error: timed out waiting for another process to finish updating ${mount_point}" >&2
			rm -f "${owner_pid_file}"
			return 2
		fi
		sleep 0.1
	done
	if ! ln "${owner_pid_file}" "${tmpdir_lock_dir}/pid" 2>/dev/null; then
		rmdir "${tmpdir_lock_dir}" 2>/dev/null || true
		rm -f "${owner_pid_file}"
		return 1
	fi
	rm -f "${owner_pid_file}"
	tmpdir_lock_held=1
	tmpdir_lock_owner_pid="${owner_pid}"
	trap release_tmpdir_lock EXIT
}

# read_owner_record prints and validates the four fields written by
# write_owner_record. The format is shared with chord-gateway helpers.
read_owner_record() {
	if [[ ! -e "${owner_file}" && ! -L "${owner_file}" ]]; then
		return 1
	fi
	[[ -f "${owner_file}" && ! -L "${owner_file}" ]] || return 2
	local line count=0 recorded_device record_uuid record_parent recorded_store
	while IFS= read -r line || [[ -n "${line}" ]]; do
		count=$((count + 1))
		case "${count}" in
			1) recorded_device="${line}" ;;
			2) record_uuid="${line}" ;;
			3) record_parent="${line}" ;;
			4) recorded_store="${line}" ;;
			*) return 2 ;;
		esac
	done <"${owner_file}" || return 2
	[[ "${count}" -eq 4 ]] || return 2
	[[ "${recorded_device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 2
	[[ ${#record_uuid} -eq 36 && "${record_uuid}" =~ ^[[:xdigit:]-]+$ ]] || return 2
	[[ "${record_parent}" =~ ^disk[0-9]+$ ]] || return 2
	[[ "${recorded_store}" =~ ^disk[0-9]+$ && "${recorded_store}" != "${record_parent}" ]] || return 2
	printf '%s\n%s\n%s\n%s\n' "${recorded_device}" "${record_uuid}" "${record_parent}" "${recorded_store}"
}

device_mount_point() {
	local device="$1" info xml
	[[ "${device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 2
	device_node_present "${device}" || return 1
	info="$(retry_capture diskutil info -plist "${device}")" || return 2
	if retry_capture extract_plist_field "${info}" MountPoint raw; then
		return 0
	fi
	xml="$(retry_capture plutil -convert xml1 -o - - <<<"${info}")" || return 2
	grep -q '<key>MountPoint</key>' <<<"${xml}" && return 2
	return 0
}

attached_volume_identity() {
	local device="$1" info current_device current_uuid current_parent
	[[ "${device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 2
	device_node_present "${device}" || return 1
	info="$(retry_capture diskutil info -plist "${device}")" || return 2
	current_device="$(retry_capture extract_plist_field "${info}" DeviceNode raw)" || return 2
	current_uuid="$(retry_capture extract_plist_field "${info}" VolumeUUID raw)" || return 2
	current_parent="$(retry_capture extract_plist_field "${info}" ParentWholeDisk raw)" || return 2
	[[ "${current_device}" == "${device}" ]] || return 1
	[[ ${#current_uuid} -eq 36 && "${current_uuid}" =~ ^[[:xdigit:]-]+$ ]] || return 2
	[[ "${current_parent}" =~ ^disk[0-9]+$ ]] || return 2
	printf '%s\n%s\n%s\n' "${current_device}" "${current_uuid}" "${current_parent}"
}

# Verify ownership of an automatically managed Chord test RAM disk.
owned_mount_identity() {
	local record recorded_device recorded_uuid recorded_parent recorded_store current
	record="$(read_owner_record)" || return $?
	{
		IFS= read -r recorded_device
		IFS= read -r recorded_uuid
		IFS= read -r recorded_parent
		IFS= read -r recorded_store
	} <<<"${record}"
	current="$(mounted_identity)" || return 2
	[[ "${current}" == "${recorded_device}"$'\n'"${recorded_uuid}"$'\n'"${recorded_parent}" ]] || return 1
	parent_has_physical_store "${recorded_parent}" "${recorded_store}" || return $?
	is_darwin_ram_image "/dev/${recorded_store}" || return $?
	printf '%s\n%s\n%s\n%s\n' "${recorded_device}" "${recorded_uuid}" "${recorded_parent}" "${recorded_store}"
}

# Verify the owner record against an attached volume that is not mounted.
owned_attached_identity() {
	local record recorded_device recorded_uuid recorded_parent recorded_store current mounted_at
	record="$(read_owner_record)" || return $?
	{
		IFS= read -r recorded_device
		IFS= read -r recorded_uuid
		IFS= read -r recorded_parent
		IFS= read -r recorded_store
	} <<<"${record}"
	mounted_at="$(device_mount_point "${recorded_device}")" || return $?
	[[ -z "${mounted_at}" ]] || return 1
	current="$(attached_volume_identity "${recorded_device}")" || return $?
	[[ "${current}" == "${recorded_device}"$'\n'"${recorded_uuid}"$'\n'"${recorded_parent}" ]] || return 1
	parent_has_physical_store "${recorded_parent}" "${recorded_store}" || return $?
	is_darwin_ram_image "/dev/${recorded_store}" || return $?
	printf '%s\n%s\n%s\n%s\n' "${recorded_device}" "${recorded_uuid}" "${recorded_parent}" "${recorded_store}"
}

write_owner_record() {
	local identity="$1" physical_store="$2" created_tmp
	[[ -n "${owner_dir}" && ! -L "${owner_dir}" ]] || return 1
	mkdir -p "${owner_dir}" || return 1
	chmod 700 "${owner_dir}" || return 1
	[[ ! -L "${owner_file}" ]] || return 1
	created_tmp="$(mktemp "${owner_file}.XXXXXX")" || return 1
	if ! printf '%s\n%s\n' "${identity}" "${physical_store}" >"${created_tmp}" || ! chmod 600 "${created_tmp}" ||
		! mv -f "${created_tmp}" "${owner_file}"; then
		rm -f "${created_tmp}"
		return 1
	fi
}

destroy_owned_ram_disk_locked() {
	if [[ ! -d "${mount_point}" && ! -e "${owner_file}" && ! -L "${owner_file}" ]]; then
		return 0
	fi
	local lock_rc identity recorded_identity store current device current_mount mount_rc
	if acquire_tmpdir_lock; then
		lock_rc=0
	else
		lock_rc=$?
	fi
	if [[ "${lock_rc}" != 0 ]]; then
		echo "error: refusing to eject ${mount_point}; another process holds the temp-dir lock" >&2
		return 1
	fi
	if current="$(mounted_identity)"; then
		identity="$(owned_mount_identity)" || {
			echo "error: refusing to eject ${mount_point}; its owner cannot be verified" >&2
			return 1
		}
		store="$(sed -n '4p' <<<"${identity}")"
		recorded_identity="$(sed -n '1,3p' <<<"${identity}")"
		[[ "${current}" == "${recorded_identity}" ]] || {
			echo "error: refusing to eject ${mount_point}; its device identity changed" >&2
			return 1
		}
	else
		mount_rc=$?
		if [[ "${mount_rc}" == 2 ]]; then
			echo "error: refusing to eject ${mount_point}; its mount state cannot be verified" >&2
			return 1
		fi
		identity="$(owned_attached_identity)" || {
			echo "error: refusing to eject attached disk recorded for ${mount_point}; its owner cannot be verified" >&2
			return 1
		}
		device="$(sed -n '1p' <<<"${identity}")"
		store="$(sed -n '4p' <<<"${identity}")"
		recorded_identity="$(sed -n '1,3p' <<<"${identity}")"
		current="$(attached_volume_identity "${device}")" || {
			echo "error: refusing to eject attached disk recorded for ${mount_point}; its device identity changed" >&2
			return 1
		}
		current_mount="$(device_mount_point "${device}")" || {
			echo "error: refusing to eject attached disk recorded for ${mount_point}; its mount state cannot be verified" >&2
			return 1
		}
		[[ -z "${current_mount}" && "${current}" == "${recorded_identity}" ]] || {
			echo "error: refusing to eject attached disk recorded for ${mount_point}; its state changed" >&2
			return 1
		}
		if ! retry_capture diskutil eject "/dev/${store}" >/dev/null; then
			echo "error: failed to eject the attached owned RAM disk recorded for ${mount_point}" >&2
			return 1
		fi
		rm -f "${owner_file}"
		return 0
	fi
	if ! retry_capture diskutil eject "/dev/${store}" >/dev/null; then
		echo "error: failed to eject the owned RAM disk at ${mount_point}" >&2
		return 1
	fi
	rm -f "${owner_file}"
}

destroy_owned_ram_disk() {
	( destroy_owned_ram_disk_locked "$@" )
}

# Restore an attached-but-unmounted owned volume before creating another disk.
# Returns 0 after a verified mount, 1 only when a query positively shows that
# no recorded volume needs restoring, and 2 when ownership or mount state cannot
# be verified, an existing directory could not be mounted over, or cleanup failed.
recover_owned_darwin_ramdisk() {
	[[ -e "${owner_file}" || -L "${owner_file}" ]] || return 1
	local identity device store recorded_identity current inspect_rc mount_over_existing=0
	local mount_args=()
	if identity="$(owned_attached_identity)"; then
		:
	else
		inspect_rc=$?
		if [[ "${inspect_rc}" == 1 ]]; then
			echo "warning: ${owner_file} does not identify an attached RAM volume; ignoring it" >&2
			return 1
		fi
		echo "error: cannot verify the attached RAM volume recorded in ${owner_file}; refusing to create another one" >&2
		return 2
	fi
	device="$(sed -n '1p' <<<"${identity}")"
	store="$(sed -n '4p' <<<"${identity}")"
	recorded_identity="$(sed -n '1,3p' <<<"${identity}")"
	# Only root can create directories under /Volumes. When the managed path is
	# absent, Disk Arbitration recreates /Volumes/<volume name> for a plain mount;
	# an existing empty directory is mounted over explicitly.
	if [[ -e "${mount_point}" || -L "${mount_point}" ]]; then
		if ! directory_is_empty "${mount_point}"; then
			echo "error: ${mount_point} is occupied while preparing to mount ${device}" >&2
			return 2
		fi
		mount_args=(-mountPoint "${mount_point}")
		mount_over_existing=1
	fi
	if retry_capture diskutil mount ${mount_args[@]+"${mount_args[@]}"} "${device}" >/dev/null; then
		if [[ ! -d "${mount_point}" ]]; then
			echo "error: diskutil mounted ${device} but ${mount_point} is missing" >&2
			return 2
		fi
		current="$(mounted_identity)" || {
			echo "error: mounted ${device} at ${mount_point}, but its identity cannot be verified" >&2
			return 2
		}
		if [[ "${current}" != "${recorded_identity}" ]]; then
			echo "error: mounted ${device} at ${mount_point}, but another volume is mounted there" >&2
			return 2
		fi
		usable "${mount_point}" || {
			echo "error: restored RAM volume at ${mount_point} is not usable" >&2
			return 2
		}
		return 0
	fi
	if [[ ( -e "${mount_point}" || -L "${mount_point}" ) ]] && ! directory_is_empty "${mount_point}"; then
		echo "error: ${mount_point} is occupied while mounting ${device}; refusing recovery" >&2
		return 2
	fi
	# The directory would also block a replacement disk, so ejecting the volume
	# cannot help; keep it attached for a later retry.
	if [[ "${mount_over_existing}" == 1 ]]; then
		echo "error: could not mount ${device} over the existing directory ${mount_point}; leaving the volume attached" >&2
		return 2
	fi
	current="$(owned_attached_identity)" || {
		echo "error: attached disk identity changed while mounting for ${mount_point}" >&2
		return 2
	}
	[[ "${current}" == "${identity}" ]] || {
		echo "error: attached disk identity changed while mounting for ${mount_point}" >&2
		return 2
	}
	if ! retry_capture diskutil eject "/dev/${store}" >/dev/null; then
		echo "error: failed to mount or eject the owned RAM disk recorded for ${mount_point}" >&2
		return 2
	fi
	rm -f "${owner_file}"
	return 1
}

eject_created_device() {
	local device="$1"
	[[ "${device}" =~ ^/dev/disk[0-9]+$ ]] || return 1
	retry_capture diskutil eject "${device}" >/dev/null
}

# abandon_attached_disk reports the disk this run attached for the shared mount
# when that mount cannot use it. The caller passes eject=1 only when the mount
# provably does not sit on that disk; a disk left attached stays removable only
# by hand, so the warning must name it.
abandon_attached_disk() {
	local dev="$1" eject="$2"
	if [[ "${eject}" == 1 ]] && eject_created_device "${dev}"; then
		return 0
	fi
	echo "warning: ${dev} was attached for ${mount_point} and stays attached; eject it manually with diskutil eject ${dev}" >&2
}

# Creates a RAM disk at a path that did not exist before, for the case where the
# shared mount cannot be confirmed as the disk attached in this run. The shared
# mount is left untouched rather than ejected or renamed: another process may
# already use it, and its users would fail on a path that disappears mid-run.
use_unique_ram_disk() {
	local reason="$1" runner="$2" require_identity="${3:-0}" attempt name target dev volumes_root identity
	volumes_root="$(dirname "${mount_point}")"
	for attempt in 1 2 3 4 5; do
		name="${volume_name}-$$-${RANDOM}"
		target="${volumes_root}/${name}"
		if [[ -e "${target}" || -L "${target}" ]]; then
			continue
		fi
		dev="$(retry_capture hdiutil attach -nomount "ram://${size_sectors}" | awk '{print $1; exit}' || true)"
		[[ "${dev}" =~ ^/dev/disk[0-9]+$ ]] || return 1
		if ! retry_capture diskutil erasevolume APFS "${name}" "${dev}" >/dev/null || ! usable "${target}"; then
			eject_created_device "${dev}" >/dev/null 2>&1 || true
			return 1
		fi
		if [[ -n "${runner}" ]] && identity="$(private_ram_disk_identity "${target}")" &&
			[[ "${identity##*$'\n'}" == "${dev##*/}" ]]; then
			echo "warning: ${reason}; leaving ${mount_point} untouched and using ${target} instead" >&2
			printf '%s\0%s\n' "${target}" "${identity}"
		elif [[ "${require_identity}" == 1 ]]; then
			echo "warning: ownership of private RAM disk at ${target} could not be verified; it was not selected and remains mounted" >&2
			echo "warning: verify its users and identity before releasing it with scripts/test_tmpdir.sh --release ${target}" >&2
			return 1
		else
			echo "warning: ${reason}; leaving ${mount_point} untouched and using ${target} instead" >&2
			echo "warning: after its users exit, release ${target} with scripts/test_tmpdir.sh --release ${target}" >&2
			printf '%s\n' "${target}"
		fi
		return 0
	done
	return 1
}

resolve_private_darwin_tmpdir() {
	local runner="$1"
	if use_unique_ram_disk "a private RAM disk was explicitly requested" "${runner}" 1; then
		return 0
	fi
	echo "warning: could not create and verify a private APFS RAM disk; falling back to an independent disk temp directory" >&2
	disk_tmpdir "${mount_point}" ""
}

private_ram_disk_identity() {
	local dir="$1" identity parent info count store
	[[ ! -L "${dir}" ]] || return 1
	identity="$(mounted_identity "${dir}")" || return 1
	parent="${identity##*$'\n'}"
	info="$(retry_capture diskutil info -plist "/dev/${parent}")" || return 1
	count="$(retry_capture extract_plist_field "${info}" APFSPhysicalStores raw -expect array)" || return 1
	[[ "${count}" == 1 ]] || return 1
	store="$(retry_capture extract_plist_field "${info}" APFSPhysicalStores.0.APFSPhysicalStore raw)" || return 1
	[[ "${store}" =~ ^disk[0-9]+$ && "${store}" != "${parent}" ]] || return 1
	printf '%s\n%s\n' "${identity}" "${store}"
}

eject_matching_private_disk() {
	local dir="$1" expected="$2" identity
	identity="$(private_ram_disk_identity "${dir}")" && [[ "${identity}" == "${expected}" ]] || return 1
	diskutil eject "/dev/${identity##*$'\n'}"
}

release_private_ram_disk() {
	local dir="${1:-}" expected="${2:-}"
	[[ "${dir%/*}" == "${mount_point%/*}" && "${dir##*/}" =~ ^${volume_name}-[0-9]+-[0-9]+$ ]] || return 0
	[[ -d "${dir}" ]] || return 0
	if [[ -n "${expected}" ]]; then
		# Device numbers can be reused after a failed eject.
		if retry_capture eject_matching_private_disk "${dir}" "${expected}" >/dev/null; then
			return 0
		fi
		echo "warning: could not verify and eject this run's private RAM disk at ${dir}; check the mount before releasing it manually" >&2
	elif expected="$(private_ram_disk_identity "${dir}")" &&
		retry_capture eject_matching_private_disk "${dir}" "${expected}" >/dev/null; then
		return 0
	else
		echo "warning: could not release the private RAM disk at ${dir}; verify it before ejecting it manually with diskutil eject ${dir}" >&2
	fi
	return 1
}

finish_darwin_mounted_tmpdir() {
	local runner="${1:-}" ram_stats
	ram_stats="$(volume_stats "${mount_point}")" || {
		echo "error: cannot measure free space on automatic RAM temp dir ${mount_point}; refusing to probe, reclaim, or replace it" >&2
		return 1
	}
	if ! volume_has_space "${ram_stats}"; then
		resolve_auto_tmpdir "${mount_point}" "${runner}"
		return $?
	fi
	if usable "${mount_point}"; then
		echo "${mount_point}"
		return 0
	fi
	echo "warning: ${mount_point} is not a usable test temp dir; refusing to replace an existing mount" >&2
	disk_tmpdir "${mount_point}" ""
}

resolve_darwin_tmpdir_locked() {
	local runner="${1:-}" identity dev dev_name parent reason store_rc recovery mount_rc
	# A usable mount is reused whether or not it has an owner record. The
	# record only authorizes recovery and --destroy of a disk this helper created.
	if identity="$(mounted_identity)"; then
		finish_darwin_mounted_tmpdir "${runner}"
		return $?
	else
		mount_rc=$?
	fi
	if [[ "${mount_rc}" == 2 ]]; then
		echo "warning: cannot verify the mount state of ${mount_point}; falling back to the default temp dir" >&2
		disk_tmpdir "${mount_point}" ""
		return $?
	fi
	if [[ -e "${owner_file}" || -L "${owner_file}" ]]; then
		if recover_owned_darwin_ramdisk; then
			recovery=0
		else
			recovery=$?
		fi
		if [[ "${recovery}" == 0 ]]; then
			finish_darwin_mounted_tmpdir "${runner}"
			return $?
		fi
		if [[ "${recovery}" == 2 ]]; then
			if [[ -d "${mount_point}" ]] && owned_mount_identity >/dev/null; then
				finish_darwin_mounted_tmpdir "${runner}"
				return $?
			fi
			echo "warning: an owned RAM volume could not be safely restored; falling back to the default temp dir" >&2
			disk_tmpdir "${mount_point}" ""
			return $?
		fi
	fi
	# erasevolume lets Disk Arbitration pick the mount path, which cannot be
	# /Volumes/<volume name> while a directory already occupies it.
	if [[ -e "${mount_point}" || -L "${mount_point}" ]]; then
		echo "warning: ${mount_point} exists but is not a mounted volume; leaving it untouched (remove it with sudo rmdir once it is empty and unused)" >&2
		disk_tmpdir "${mount_point}" ""
		return $?
	fi
	dev="$(retry_capture hdiutil attach -nomount "ram://${size_sectors}" | awk '{print $1; exit}' || true)"
	if [[ ! "${dev}" =~ ^/dev/disk[0-9]+$ ]]; then
		echo "warning: could not create an APFS RAM disk; falling back to the default temp dir" >&2
		return 0
	fi
	dev_name="${dev##*/}"
	if ! retry_capture diskutil erasevolume APFS "${volume_name}" "${dev}" >/dev/null || ! usable "${mount_point}"; then
		eject_created_device "${dev}" >/dev/null 2>&1 || true
		echo "warning: could not create an APFS RAM disk; falling back to the default temp dir" >&2
		return 0
	fi
	# Whatever sits at the shared path is never ejected or renamed here: other
	# processes may already have taken it as their TMPDIR. When it cannot be
	# confirmed as this run's disk, this run gets a disk of its own instead.
	if ! identity="$(mounted_identity)"; then
		abandon_attached_disk "${dev}" 0
		if use_unique_ram_disk "created RAM disk identity could not be verified" "${runner}"; then
			return 0
		fi
		echo "warning: could not create a usable APFS RAM disk; falling back to the default temp dir" >&2
		return 0
	fi
	parent="$(sed -n '3p' <<<"${identity}")"
	if parent_has_physical_store "${parent}" "${dev_name}"; then
		store_rc=0
	else
		store_rc=$?
	fi
	if [[ "${store_rc}" == 0 ]] && is_darwin_ram_image "/dev/${dev_name}"; then
		# The owner record only authorizes recovery and an explicit --destroy.
		if ! write_owner_record "${identity}" "${dev_name}"; then
			echo "warning: created RAM disk ownership could not be recorded; using ${mount_point} anyway (eject it manually with diskutil eject ${dev})" >&2
		elif [[ "$(owned_mount_identity 2>/dev/null)" != "${identity}"$'\n'"${dev_name}" ]]; then
			echo "warning: created RAM disk ownership could not be verified; using ${mount_point} anyway (eject it manually with diskutil eject ${dev})" >&2
		fi
		echo "${mount_point}"
	else
		if [[ "${store_rc}" == 1 ]]; then
			abandon_attached_disk "${dev}" 1
			reason="${mount_point} is not backed by the RAM disk attached in this run"
		elif [[ "${store_rc}" == 0 ]]; then
			abandon_attached_disk "${dev}" 0
			reason="${mount_point} is not backed by a RAM image verified with hdiutil"
		else
			abandon_attached_disk "${dev}" 0
			reason="created RAM disk physical store could not be verified"
		fi
		if use_unique_ram_disk "${reason}" "${runner}"; then
			return 0
		fi
		echo "warning: could not create a usable APFS RAM disk; falling back to the default temp dir" >&2
		return 0
	fi
}

resolve_darwin_tmpdir_locked_wrapper() {
	local lock_rc
	if acquire_tmpdir_lock; then
		lock_rc=0
	else
		lock_rc=$?
	fi
	if [[ "${lock_rc}" != 0 ]]; then
		if [[ "${lock_rc}" == 2 ]]; then
			echo "warning: another process is updating ${mount_point}; falling back to an independent temp dir" >&2
		else
			echo "warning: cannot acquire the shared temp-dir lock; falling back to an independent temp dir" >&2
		fi
		disk_tmpdir "${mount_point}" ""
		return $?
	fi
	resolve_darwin_tmpdir_locked "${1:-}"
}

validate_memory_tmpdir() {
	local dir="$1" stats filesystem fs_rc
	usable "${dir}" || {
		echo "error: ${dir} is not a writable, executable temp directory" >&2
		return 1
	}
	stats="$(volume_stats "${dir}")" || {
		echo "error: cannot measure capacity of ${dir}" >&2
		return 1
	}
	IFS=$'\t' read -r filesystem _ _ <<<"${stats}"
	is_memory_filesystem "${filesystem}"
	fs_rc=$?
	if [[ "${fs_rc}" != 0 ]]; then
		echo "error: ${dir} is not a verified memory-backed filesystem (${filesystem})" >&2
		return 1
	fi
	if ! volume_has_space "${stats}"; then
		echo "error: ${dir} has insufficient free space" >&2
		return 1
	fi
}

ensure_darwin_tmpdir() {
	local lock_rc had_mount=0 output
	if acquire_tmpdir_lock; then
		lock_rc=0
	else
		lock_rc=$?
	fi
	if [[ "${lock_rc}" != 0 ]]; then
		echo "error: cannot update ${mount_point}: temp-dir lock unavailable" >&2
		return 1
	fi
	[[ -d "${mount_point}" ]] && had_mount=1
	if ! output="$(resolve_darwin_tmpdir_locked "")"; then
		echo "error: could not ensure a RAM disk at ${mount_point}" >&2
		return 1
	fi
	if [[ "${output}" != "${mount_point}" ]]; then
		echo "error: could not ensure a RAM disk at ${mount_point}" >&2
		return 1
	fi
	if { [[ "${had_mount}" == 0 ]] || [[ -e "${owner_file}" || -L "${owner_file}" ]]; } && ! owned_mount_identity >/dev/null; then
		echo "error: ${mount_point} is mounted, but its owner record cannot be verified" >&2
		return 1
	fi
	validate_memory_tmpdir "${mount_point}" || return 1
	printf '%s\n' "${mount_point}"
}

ensure_linux_tmpdir() {
	local dir="${CHORD_TEST_TMPDIR:-/dev/shm}"
	validate_memory_tmpdir "${dir}" || return 1
	printf '%s\n' "${dir}"
}

ensure_tmpdir_locked() {
	case "$(uname -s)" in
		Darwin) ensure_darwin_tmpdir ;;
		Linux) ensure_linux_tmpdir ;;
		*)
			echo "error: --ensure has no memory-backed temp directory implementation on $(uname -s)" >&2
			return 1
			;;
	esac
}

ensure_tmpdir() {
	( ensure_tmpdir_locked "$@" )
}

is_managed_darwin_tmpdir() {
	local dir="${1%/}"
	[[ "$(uname -s)" == Darwin && "${dir}" == "${mount_point}" ]]
}

resolve_darwin_tmpdir() {
	( resolve_darwin_tmpdir_locked_wrapper "$@" )
}

main() {
	local runner="" ram_stats
	case "${1:-}" in
		--existing)
			existing_tmpdir
			return
			;;
		--ensure)
			ensure_tmpdir
			return
			;;
		--destroy)
			destroy_owned_ram_disk
			return
			;;
		--release)
			release_private_ram_disk "${2:-}"
			return
			;;
		--release-owned)
			[[ $# -eq 3 && -n "$3" ]] || return 2
			release_private_ram_disk "$2" "$3"
			return
			;;
		--runner)
			[[ $# -eq 2 ]] || {
				echo "usage: $0 [--runner PATH]" >&2
				return 2
			}
			runner="$2"
			;;
		"") ;;
		*)
			echo "usage: $0 [--ensure | --destroy | --release DIR]" >&2
			return 2
			;;
	esac

	if [[ -n "${runner}" && "${CHORD_TEST_PRIVATE_RAMDISK:-}" == 1 && "$(uname -s)" == Darwin ]]; then
		resolve_private_darwin_tmpdir "${runner}"
		return $?
	fi

	if [[ -n "${CHORD_TEST_TMPDIR:-}" ]]; then
		if usable "${CHORD_TEST_TMPDIR}"; then
			echo "${CHORD_TEST_TMPDIR}"
			return 0
		fi
		if is_managed_darwin_tmpdir "${CHORD_TEST_TMPDIR}"; then
			resolve_darwin_tmpdir "${runner}"
			return $?
		fi
		echo "warning: CHORD_TEST_TMPDIR=${CHORD_TEST_TMPDIR} is not a writable directory; ignoring" >&2
	fi

	local repo_root conf configured
	repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
	conf="${repo_root}/.chord/test-tmpdir"
	if [[ -f "${conf}" ]]; then
		configured="$(grep -vE '^[[:space:]]*(#|$)' "${conf}" | head -n1 | tr -d '[:space:]' || true)"
		if [[ -n "${configured}" ]]; then
			if usable "${configured}"; then
				echo "${configured}"
				return 0
			fi
			if is_managed_darwin_tmpdir "${configured}"; then
				resolve_darwin_tmpdir "${runner}"
				return $?
			fi
			echo "warning: ${conf} points at ${configured}, which is not a writable directory; ignoring" >&2
		fi
	fi

	case "$(uname -s)" in
		Linux)
			if [[ -d /dev/shm ]]; then
				ram_stats="$(volume_stats /dev/shm)" || {
					echo "error: cannot measure free space on automatic RAM temp dir /dev/shm" >&2
					return 1
				}
				if ! volume_has_space "${ram_stats}"; then
					resolve_auto_tmpdir /dev/shm "${runner}"
					return $?
				fi
				if usable /dev/shm; then
					echo /dev/shm
					return 0
				fi
			fi
			if [[ -e /dev/shm ]]; then
				echo "warning: /dev/shm is not usable as a test temp dir (must be writable and allow exec); falling back to the default temp dir" >&2
			fi
			;;
		Darwin)
			resolve_darwin_tmpdir "${runner}"
			;;
	esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	main "$@"
fi
