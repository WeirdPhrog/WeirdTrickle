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

hold_package() {
    if "$opkg" flag hold magitrickle; then return 0; fi
    printf 'The package is not held, so a general opkg upgrade may replace it. Run: opkg flag hold magitrickle\n' >&2
    return 1
}

restart_service() {
    /opt/etc/init.d/S99magitrickle restart && sleep 2 && /opt/etc/init.d/S99magitrickle check || return 1
    rm -f "$mt_unfinished" || :
}

# Packages up to 2.6.2 contain config.yaml. While opkg replaces one of them, the
# user's file is in config.yaml-opkg.backup, and config.yaml is missing or is the
# default one. A copy found before the installation means the previous one was
# interrupted.
recover_config() {
    [ -e "$config-opkg.backup" ] || return 0
    { mkdir -p "${mt_unfinished%/*}" && true > "$mt_unfinished"; } || die 'Cannot write to /opt. Nothing installed.'
    unfinished=
    if [ ! -s "$config-opkg.backup" ] || cmp -s "$config-opkg.backup" "$config"; then
        rm -f "$config-opkg.backup" || die "Cannot remove $config-opkg.backup. Nothing installed."
    elif [ ! -e "$config" ]; then
        mv "$config-opkg.backup" "$config" || die 'Cannot restore config.yaml. Nothing installed.'
        printf 'The previous installation was interrupted. Restored your config.yaml.\n'
    else
        die "An interrupted installation left $config, which may be the default one, and $config-opkg.backup. They differ or cannot be read. Keep the right one as config.yaml, move the other one away and run the same command again. Older copies are in /opt/var/backups/magitrickle. Nothing installed."
    fi
}

# recover_config has left no copy, so this one is from the opkg run before this.
return_config() {
    if [ -s "$config-opkg.backup" ]; then
        # An older package may have put the default config in place.
        if [ ! -e "$config" ] || { [ "$replaces_config" = true ] && ! cmp -s "$mt_tmp/config.yaml" "$config"; }; then
            mv -f "$config-opkg.backup" "$config" || return 1
        fi
    fi
    if [ ! -e "$config" ] && [ -f "$mt_tmp/config.yaml" ]; then
        mkdir -p "${config%/*}" && cp -p "$mt_tmp/config.yaml" "$config.new" && mv "$config.new" "$config" || return 1
    fi
    rm -f "$config-opkg.backup"
}

extract_program() {
    tar -xzOf "$mt_tmp/$package" ./data.tar.gz | tar -xzOf - ./opt/bin/magitrickled > "$mt_tmp/check-config" ||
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
    replaces_config=false
    if grep -q ' \./opt/var/lib/magitrickle/config\.yaml$' "$mt_tmp/files"; then replaces_config=true; fi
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
    # Empty until the program is verified, and then contains "restart".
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
    if [ -e "$mt_unfinished" ]; then
        unfinished=$(cat "$mt_unfinished") || die "Cannot read $mt_unfinished. Check the storage of /opt. Nothing installed."
    fi
    # Before the rotation: the archives may hold the only copy of the user's config.
    recover_config
    rotate_backups
    repairing=false
    # Reinstall after an interrupted or unverified installation, even if opkg
    # still has this version: its files may be cut or belong to another one.
    if [ "$installed" = "$version-1" ] && [ "$installed_fork" = true ] && [ "${installed_state:-installed}" = installed ] &&
        { [ "$unfinished" = no ] || [ "$unfinished" = restart ]; } &&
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
    if [ -f "$config" ]; then
        cp -p "$config" "$mt_tmp/config.yaml"
        check_config
    elif [ -e "$config" ] || [ -L "$config" ]; then
        die 'Expected a regular config.yaml file. Nothing installed.'
    elif [ -n "$installed" ]; then
        printf 'config.yaml is missing, so the default one will be used. Older copies may be in /opt/var/backups/magitrickle.\n' >&2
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
    set -- --force-downgrade
    # opkg otherwise skips a different package with the same name and version.
    if [ "$installed" = "$version-1" ]; then set -- "$@" --force-reinstall; fi
    # The hold prevents a general opkg upgrade from replacing WeirdTrickle with
    # the original MagiTrickle. Restore it and the config even after Ctrl-C, which
    # still ends the running opkg command.
    trap '' INT
    mkdir -p "${mt_unfinished%/*}"
    if { [ -n "$installed" ] && ! "$opkg" flag ok magitrickle; } || ! true > "$mt_unfinished"; then
        [ -z "$installed" ] || hold_package || :
        die 'Cannot prepare the installation. Nothing installed.'
    fi
    # A power loss while opkg replaces the files must not take the backup too.
    sync
    completed=true
    # The package scripts must not treat a reinstallation as a removal.
    MAGITRICKLE_UPDATE=1 "$opkg" "$@" install "$mt_tmp/$package" || completed=false
    returned=true
    return_config || {
        returned=false
        printf 'Cannot restore config.yaml. Your settings are in %s\n' "${backup:-$config-opkg.backup}" >&2
    }
    held=true
    register_target || held=false
    if [ "$completed" = false ]; then
        [ -z "$installed" ] || hold_package || :
        [ -e /opt/bin/magitrickled ] ||
            printf 'WeirdTrickle is no longer installed. If the service is running, it will not start after a reboot. Run the same command again.\n' >&2
        die 'Package installation failed. Configuration backup has been retained.'
    fi
    hold_package || held=false
    # opkg reports success even if it could not write some files. The program is
    # packed after all other files.
    program_is_intact || case "$?" in
        1)
            # It is useless and takes up the space needed for the next attempt.
            rm -f /opt/bin/magitrickled
            die 'The program was not written completely; /opt may be full. The service was not restarted. Before rebooting, free some space and run the same command again.' ;;
        *) die 'Cannot read the installed program. The service was not restarted. Before rebooting, check the storage of /opt and run the same command again.' ;;
    esac
    [ "$returned" = true ] || die 'Package installed, but the service was not restarted.'
    sync
    echo restart > "$mt_unfinished" || :
    trap 'exit 130' INT
    restart_service || die 'Package installed, but service is not running. Check the router log.'
    [ "$held" = true ] || die 'Service started, but opkg flag hold magitrickle failed.'
    printf 'Installed WeirdTrickle %s. Future updates: weirdtrickle-update (magitrickle-update also works)\n' "$version"
}

main "$@"
