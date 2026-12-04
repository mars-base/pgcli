#!/usr/bin/env bash
# pgcli install script — installs the pg binary and container dependencies.
# Supports Linux and macOS (amd64/arm64).
#
# Usage: install.sh [VERSION] [--skip-pull] [--skip-binary]
#                    [--docker-mirror HOST]
#                    [--registry-mirror REGISTRY=HOST]...
#   --skip-pull    do not pull container images during install
#   --skip-binary  do not download the pg binary or the podman launcher
#                  (use when both are already placed on the host); system
#                  initialization (uidmap, policy.json, userns check,
#                  SELinux) still runs
#   --docker-mirror HOST  configure HOST as the Docker Hub (docker.io) mirror
#                         (default: no mirror)
#   --registry-mirror REGISTRY=HOST
#                         configure HOST as the mirror for REGISTRY
#                         (docker.io, ghcr.io, quay.io); repeatable
set -euo pipefail

REPO="mars-base/pgcli"
BINARY="pg"
INSTALL_DIR="${INSTALL_DIR:-}"
SKIP_PULL=false
SKIP_BINARY=false
MIRRORS=()
VERSION_ARG=""

# Container images (pulled during install for faster first startup)
PG_IMAGE="ghcr.io/mars-base/pgcli/pgcli-pg:18-2.59.3"
BACKUP_IMAGE="ghcr.io/mars-base/pgcli/pgcli-backup:2.59.3"
PATRONI_IMAGE="ghcr.io/mars-base/pgcli/pgcli-patroni:18-4.1.5"
ETCD_IMAGE="quay.io/coreos/etcd:v3.5.30"

red()   { printf '\033[0;31m%s\033[0m\n' "$*"; }
green() { printf '\033[0;32m%s\033[0m\n' "$*"; }
yellow(){ printf '\033[0;33m%s\033[0m\n' "$*"; }
dim()   { printf '\033[0;2m%s\033[0m\n' "$*"; }

die() { red "ERROR: $*"; exit 1; }

set_docker_mirror() {
    [ -n "$1" ] || die "--docker-mirror requires a host[:port]"
    case "$1" in
        *://*) die "--docker-mirror expects host[:port], not a URL: $1" ;;
    esac
    MIRRORS+=("docker.io=$1")
}

add_registry_mirror() {
    [ -n "$1" ] || die "--registry-mirror requires REGISTRY=HOST"
    case "$1" in
        *=*) ;;
        *) die "--registry-mirror expects REGISTRY=HOST, got: $1" ;;
    esac
    local registry="${1%%=*}"
    local host="${1#*=}"
    [ -n "$registry" ] || die "--registry-mirror requires a registry name"
    [ -n "$host" ] || die "--registry-mirror requires a host"
    case "$host" in
        *://*) die "--registry-mirror expects REGISTRY=HOST, not a URL: $1" ;;
    esac
    MIRRORS+=("$1")
}

IS_MACOS=false
IS_LINUX=false
case "$(uname -s)" in
    Darwin) IS_MACOS=true ;;
    Linux)  IS_LINUX=true ;;
esac

# Determine default install directory if not set via environment
# (same rules on Linux and macOS: /usr/local/bin when writable or when
# passwordless sudo works, otherwise ~/.local/bin)
if [ -z "$INSTALL_DIR" ]; then
    if [ -w /usr/local/bin ] 2>/dev/null; then
        INSTALL_DIR="/usr/local/bin"
    elif command -v sudo &>/dev/null && sudo -n true 2>/dev/null; then
        INSTALL_DIR="/usr/local/bin"
    else
        INSTALL_DIR="$HOME/.local/bin"
    fi
fi

detect_os() {
    case "$(uname -s)" in
        Linux*)  echo "linux" ;;
        Darwin*) echo "darwin" ;;
        *)       die "Unsupported OS: $(uname -s). Only Linux and macOS are supported." ;;
    esac
}

detect_arch() {
    case "$(uname -m)" in
        x86_64|amd64)  echo "amd64" ;;
        arm64|aarch64) echo "arm64" ;;
        *)             die "Unsupported architecture: $(uname -m)" ;;
    esac
}

latest_version() {
    # Resolve via the web redirect instead of api.github.com so shared NAT/proxy
    # IPs do not trip the 60 req/hr unauthenticated GitHub API rate limit.
    local url tag
    url="$(curl -fsSLI --connect-timeout 10 --max-time 30 \
        -o /dev/null -w '%{url_effective}' \
        "https://github.com/${REPO}/releases/latest")" || return 1
    case "$url" in
        */releases/tag/*)
            tag="${url##*/releases/tag/}"
            printf '%s\n' "${tag%%\?*}"
            ;;
        *) return 1 ;;
    esac
}

install_binary() {
    local os="$1" arch="$2" version="$3"
    local tarball="${REPO##*/}_${version#v}_${os}_${arch}.tar.gz"
    local url="https://github.com/${REPO}/releases/download/${version}/${tarball}"

    yellow "-> Downloading $BINARY $version ($os/$arch)..."
    local tmp
    tmp="$(mktemp -d)"
    trap "rm -rf '$tmp'" EXIT

    if ! curl -fsSL --connect-timeout 15 --max-time 300 -o "$tmp/$tarball" "$url"; then
        die "Download failed: $url"
    fi

    tar -xzf "$tmp/$tarball" -C "$tmp"
    mkdir -p "$INSTALL_DIR" 2>/dev/null || as_root mkdir -p "$INSTALL_DIR"
    if [ -w "$INSTALL_DIR" ]; then
        mv "$tmp/$BINARY" "$INSTALL_DIR/$BINARY"
        chmod +x "$INSTALL_DIR/$BINARY"
    else
        as_root mv "$tmp/$BINARY" "$INSTALL_DIR/$BINARY"
        as_root chmod +x "$INSTALL_DIR/$BINARY"
    fi
    green "  [OK] $BINARY installed to $INSTALL_DIR/$BINARY"
}

# ─── Linux: distro detection ─────────────────────────────────────────

detect_linux_distro() {
    if [ -f /etc/os-release ]; then
        . /etc/os-release
        case "${ID:-}" in
            ubuntu|linuxmint|pop|kali|raspbian|debian) echo "debian"; return 0 ;;
            fedora)                                    echo "fedora"; return 0 ;;
            rhel|centos|rocky|almalinux|ol|cloudlinux) echo "rhel";   return 0 ;;
            arch|manjaro|garuda|endeavouros|cachyos)   echo "arch";   return 0 ;;
            alpine)                                    echo "alpine"; return 0 ;;
            opensuse*|sles|sle-micro|suse)             echo "suse";   return 0 ;;
        esac
        for _like in ${ID_LIKE:-}; do
            case "$_like" in
                debian|ubuntu)      echo "debian"; return 0 ;;
                rhel|fedora|centos) echo "rhel";   return 0 ;;
                arch)               echo "arch";   return 0 ;;
                suse|opensuse)      echo "suse";   return 0 ;;
                alpine)             echo "alpine"; return 0 ;;
            esac
        done
    fi
    for _pm in apt-get dnf yum zypper pacman apk; do
        if command -v "$_pm" >/dev/null 2>&1; then
            case "$_pm" in
                apt-get) echo "debian" ;;
                dnf|yum) echo "rhel" ;;
                zypper)  echo "suse" ;;
                pacman)  echo "arch" ;;
                apk)     echo "alpine" ;;
            esac
            return 0
        fi
    done
    echo "unknown"
}

detect_pkg_manager() {
    local distro
    distro="$(detect_linux_distro)"
    case "$distro" in
        debian)  command -v apt-get >/dev/null 2>&1 && { echo apt-get; return 0; } ;;
        fedora|rhel)
            command -v dnf >/dev/null 2>&1 && { echo dnf; return 0; }
            command -v yum >/dev/null 2>&1 && { echo yum; return 0; } ;;
        arch)    command -v pacman >/dev/null 2>&1 && { echo pacman; return 0; } ;;
        alpine)  command -v apk >/dev/null 2>&1 && { echo apk; return 0; } ;;
        suse)    command -v zypper >/dev/null 2>&1 && { echo zypper; return 0; } ;;
    esac
    echo ""
}

as_root() {
    if [ "$(id -u)" -eq 0 ]; then
        "$@"
    else
        sudo "$@"
    fi
}

install_pkgs() {
    local pm
    pm="$(detect_pkg_manager)"
    [ -z "$pm" ] && return 1
    case "$pm" in
        apt-get) as_root apt-get update && as_root apt-get install -y "$@" ;;
        dnf)     as_root dnf install -y "$@" ;;
        yum)     as_root yum install -y "$@" ;;
        zypper)  as_root zypper install -y "$@" ;;
        pacman)  as_root pacman -S --noconfirm --needed "$@" ;;
        apk)     as_root apk add --no-cache "$@" ;;
        *)       return 1 ;;
    esac
}

# ─── Linux dependencies ──────────────────────────────────────────────

setup_linux_deps() {
    yellow "-> Checking Linux dependencies..."

    # uidmap (newuidmap/newgidmap) — required for rootless podman
    if command -v newuidmap >/dev/null 2>&1; then
        green "  [OK] newuidmap available (uidmap)"
    else
        yellow "  [!] newuidmap not found — installing uidmap..."
        if install_pkgs uidmap; then
            green "  [OK] uidmap installed"
        else
            yellow "  [!] Failed to install uidmap"
            dim "      Rootless podman requires newuidmap/newgidmap"
            dim "      Install the uidmap package for your distro, then re-run this script"
        fi
    fi

    # /etc/containers/policy.json — required for podman to pull images
    local policy_file="/etc/containers/policy.json"
    local policy_default='{"default":[{"type":"insecureAcceptAnything"}]}'
    if [ -f "$policy_file" ]; then
        green "  [OK] $policy_file exists"
    else
        yellow "  [!] $policy_file not found — creating..."
        if [ -w /etc/containers ] 2>/dev/null || { mkdir -p /etc/containers 2>/dev/null && [ -w /etc/containers ]; }; then
            printf '%s\n' "$policy_default" > "$policy_file"
            green "  [OK] Created $policy_file"
        elif sudo mkdir -p /etc/containers 2>/dev/null && printf '%s\n' "$policy_default" | sudo tee "$policy_file" >/dev/null 2>&1; then
            green "  [OK] Created $policy_file (via sudo)"
        else
            yellow "  [!] Could not create $policy_file (no write permission)"
            dim "      Run manually:"
            dim "      sudo mkdir -p /etc/containers"
            dim "      echo '{\"default\":[{\"type\":\"insecureAcceptAnything\"}]}' | sudo tee /etc/containers/policy.json"
        fi
    fi

    # User namespace — check if unprivileged userns is enabled
    if [ -f /proc/sys/kernel/unprivileged_userns_clone ]; then
        if [ "$(cat /proc/sys/kernel/unprivileged_userns_clone 2>/dev/null)" = "1" ]; then
            green "  [OK] unprivileged user namespaces enabled"
        else
            yellow "  [!] unprivileged user namespaces disabled"
            dim "      Rootless podman requires user namespaces."
            dim "      Enable temporarily:"
            dim "        sudo sysctl -w kernel.unprivileged_userns_clone=1"
            dim "      Enable permanently:"
            dim "        echo 'kernel.unprivileged_userns_clone=1' | sudo tee /etc/sysctl.d/99-userns.conf"
        fi
    fi
}

# ─── SELinux (RHEL family) ──────────────────────────────────────────

setup_selinux() {
    [ "$(detect_linux_distro)" = "rhel" ] || return 0
    command -v getenforce >/dev/null 2>&1 || return 0

    local status
    status="$(getenforce 2>/dev/null)" || return 0
    if [ "$status" = "Disabled" ]; then
        green "  [OK] SELinux disabled"
        return 0
    fi

    yellow "  [!] SELinux is $status — rootless podman containers may fail to run"
    yellow "      Attempting to disable via sudo..."
    if as_root setenforce 0; then
        if [ -f /etc/selinux/config ] && as_root sed -i 's/^SELINUX=.*/SELINUX=disabled/' /etc/selinux/config; then
            green "  [OK] SELinux disabled and persisted in /etc/selinux/config"
        else
            yellow "  [!] SELinux set to permissive for this session; /etc/selinux/config not updated"
        fi
    else
        red "  [X] Cannot disable SELinux: sudo permission denied"
        red "      Rootless podman cannot run containers while SELinux is $status."
        red "      Run the following as root, then re-run this script:"
        red "        setenforce 0"
        red "        sed -i 's/^SELINUX=.*/SELINUX=disabled/' /etc/selinux/config"
        die "SELinux is $status and cannot be disabled without sudo"
    fi
}

# ─── macOS: podman machine ──────────────────────────────────────────

setup_macos_deps() {
    yellow "-> Checking macOS dependencies..."

    local have_brew=false
    if command -v brew &>/dev/null; then
        green "  [OK] Homebrew found"
        have_brew=true
    else
        yellow "  [!] Homebrew not found"
        dim "      Install it first:"
        dim "      /bin/bash -c \"\$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)\""
    fi

    if ! command -v podman &>/dev/null; then
        if $have_brew; then
            yellow "  [!] podman not found — installing via Homebrew..."
            brew install podman
            green "  [OK] podman installed"
        else
            yellow "  [!] podman not found — skipping podman setup until Homebrew is installed"
            return 0
        fi
    else
        green "  [OK] podman available ($(podman --version 2>/dev/null | head -1))"
    fi

    # Empty machine list means none initialized yet (podman machine list
    # exits 0 with an empty table in that case), so check for a real name.
    local machines
    if ! machines="$(podman machine list --format '{{.Name}}' 2>/dev/null)"; then
        yellow "  [!] Cannot query podman machines"
        dim "      Run 'podman machine init --now' manually"
        return 0
    fi
    if [ -n "$machines" ]; then
        if podman machine list 2>/dev/null | grep -qi "currently running"; then
            green "  [OK] podman machine is running"
        else
            yellow "  [!] podman machine configured but not running — starting..."
            if podman machine start; then
                green "  [OK] podman machine started"
            else
                yellow "  [!] Failed to start podman machine. Run 'podman machine start' manually."
            fi
        fi
    else
        yellow "  [!] podman machine not initialized — creating VM..."
        dim "      This will download a VM image and may take a few minutes."
        if podman machine init --now; then
            green "  [OK] podman machine initialized and running"
        else
            yellow "  [!] Failed to initialize podman machine"
            dim "      Run 'podman machine init --now' manually"
        fi
    fi
}

re_sign_macos_binary() {
    # macOS arm64 refuses to run unsigned binaries (Killed: 9), so an
    # ad-hoc signature is mandatory. Retry with sudo when the binary was
    # installed by root into a system directory.
    local bin="$INSTALL_DIR/$BINARY"
    [ -f "$bin" ] || return 0

    if codesign --force --sign - "$bin" 2>/dev/null; then
        green "  [OK] $BINARY re-signed for macOS"
        return 0
    fi
    if command -v sudo &>/dev/null && sudo -n true 2>/dev/null \
        && sudo codesign --force --sign - "$bin" 2>/dev/null; then
        green "  [OK] $BINARY re-signed for macOS (via sudo)"
        return 0
    fi
    red "  [X] Could not re-sign $bin — macOS arm64 requires a signed binary"
    red "      Run manually: sudo codesign --force --sign - $bin"
}

# ─── Podman install (Linux) ──────────────────────────────────────────

install_podman_launcher() {
    if command -v podman &>/dev/null; then
        green "  [OK] podman already available"
        return
    fi

    # Choose podman install dir: same as INSTALL_DIR when system-level, otherwise ~/.local/bin
    local podman_dir="$HOME/.local/bin"
    if [ "$INSTALL_DIR" = "/usr/local/bin" ] || [ "$INSTALL_DIR" = "/usr/bin" ]; then
        podman_dir="$INSTALL_DIR"
    fi

    yellow "-> Installing podman-launcher to $podman_dir..."
    local arch
    arch="$(detect_arch)"
    local launcher_url="https://github.com/89luca89/podman-launcher/releases/latest/download/podman-launcher-${arch}"

    # Download as the invoking user: sudo strips proxy env vars, so fetching
    # from inside `sudo curl` breaks behind a proxy.
    local tmp
    tmp="$(mktemp -d)"
    if ! curl -fsSL --connect-timeout 15 --max-time 300 -o "$tmp/podman" "$launcher_url"; then
        die "Download failed: $launcher_url"
    fi
    chmod +x "$tmp/podman"

    if [ -w "$podman_dir" ]; then
        mkdir -p "$podman_dir"
        mv "$tmp/podman" "$podman_dir/podman"
    else
        as_root mkdir -p "$podman_dir"
        as_root mv "$tmp/podman" "$podman_dir/podman"
    fi
    rm -rf "$tmp"
    green "  [OK] podman-launcher installed to $podman_dir/podman"

    # podman-launcher keeps per-uid state in /var/tmp/podman-static/<uid>.
    # The first user to run it creates the parent directory; without the
    # sticky bit and world-writable mode, every other local user silently
    # fails to initialize their own store.
    if [ "$(id -u)" -eq 0 ] || { command -v sudo &>/dev/null && sudo -n true 2>/dev/null; }; then
        as_root mkdir -p /var/tmp/podman-static
        as_root chmod 1777 /var/tmp/podman-static
    fi

    # Trigger podman-launcher to download the actual podman binary.
    export PATH="$podman_dir:$PATH"
    yellow "-> Triggering podman binary download..."
    if "$podman_dir/podman" --version 2>/dev/null; then
        green "  [OK] podman binary downloaded ($(podman --version 2>/dev/null | head -1))"
    else
        yellow "  [!] podman binary download deferred (will fetch on first use)"
    fi
}

# ─── Container registry mirror ───────────────────────────────────────

setup_registry_mirror() {
    if [ ${#MIRRORS[@]} -eq 0 ]; then
        yellow "-> Skipping registry mirror configuration"
        return
    fi

    local pg_bin="$INSTALL_DIR/$BINARY"
    if [ ! -x "$pg_bin" ]; then
        yellow "  [!] $pg_bin not found, skipping registry mirror configuration"
        return
    fi

    # Reuse the CLI so system/user path selection, merging and migration of
    # the legacy 99-pgcli-docker-mirror.conf file stay in one place.
    yellow "-> Configuring registry mirrors (${MIRRORS[*]})..."
    if "$pg_bin" mirror set "${MIRRORS[@]}"; then
        green "  [OK] registry mirror configuration applied"
    else
        yellow "  [!] Could not configure registry mirrors"
    fi
}

# ─── Image pull ──────────────────────────────────────────────────────

pull_images() {
    if $SKIP_PULL; then
        yellow "-> Skipping image pull (--skip-pull)"
        return
    fi
    if ! command -v podman &>/dev/null; then
        yellow "  [!] podman not available, skipping image pull"
        return
    fi
    # On macOS, ensure machine is running before pulling
    if $IS_MACOS; then
        if ! podman machine list 2>/dev/null | grep -qi "currently running"; then
            yellow "  [!] podman machine not running, skipping image pull (will pull on first use)"
            return
        fi
    fi
    yellow "-> Pulling container images..."
    podman pull "$PG_IMAGE" 2>/dev/null && green "  [OK] PostgreSQL image pulled" || yellow "  [!] Failed to pull PostgreSQL image (will pull on first use)"
    podman pull "$BACKUP_IMAGE" 2>/dev/null && green "  [OK] Backup image pulled" || yellow "  [!] Failed to pull backup image (will pull on first use)"
    # Patroni needs rootless podman host networking, which macOS (podman
    # machine) does not provide — `pg ha` is Linux-only, so skip its image.
    if $IS_LINUX; then
        podman pull "$PATRONI_IMAGE" 2>/dev/null && green "  [OK] Patroni image pulled" || yellow "  [!] Failed to pull Patroni image (will pull on first use)"
    fi
    podman pull "$ETCD_IMAGE" 2>/dev/null && green "  [OK] etcd image pulled" || yellow "  [!] Failed to pull etcd image (will pull on first use)"
}

check_path() {
    # Only need PATH setup when installed to a user-local directory
    if [ "$INSTALL_DIR" = "/usr/local/bin" ] || [ "$INSTALL_DIR" = "/usr/bin" ]; then
        return
    fi

    # Already in PATH — nothing to do
    if command -v "$BINARY" &>/dev/null; then
        return
    fi

    local rc_file=""
    local path_line="export PATH=\"$INSTALL_DIR:\$PATH\""

    # Detect shell and pick the right rc file
    if $IS_MACOS; then
        # macOS default shell is zsh
        rc_file="$HOME/.zshrc"
    else
        case "${SHELL:-}" in
            */zsh) rc_file="$HOME/.zshrc" ;;
            */fish) rc_file="$HOME/.config/fish/config.fish" ;;
            */bash|*/sh)
                if [ -f "$HOME/.bashrc" ]; then
                    rc_file="$HOME/.bashrc"
                elif [ -f "$HOME/.profile" ]; then
                    rc_file="$HOME/.profile"
                fi
                ;;
            *) rc_file="$HOME/.bashrc" ;;
        esac
    fi

    # Check if already present
    if [ -n "$rc_file" ] && [ -f "$rc_file" ] && grep -qF "$INSTALL_DIR" "$rc_file" 2>/dev/null; then
        yellow ""
        yellow "  NOTE: $INSTALL_DIR already in $rc_file, but not in current PATH."
        yellow "  Run: source $rc_file"
        yellow ""
        return
    fi

    if [ -n "$rc_file" ] && [ "$rc_file" != "$HOME/.config/fish/config.fish" ]; then
        printf '\n# Added by pgcli installer\n%s\n' "$path_line" >> "$rc_file"
        green "  [OK] Added $INSTALL_DIR to PATH in $rc_file"
        yellow "  Run: source $rc_file"
    else
        yellow ""
        yellow "  NOTE: Add $INSTALL_DIR to your PATH:"
        yellow "    $path_line"
        yellow ""
    fi
}

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --skip-pull) SKIP_PULL=true ;;
            --skip-binary) SKIP_BINARY=true ;;
            --docker-mirror)
                [ $# -ge 2 ] || die "--docker-mirror requires a host[:port]"
                set_docker_mirror "$2"
                shift
                ;;
            --docker-mirror=*) set_docker_mirror "${1#*=}" ;;
            --registry-mirror)
                [ $# -ge 2 ] || die "--registry-mirror requires REGISTRY=HOST"
                add_registry_mirror "$2"
                shift
                ;;
            --registry-mirror=*) add_registry_mirror "${1#*=}" ;;
            -h|--help)
                echo "Usage: install.sh [VERSION] [--skip-pull] [--skip-binary]"
                echo "                  [--docker-mirror HOST]"
                echo "                  [--registry-mirror REGISTRY=HOST]..."
                echo "  --skip-pull    do not pull container images during install"
                echo "  --skip-binary  keep system initialization (uidmap, policy.json,"
                echo "                 userns, SELinux) but skip downloading the pg"
                echo "                 binary and the podman launcher"
                echo "  --docker-mirror HOST  configure HOST as the Docker Hub mirror"
                echo "                        (default: no mirror)"
                echo "  --registry-mirror REGISTRY=HOST"
                echo "                        configure HOST as the mirror for REGISTRY"
                echo "                        (docker.io, ghcr.io, quay.io); repeatable"
                exit 0
                ;;
            *) VERSION_ARG="$1" ;;
        esac
        shift
    done

    echo "=== pgcli installer ==="
    echo ""

    local os arch version
    os="$(detect_os)"
    arch="$(detect_arch)"

    # Version from argument or latest release (skipped with --skip-binary)
    if $SKIP_BINARY; then
        version="skipped"
    elif [ -n "$VERSION_ARG" ]; then
        version="$VERSION_ARG"
    else
        version="$(latest_version)" || true
        if [ -z "$version" ]; then
            die "Could not determine latest version. Usage: install.sh [VERSION]"
        fi
    fi
    echo "  Version: $version"
    echo "  OS/Arch: $os/$arch"
    echo "  Install: $INSTALL_DIR"
    echo ""

    if $SKIP_BINARY; then
        yellow "-> Skipping pg binary download (--skip-binary)"
        [ -x "$INSTALL_DIR/$BINARY" ] || die "$BINARY not found in $INSTALL_DIR — --skip-binary requires it to be pre-installed"
        green "  [OK] $BINARY already present at $INSTALL_DIR/$BINARY"
    else
        install_binary "$os" "$arch" "$version"
    fi

    if $IS_MACOS; then
        re_sign_macos_binary
        setup_macos_deps
        if [ ${#MIRRORS[@]} -gt 0 ]; then
            yellow "  [!] registry mirror options are applied on Linux only; the podman machine keeps its own registry config"
        fi
    elif $IS_LINUX; then
        if $SKIP_BINARY; then
            yellow "-> Skipping podman launcher download (--skip-binary)"
            command -v podman &>/dev/null || die "podman not found — --skip-binary requires it to be pre-installed"
            green "  [OK] podman already available ($(command -v podman))"
        else
            install_podman_launcher
        fi
        setup_linux_deps
        setup_selinux
        setup_registry_mirror
    fi

    pull_images
    check_path

    echo ""
    green "Installation complete!"
    echo ""
    echo "  Quick start:"
    echo "    pg config init --add default --base-dir ~/pg"
    echo "    pg start"
    echo "    pg status"
    echo ""

    if $IS_MACOS; then
        dim "  macOS notes:"
        dim "    - Podman runs inside a VM (podman machine). Use 'podman machine' to manage it."
        dim "    - Tune VM CPU/memory, e.g. 4 CPUs / 8 GiB (memory in MiB):"
        dim "        podman machine stop && podman machine set --cpus 4 --memory 8192 && podman machine start"
        dim "        Check: podman machine list | podman machine inspect"
        dim "    - For files outside your home directory, add volume mounts via podman machine."
        echo ""
    fi
}

main "$@"
