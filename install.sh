#!/bin/sh
# Install/update WeirdTrickle on Entware (including Keenetic/Netcraze).
set -eu

die() { printf 'WeirdTrickle: %s\n' "$*" >&2; exit 1; }
download() {
    if command -v curl >/dev/null 2>&1; then
        curl -fL --retry 3 --connect-timeout 20 --max-time 300 "$1" -o "$2"
    else
        wget -O "$2" "$1"
    fi
}

select_target() {
    target=$("$opkg" print-architecture | awk '
        $1 == "arch" && $2 ~ /^(mipsel-3\.4|mips-3\.4|aarch64-3\.10|armv7-3\.2)(_kn)?$/ && $3 > priority {
            priority = $3; target = $2
        }
        END { print target }')
    [ -n "$target" ] || die 'Unsupported Entware architecture.'
    case "$target" in
        *_kn) ;;
        mipsel-3.4|mips-3.4|aarch64-3.10)
            if [ -d /etc/ndm ] || [ -d /opt/etc/ndm ] || command -v ndmc >/dev/null 2>&1; then
                target="${target}_kn"
            fi
            ;;
    esac
    case "$target" in
        mipsel-3.4|mipsel-3.4_kn|mips-3.4|mips-3.4_kn|aarch64-3.10|aarch64-3.10_kn|armv7-3.2) ;;
        *) die "Unsupported target: $target" ;;
    esac
}

# opkg ignores packages of an unregistered architecture. Removing a package,
# which is also the first step of reinstalling it, may delete this file.
register_target() {
    if [ "$(cat /opt/etc/opkg/magitrickle-fork.conf 2>/dev/null)" != "arch $target 250" ]; then
        printf 'arch %s 250\n' "$target" > /opt/etc/opkg/magitrickle-fork.conf
    fi
}

# In the functions below, 1 from cmp means different files, and anything higher
# means that a file could not be read. A reading error must never count as a
# change made by the user.

remember_config() {
    rm -f "$mt_tmp/replaced"
    [ ! -e "$config" ] || cp "$config" "$mt_tmp/replaced"
}

# The service may save its config at any time. Returns 2, and changes nothing,
# if config.yaml is no longer the remembered file, and 1 after an error.
replace_config() {
    if [ -e "$config" ]; then
        [ -e "$mt_tmp/replaced" ] || return 2
        cmp -s "$config" "$mt_tmp/replaced" || case "$?" in 1) return 2 ;; *) return 1 ;; esac
    fi
    mv -f "$1" "$config" || return 1
}

# A failed copy must not leave a cut config.
put_config() {
    put_status=1
    if mkdir -p "${config%/*}" && cp -p "$1" "$config.restore" && sync; then
        put_status=0
        replace_config "$config.restore" || put_status=$?
    fi
    rm -f "$config.restore"
    return "$put_status"
}

# Whether the first file is the beginning of the second one, or all of it.
# Returns 2 if one of them cannot be read.
is_beginning() {
    size=$(wc -c < "$1") || return 2
    head -c "$size" "$2" > "$mt_tmp/beginning" || return 2
    cmp -s "$mt_tmp/beginning" "$1" || case "$?" in 1) return 1 ;; *) return 2 ;; esac
}

package_file() {
    tar -xzOf "$mt_tmp/$package" ./data.tar.gz | tar -xzOf - "$1"
}

# Whether the remembered file is the template, also cut short. Returns 2 after
# an error.
is_template() {
    package_file ./opt/var/lib/magitrickle/config.yaml > "$mt_tmp/template" || return 2
    is_beginning "$mt_tmp/replaced" "$mt_tmp/template"
}

# opkg may leave the template instead of the user's config. Anything else was
# saved by the service in the meantime. Returns 1 after an error, 2 if the config
# is newer than the copy, and 3 if it may also be a cut copy: the same happens
# when the user deletes the last subscription or group.
return_config() {
    [ -f "$mt_tmp/config.yaml" ] || return 0
    remember_config || return 1
    if [ -e "$mt_tmp/replaced" ]; then
        if cmp -s "$mt_tmp/config.yaml" "$mt_tmp/replaced"; then return 0; elif [ "$?" != 1 ]; then return 1; fi
        template_status=0
        is_template || template_status=$?
        case "$template_status" in
            0) ;;
            1) is_beginning "$mt_tmp/replaced" "$mt_tmp/config.yaml" || case "$?" in 1) return 2 ;; *) return 1 ;; esac
                return 3 ;;
            *) return 1 ;;
        esac
    fi
    put_config "$mt_tmp/config.yaml"
}

explain_choice() {
    printf 'config.yaml differs from its copy made before the installation. To return the copy, run: tar -xzf %s -C /opt var/lib/magitrickle/config.yaml\n' "$1"
    printf 'To keep the current file, move this archive to another directory. Then run the same command again.\n'
}

restore_config() {
    return_config || case "$?" in
        2) printf 'config.yaml was changed during the installation. The new file is kept, and the previous one is in %s\n' "$backup" ;;
        3)
            explain_choice "$backup" >&2
            return 1 ;;
        *)
            printf 'Cannot restore config.yaml. Your settings are in %s. Before rebooting, check the storage of /opt and run the same command again.\n' "$backup" >&2
            return 1 ;;
    esac
    sync
    # The next run no longer needs the archive to restore the config.
    true > "$mt_unfinished" || :
}

restart_service() {
    /opt/etc/init.d/S99magitrickle restart && sleep 2 && /opt/etc/init.d/S99magitrickle check || return 1
    rm -f "$mt_unfinished" || :
}

hold_package() {
    if "$opkg" flag hold magitrickle; then return 0; fi
    printf 'The package is not held, so a general opkg upgrade may replace it. Run: opkg flag hold magitrickle\n' >&2
    return 1
}

# For a failure after the marker file was written, but before opkg install.
cancel_install() {
    [ -z "$installed" ] || hold_package || :
    if [ "$unfinished" = no ]; then rm -f "$mt_unfinished" || :; else true > "$mt_unfinished" || :; fi
    die "$1 Nothing installed."
}

explain_two_configs() {
    printf 'An interrupted installation left two different configs: %s and %s. Keep the right one as config.yaml, move the other one away and run the same command again.\n' "$config" "$config-opkg.backup"
}

recover_config() {
    # While opkg unpacks, the user's config is in this file, and config.yaml may
    # be the template. An interruption leaves them like this, also cut short.
    saved="$config-opkg.backup"
    differ=$(explain_two_configs)
    if [ -n "$mt_unrestored" ]; then
        # The archive made before that installation has a complete copy.
        tar -xzf "$mt_unrestored" -C "$mt_tmp" var/lib/magitrickle/config.yaml ||
            die "Cannot read the config from $mt_unrestored. Check the storage of /opt. Nothing installed."
        saved="$mt_tmp/var/lib/magitrickle/config.yaml"
        differ=$(explain_choice "$mt_unrestored")
    fi
    [ -s "$saved" ] || return 0
    remember_config || die 'Cannot read config.yaml. Check the storage of /opt. Nothing installed.'
    if [ -e "$mt_tmp/replaced" ]; then
        if is_beginning "$saved" "$mt_tmp/replaced"; then
            return 0
        elif [ "$?" != 1 ]; then
            die 'Cannot compare the configs. Check the storage of /opt. Nothing installed.'
        fi
        is_template || case "$?" in
            1) die "$differ Nothing installed." ;;
            *) die 'Cannot compare config.yaml with the package. Nothing installed.' ;;
        esac
    fi
    recovered=0
    if [ -n "$mt_unrestored" ]; then
        put_config "$saved" || recovered=$?
    else
        replace_config "$saved" || recovered=$?
    fi
    [ "$recovered" != 2 ] || die "$differ Nothing installed."
    [ "$recovered" = 0 ] || die 'Cannot restore config.yaml. Check the storage of /opt. Nothing installed.'
    printf 'The previous installation was interrupted. Restored your config.yaml.\n'
}

# opkg may put its old copy back, even if it was cut short. Remove the copy if
# config.yaml contains all of it.
remove_old_copy() {
    if [ -s "$config-opkg.backup" ]; then
        is_beginning "$config-opkg.backup" "$config" || case "$?" in
            1) die "$(explain_two_configs) Nothing installed." ;;
            *) die 'Cannot compare the configs. Check the storage of /opt. Nothing installed.' ;;
        esac
    fi
    rm -f "$config-opkg.backup" || die "Cannot remove $config-opkg.backup. Nothing installed."
}

extract_program() {
    package_file ./opt/bin/magitrickled > "$mt_tmp/check-config" ||
        die 'Cannot extract the program from the package. Nothing installed.'
    [ -s "$mt_tmp/check-config" ] || die 'Missing program in the package. Nothing installed.'
    program_checksum=$(sha256sum < "$mt_tmp/check-config") || die 'Cannot read the extracted program. Nothing installed.'
}

# Returns 1 if the installed program differs, 2 if it cannot be read.
program_is_intact() {
    [ -e /opt/bin/magitrickled ] || return 1
    installed_checksum=$(sha256sum < /opt/bin/magitrickled) || return 2
    [ "$installed_checksum" = "$program_checksum" ]
}

check_space() {
    tar -xzOf "$mt_tmp/$package" ./data.tar.gz | tar -tvzf - > "$mt_tmp/files" || die 'Cannot read the package. Nothing installed.'
    needed=$(awk '{ size += $3 + 4096 } END { print int(size / 1024) }' "$mt_tmp/files") || needed=
    available=$(df -Pk /opt) || available=
    available=$(printf '%s\n' "$available" | awk 'NR == 2 { print $4 }')
    case "$needed:$available" in
        :*|*:|*[!0-9:]*) die 'Cannot determine the free space in /opt or the package size. Nothing installed.' ;;
    esac
    # opkg copies the config, and so does the backup.
    [ ! -f "$mt_tmp/config.yaml" ] || needed=$((needed + 2 * $(wc -c < "$mt_tmp/config.yaml") / 1024))
    [ "$available" -gt "$needed" ] ||
        die "Not enough free space in /opt: $needed KB needed, $available KB available. Nothing installed."
}

check_config() {
    # Older daemons ignore command-line arguments and would try to start.
    case "$version" in
        0.*|1.*|2.[0-4].*|2.5.[0-5]|2026.*.*.*)
            printf 'Release %s does not support configuration checks.\n' "$version" >&2
            return 0 ;;
    esac
    printf 'Checking config.yaml with WeirdTrickle %s...\n' "$version"
    chmod 700 "$mt_tmp/check-config"
    "$mt_tmp/check-config" --check-config "$mt_tmp/config.yaml" ||
        die 'Cannot verify config.yaml with the new version. Nothing installed.'
}

rotate_backups() (
    # Reserve a slot for the new backup, even if the router clock moved back.
    newest=${1:-}
    keep=2
    [ -z "$newest" ] || keep=1
    set --
    for archive in /opt/var/backups/magitrickle/before-*.tar.gz; do
        if [ "$archive" = "$newest" ] || [ ! -f "$archive" ] || [ -L "$archive" ]; then
            continue
        fi
        # Only installer-generated names; no unrelated files or line breaks.
        case "${archive##*/}" in *[!0-9A-Za-z.-]*) continue ;; esac
        printf '%s\n' "${archive##*/}" | LC_ALL=C grep -Eq '^before-[0-9]+(\.[0-9]+){2,3}-[0-9]{8}T[0-9]{6}Z-[0-9]+\.tar\.gz$' || continue
        set -- "$@" "$archive"
    done
    [ "$#" -gt "$keep" ] || return 0
    LC_ALL=C QUOTING_STYLE=literal ls -1t "$@" > "$mt_tmp/backup-list" || die 'Cannot list configuration backups.'
    kept=0
    while IFS= read -r archive; do
        kept=$((kept + 1))
        if [ "$kept" -gt "$keep" ]; then
            rm -f "$archive" || die 'Cannot rotate configuration backups.'
        fi
    done < "$mt_tmp/backup-list"
)

main() {
    PATH=/opt/bin:/opt/sbin:$PATH
    export PATH
    opkg=/opt/bin/opkg
    [ -x "$opkg" ] || die 'Install Entware first, then run this from the Entware shell (SSH port 222).'
    [ "$(id -u)" = 0 ] || die 'Run as root in the Entware shell.'
    command -v sha256sum >/dev/null 2>&1 || die 'sha256sum is required.'
    check_only=false
    version=
    explicit_version=false
    case "${1:-}" in
        '') [ "$#" = 0 ] || die 'Unexpected arguments.' ;;
        --check) [ "$#" = 1 ] || die 'Usage: weirdtrickle-update [--check | --version VERSION]'; check_only=true ;;
        --version) [ "$#" = 2 ] || die '--version needs a release version.'; version=$2; explicit_version=true ;;
        *) die 'Usage: weirdtrickle-update [--check | --version VERSION]' ;;
    esac
    select_target
    mt_tmp=$(mktemp -d /tmp/magitrickle-update.XXXXXX)
    mt_locked=false
    mt_backup_pending=
    # Exists from the start of an installation until the service has restarted.
    # Holds the name of the archive until the config is back in place, nothing
    # until the program is verified, and then "restart".
    mt_unfinished=/opt/var/backups/magitrickle/.unfinished
    config=/opt/var/lib/magitrickle/config.yaml
    trap 'if [ -n "$mt_backup_pending" ]; then rm -f "$mt_backup_pending" || :; fi; rm -rf "$mt_tmp"; if [ "$mt_locked" = true ]; then rmdir /tmp/magitrickle-update.lock; fi' EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM
    base=https://github.com/WeirdPhrog/WeirdTrickle/releases
    if [ -z "$version" ]; then
        download "$base/latest/download/VERSION" "$mt_tmp/VERSION" || die 'Cannot fetch the WeirdTrickle release. Check HTTPS access and CA certificates.'
        version=$(cat "$mt_tmp/VERSION")
    fi
    case "$version" in ''|*[!0-9.]*) die 'Invalid release version.' ;; esac
    semver='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
    legacy_version='2026\.(1[0-2]|[1-9])\.([12][0-9]|3[01]|[1-9])\.[0-9]+'
    if ! printf '%s\n' "$version" | grep -Eq "^${semver}$"; then
        # Old releases remain available for an explicitly requested rollback.
        if [ "$explicit_version" != true ] || ! printf '%s\n' "$version" | grep -Eq "^${legacy_version}$"; then
            die 'Invalid release version.'
        fi
    fi
    package="magitrickle_${version}-1_entware_${target}.ipk"
    release="$base/download/v$version"
    installed_status=$("$opkg" status magitrickle || :)
    installed=$(printf '%s\n' "$installed_status" | awk '/^Version: / { print $2; exit }')
    installed_flags=$(printf '%s\n' "$installed_status" | awk '/^Status: / { print $3; exit }')
    # "unpacked" and the like remain after opkg was interrupted.
    installed_state=$(printf '%s\n' "$installed_status" | awk '/^Status: / { print $NF; exit }')
    # Entware status omits Description; the installed control file retains it.
    installed_metadata=$installed_status
    if [ -n "$installed" ] && [ -r /opt/lib/opkg/info/magitrickle.control ]; then
        installed_metadata=$(cat /opt/lib/opkg/info/magitrickle.control)
    fi
    installed_fork=$(printf '%s\n' "$installed_metadata" | awk '/^Description:[[:space:]]*WeirdTrickle([[:space:]]|$)/ { print "true"; exit }')
    printf 'WeirdTrickle | Target: %s | Installed: %s | Release: %s\n' "$target" "${installed:-none}" "$version-1"
    if [ -n "$installed" ] && [ "$installed_fork" != true ]; then
        printf 'Installed package is not identified as WeirdTrickle; migration is required.\n'
    fi
    [ "$check_only" = false ] || return 0
    if [ -f /opt/lib/opkg/info/mt-c.control ]; then
        die 'mt-c uses the same service and configuration paths. Cannot install WeirdTrickle alongside mt-c.'
    fi
    # opkg uses Debian relations: ">" includes equality, ">>" is strictly newer.
    if [ -n "$installed" ] && [ "$explicit_version" = false ] && "$opkg" compare-versions "$installed" '>>' "$version-1"; then
        if printf '%s\n' "$installed" | grep -Eq "^${legacy_version}-[0-9]+$"; then
            printf 'Migrating from calendar versions to WeirdTrickle %s; configuration will be preserved.\n' "$version"
        else
            die 'Installed version is newer. Use --version explicitly to downgrade.'
        fi
    fi
    # /tmp is cleared on reboot; a power loss must not leave a permanent lock.
    mkdir /tmp/magitrickle-update.lock 2>/dev/null || die 'Another update is running (lock: /tmp/magitrickle-update.lock).'
    mt_locked=true
    # Closing the terminal must not stop the update halfway.
    trap '' HUP
    mt_backup_pending=/opt/var/backups/magitrickle/.backup.incomplete
    rm -f "$mt_backup_pending"
    unfinished=no
    mt_unrestored=
    if [ -e "$mt_unfinished" ]; then
        unfinished=$(cat "$mt_unfinished") || die "Cannot read $mt_unfinished. Check the storage of /opt. Nothing installed."
        case "$unfinished" in /*) [ ! -f "$unfinished" ] || mt_unrestored=$unfinished ;; esac
    fi
    # The archive may hold the only copy of the user's config.
    [ -n "$mt_unrestored" ] || rotate_backups
    repairing=false
    # Reinstall after an interrupted or unverified installation, even if opkg
    # still has this version: its files may be cut or belong to another one.
    if [ "$installed" = "$version-1" ] && [ "$installed_fork" = true ] && [ "${installed_state:-installed}" = installed ] &&
        { [ "$unfinished" = no ] || [ "$unfinished" = restart ]; } && [ ! -s "$config-opkg.backup" ] &&
        [ -s /opt/bin/magitrickled ] && [ -s /opt/etc/init.d/S99magitrickle ]; then
        printf 'Already up to date.\n'
        # The previous update may have failed to restore the hold.
        held=true
        case ",$installed_flags," in
            *,hold,*) ;;
            *) "$opkg" flag hold magitrickle || held=false ;;
        esac
        # An update interrupted during the restart leaves the service stopped, or
        # the previous version still running.
        service_state=0
        if [ "$unfinished" = restart ]; then
            service_state=restart
        else
            /opt/etc/init.d/S99magitrickle check || service_state=$?
        fi
        case "$service_state" in
            0|2) ;; # Running, or still starting.
            1|restart)
                printf 'The service is not running or was not restarted after the update. Restarting it.\n'
                restart_service || repairing=true ;;
            *) die "Cannot check the service: /opt/etc/init.d/S99magitrickle check exited with code $service_state." ;;
        esac
        if [ "$repairing" = false ]; then
            [ "$held" = true ] || die 'opkg flag hold magitrickle failed.'
            return 0
        fi
        printf 'The service did not start. Comparing the installed program with the release.\n'
    fi
    # Pin both downloads to the same immutable release, even if latest changes.
    download "$release/SHA256SUMS" "$mt_tmp/SHA256SUMS" || die 'Cannot download release checksums.'
    checksum=$(awk -v file="$package" '$2 == file { print $1 }' "$mt_tmp/SHA256SUMS")
    printf '%s\n' "$checksum" | grep -Eq '^[a-fA-F0-9]{64}$' || die 'Package is missing from release checksums.'
    download "$release/$package" "$mt_tmp/$package" || die 'Cannot download package.'
    printf '%s  %s\n' "$checksum" "$package" > "$mt_tmp/checksum"
    (cd "$mt_tmp" && sha256sum -c checksum) || die 'Package checksum mismatch; nothing installed.'
    extract_program
    if [ "$installed" = "$version-1" ]; then
        program_state=0
        program_is_intact || program_state=$?
        if [ "$program_state" = 2 ]; then
            die 'Cannot read the installed program. Check the storage of /opt. Nothing installed.'
        elif [ "$program_state" = 0 ] && [ "$repairing" = true ]; then
            die 'The service did not start, although the program is intact. Check the router log.'
        fi
    fi

    mkdir -p /opt/etc/opkg
    register_target
    # opkg fails if any feed does, even one unrelated to WeirdTrickle. A missing
    # dependency still stops the installation below.
    "$opkg" update || printf 'Some package lists were not refreshed; continuing with the available ones.\n' >&2

    # Capture edits made while opkg was refreshing its package indexes.
    recover_config
    # The service may change the recovered config even if this run stops below.
    [ -z "$mt_unrestored" ] || true > "$mt_unfinished" || :
    remove_old_copy
    if [ -f "$config" ]; then
        cp -p "$config" "$mt_tmp/config.yaml"
        check_config
    elif [ -e "$config" ] || [ -L "$config" ]; then
        die 'Expected a regular config.yaml file. Nothing installed.'
    fi
    rm -f "$mt_tmp/check-config"
    check_space

    set --
    [ ! -d /opt/var/lib/magitrickle ] || set -- "$@" var/lib/magitrickle
    [ ! -d /opt/etc/magitrickle ] || set -- "$@" etc/magitrickle
    if [ "$#" -gt 0 ]; then
        mkdir -p /opt/var/backups/magitrickle
        backup="/opt/var/backups/magitrickle/before-${version}-$(date -u +%Y%m%dT%H%M%SZ)-$$.tar.gz"
        (umask 077; tar -czf "$mt_backup_pending" -C /opt "$@")
        mv "$mt_backup_pending" "$backup"
        mt_backup_pending=
        rotate_backups "$backup"
        printf 'Configuration backup: %s\n' "$backup"
    fi
    mkdir -p "${mt_unfinished%/*}"
    if [ -f "$mt_tmp/config.yaml" ]; then printf '%s\n' "$backup"; fi > "$mt_unfinished" ||
        die 'Cannot write to /opt. Nothing installed.'
    # A power loss while opkg replaces the files must not take the backup too.
    sync
    set -- --force-downgrade
    # opkg otherwise skips a different package with the same name and version.
    if [ "$installed" = "$version-1" ]; then set -- "$@" --force-reinstall; fi
    # The hold prevents a general opkg upgrade from replacing WeirdTrickle with
    # the original MagiTrickle. Restore it and the config even after Ctrl-C, which
    # still ends the running opkg command.
    trap '' INT
    if [ -n "$installed" ] && ! "$opkg" flag ok magitrickle; then
        cancel_install 'opkg flag ok magitrickle failed.'
    fi
    # The service may save its config at any time, also during the steps above.
    if [ -f "$mt_tmp/config.yaml" ]; then
        cmp -s "$mt_tmp/config.yaml" "$config" || case "$?" in
            1) cancel_install 'Configuration changed during the update. Please retry.' ;;
            *) cancel_install 'Cannot read config.yaml. Check the storage of /opt.' ;;
        esac
    fi
    # The package scripts must not treat a reinstallation as a removal.
    if ! MAGITRICKLE_UPDATE=1 "$opkg" "$@" install "$mt_tmp/$package"; then
        restore_config || :
        register_target || :
        [ -z "$installed" ] || hold_package || :
        [ -e /opt/bin/magitrickled ] ||
            printf 'WeirdTrickle is no longer installed. If the service is running, it will not start after a reboot. Run the same command again.\n' >&2
        die 'Package installation failed. Configuration backup has been retained.'
    fi
    restored=true
    restore_config || restored=false
    held=true
    register_target || held=false
    hold_package || held=false
    # opkg reports success even if it could not write some files. The program is
    # packed after all other files except the config.
    program_is_intact || case "$?" in
        1)
            # It is useless and takes up the space needed for the next attempt.
            rm -f /opt/bin/magitrickled
            die 'The program was not written completely; /opt may be full. The service was not restarted. Before rebooting, free some space and run the same command again.' ;;
        *) die 'Cannot read the installed program. The service was not restarted. Before rebooting, check the storage of /opt and run the same command again.' ;;
    esac
    [ "$restored" = true ] || die 'Package installed, but the service was not restarted.'
    echo restart > "$mt_unfinished" || :
    trap 'exit 130' INT
    restart_service || die 'Package installed, but service is not running. Check the router log.'
    [ "$held" = true ] || die 'Service started, but opkg flag hold magitrickle failed.'
    printf 'Installed WeirdTrickle %s. Future updates: weirdtrickle-update (magitrickle-update also works)\n' "$version"
}

main "$@"
