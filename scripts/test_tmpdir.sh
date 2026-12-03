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
#   scripts/test_tmpdir.sh --destroy  # tear down the macOS RAM disk this may create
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

mounted_identity() {
	local dir="${1:-${mount_point}}"
	[[ -d "${dir}" ]] || return 1
	local info mount device uuid parent
	info="$(retry_capture diskutil info -plist "${dir}")" || return 1
	mount="$(retry_capture extract_plist_field "${info}" MountPoint raw)" || return 1
	[[ "${mount}" == "${dir}" ]] || return 1
	device="$(retry_capture extract_plist_field "${info}" DeviceNode raw)" || return 1
	uuid="$(retry_capture extract_plist_field "${info}" VolumeUUID raw)" || return 1
	parent="$(retry_capture extract_plist_field "${info}" ParentWholeDisk raw)" || return 1
	[[ "${device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 1
	[[ ${#uuid} -eq 36 && "${uuid}" =~ ^[[:xdigit:]-]+$ ]] || return 1
	[[ "${parent}" =~ ^disk[0-9]+$ ]] || return 1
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

# Verify ownership of an automatically managed Chord test RAM disk.
owned_mount_identity() {
	[[ -f "${owner_file}" && ! -L "${owner_file}" ]] || return 1
	local recorded_device recorded_uuid recorded_parent recorded_store current
	IFS= read -r recorded_device <"${owner_file}" || return 1
	IFS= read -r recorded_uuid < <(sed -n '2p' "${owner_file}") || return 1
	IFS= read -r recorded_parent < <(sed -n '3p' "${owner_file}") || return 1
	IFS= read -r recorded_store < <(sed -n '4p' "${owner_file}") || return 1
	[[ "${recorded_device}" =~ ^/dev/disk[0-9]+s?[0-9]*$ ]] || return 1
	[[ ${#recorded_uuid} -eq 36 && "${recorded_uuid}" =~ ^[[:xdigit:]-]+$ ]] || return 1
	[[ "${recorded_parent}" =~ ^disk[0-9]+$ ]] || return 1
	[[ "${recorded_store}" =~ ^disk[0-9]+$ && "${recorded_store}" != "${recorded_parent}" ]] || return 1
	current="$(mounted_identity)" || return 1
	[[ "${current}" == "${recorded_device}"$'\n'"${recorded_uuid}"$'\n'"${recorded_parent}" ]] || return 1
	parent_has_physical_store "${recorded_parent}" "${recorded_store}" || return 1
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

destroy_owned_ram_disk() {
	[[ -d "${mount_point}" ]] || return 0
	local identity recorded_identity store current
	identity="$(owned_mount_identity)" || {
		echo "error: refusing to eject ${mount_point}; its owner cannot be verified" >&2
		return 1
	}
	store="$(sed -n '4p' <<<"${identity}")"
	recorded_identity="$(sed -n '1,3p' <<<"${identity}")"
	current="$(mounted_identity)" || {
		echo "error: refusing to eject ${mount_point}; its device identity changed" >&2
		return 1
	}
	[[ "${current}" == "${recorded_identity}" ]] || {
		echo "error: refusing to eject ${mount_point}; its device identity changed" >&2
		return 1
	}
	if ! retry_capture diskutil eject "/dev/${store}" >/dev/null; then
		echo "error: failed to eject the owned RAM disk at ${mount_point}" >&2
		return 1
	fi
	rm -f "${owner_file}"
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

resolve_darwin_tmpdir() {
	local runner="${1:-}" identity dev dev_name parent reason ram_stats
	# A usable mount is reused whether or not it has an owner record. The
	# record only authorizes --destroy to eject a disk this helper created.
	if [[ -d "${mount_point}" ]]; then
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
		# The owner record only authorizes an explicit --destroy.
		if ! write_owner_record "${identity}" "${dev_name}"; then
			echo "warning: created RAM disk ownership could not be recorded; using ${mount_point} anyway (eject it manually with diskutil eject ${dev})" >&2
		fi
		echo "${mount_point}"
	else
		if [[ $? == 1 ]]; then
			abandon_attached_disk "${dev}" 1
			reason="${mount_point} is not backed by the RAM disk attached in this run"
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

main() {
	local runner="" ram_stats
	case "${1:-}" in
		--existing)
			existing_tmpdir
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
			echo "usage: $0 [--destroy | --release DIR]" >&2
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
