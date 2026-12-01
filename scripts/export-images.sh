#!/usr/bin/env bash
# Export container images as docker-archive tar files in one flat directory.
# The image list comes from docs/images.md or, with --ansible, from the
# pgcli_images variable in an Ansible group_vars file; without either flag it
# uses docs/images.md when present and falls back to group_vars/all in a
# standalone pgcli-ansible checkout. Archive names follow the offline manifest
# convention, so the directory can be served as-is by `pg http` or any static
# HTTP server.
#
# Images are pulled with --platform before saving: podman save cannot write a
# multi-arch manifest list to docker-archive. HTTP_PROXY / HTTPS_PROXY from the
# environment are inherited by podman and curl.
#
# By default the script also downloads the runtime assets add-ons fetch at
# create time (juicefs / zerofs / duckdb / Litestream host binaries and the
# DocumentDB DEBs) and verifies their pinned SHA-256 digests. Files already in
# the output directory are skipped unless -f is given; --no-assets disables
# the downloads.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

MANIFEST="$REPO_ROOT/docs/images.md"
ANSIBLE_FILE=""
MANIFEST_SET=false
ANSIBLE_SET=false
OUT="$REPO_ROOT/images"
PLATFORM="linux/amd64"
FORCE=false
DRY_RUN=false
WITH_BINARIES=false
WITH_ASSETS=true

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
warn() { printf 'WARN: %s\n' "$*" >&2; }

usage() {
    cat <<EOF
Usage: $(basename "$0") [options]

Export container images as docker-archive tar files in a flat directory.

Image source (one of):
      --manifest FILE   Markdown table list (default: docs/images.md)
      --ansible FILE    pgcli_images list from an Ansible group_vars file;
                        archive names are taken from each entry
                        Without either flag: docs/images.md when it exists,
                        otherwise group_vars/all/main.yml (or its .example).

Options:
  -o, --output DIR      output directory (default: $OUT)
      --platform ARCH   platform to pull (default: $PLATFORM)
  -b, --binaries        also emit the pg binary (always rebuilt for
                        --platform) and the podman-launcher binary, named as
                        the Ansible roles expect: pg and
                        podman-launcher-linux_<arch>
      --no-assets       skip the runtime assets (juicefs/zerofs/duckdb/
                        Litestream binaries and the DocumentDB DEBs) that
                        add-ons download at create time
  -f, --force           re-export archives and re-download assets that
                        already exist
  -n, --dry-run         print the planned exports without pulling or saving
  -h, --help            show this help

Archive names match the offline manifest convention:
  <repository-basename>_<tag>.tar    e.g. pgcli-pg_18-2.59.3.tar

--binaries rebuilds pg with go and make on every run, so the exported binary
always matches the current checkout; hosts without that toolchain skip it.
The launcher needs curl; set PODMAN_LAUNCHER_URL to fetch it from a mirror
instead of:
  https://github.com/89luca89/podman-launcher/releases/latest/download/podman-launcher-<arch>

The runtime assets keep their upstream file names, because
PGCLI_DOWNLOAD_MIRROR resolves create-time downloads as
<mirror>/<basename>; each is verified against the SHA-256 pgcli pins and left
untouched when the file already exists. Like the images, they need curl and
honour HTTP_PROXY / HTTPS_PROXY.

After exporting, serve the directory with:
  pg http start --listen 0.0.0.0 --port 18080 --dir DIR
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -o|--output)
            [[ $# -ge 2 ]] || die "missing value for $1"
            OUT=$2; shift 2 ;;
        --output=*)   OUT=${1#*=}; shift ;;
        --platform)
            [[ $# -ge 2 ]] || die "missing value for $1"
            PLATFORM=$2; shift 2 ;;
        --platform=*) PLATFORM=${1#*=}; shift ;;
        -b|--binaries) WITH_BINARIES=true; shift ;;
        --no-assets)  WITH_ASSETS=false; shift ;;
        -f|--force)   FORCE=true; shift ;;
        -n|--dry-run) DRY_RUN=true; shift ;;
        --manifest)
            [[ $# -ge 2 ]] || die "missing value for $1"
            MANIFEST=$2; MANIFEST_SET=true; shift 2 ;;
        --manifest=*) MANIFEST=${1#*=}; MANIFEST_SET=true; shift ;;
        --ansible)
            [[ $# -ge 2 ]] || die "missing value for $1"
            ANSIBLE_FILE=$2; ANSIBLE_SET=true; shift 2 ;;
        --ansible=*)  ANSIBLE_FILE=${1#*=}; ANSIBLE_SET=true; shift ;;
        -h|--help)    usage; exit 0 ;;
        *)            die "unknown option: $1 (try --help)" ;;
    esac
done

[[ $MANIFEST_SET == true && $ANSIBLE_SET == true ]] \
    && die "--manifest and --ansible are mutually exclusive"
[[ -n $OUT ]] || die "output directory must not be empty"
[[ -n $PLATFORM ]] || die "platform must not be empty"

# A standalone pgcli-ansible checkout has no docs/images.md; its image list is
# the pgcli_images block in group_vars/all (main.yml when configured, else the
# committed .example).
if [[ $MANIFEST_SET != true && $ANSIBLE_SET != true && ! -r $MANIFEST ]]; then
    for f in "$REPO_ROOT/group_vars/all/main.yml" \
             "$REPO_ROOT/group_vars/all/main.yml.example"; do
        if [[ -r $f ]]; then
            ANSIBLE_FILE=$f
            ANSIBLE_SET=true
            break
        fi
    done
fi

if [[ $ANSIBLE_SET == true ]]; then
    [[ -r $ANSIBLE_FILE ]] || die "cannot read Ansible file: $ANSIBLE_FILE"
else
    [[ -r $MANIFEST ]] || die "cannot read image manifest: $MANIFEST (try --ansible FILE)"
fi

BIN_OS=${PLATFORM%%/*}
BIN_ARCH=${PLATFORM#*/}
BIN_ARCH=${BIN_ARCH%%/*}
PODMAN_LAUNCHER_URL=${PODMAN_LAUNCHER_URL:-}
if [[ $WITH_BINARIES == true ]]; then
    [[ $BIN_OS == linux ]] || die "--binaries exports Linux binaries; got platform '$PLATFORM'"
    case $BIN_ARCH in
        amd64|arm64) ;;
        *) die "--binaries supports linux/amd64 and linux/arm64; got platform '$PLATFORM'" ;;
    esac
    : "${PODMAN_LAUNCHER_URL:=https://github.com/89luca89/podman-launcher/releases/latest/download/podman-launcher-$BIN_ARCH}"
fi

images=()
archives=()
declare -A seen=()
declare -A archive_owner=()

derive_archive() {
    local name=${1##*/}
    printf '%s.tar\n' "${name//:/_}"
}

add_entry() {
    local image=$1 archive=$2
    [[ -n $image ]] || return 0
    [[ -n ${seen[$image]:-} ]] && return 0
    [[ $archive =~ ^[[:alnum:]._+-]+\.tar$ ]] \
        || die "invalid archive name for $image: '$archive'"
    if [[ -n ${archive_owner[$archive]:-} ]]; then
        die "archive name collision: '$archive' is used by both ${archive_owner[$archive]} and $image"
    fi
    seen[$image]=1
    archive_owner[$archive]=$image
    images+=("$image")
    archives+=("$archive")
}

# Build the pg binary for the selected platform on every run, so the exported
# artifact always matches the current checkout. Hosts without a Go toolchain
# skip the binary instead of failing the image export. BINARY is overridden so
# the checkout's bin/pg (possibly built for this host) is left untouched.
export_pg_binary() {
    local dest="$OUT/pg" staged="pg-export-$$"
    if ! command -v go >/dev/null 2>&1 || ! command -v make >/dev/null 2>&1; then
        printf 'SKIP    %s (go or make not found in PATH)\n' "$dest"
        return 0
    fi
    printf 'BUILD   pg (%s)\n' "$PLATFORM"
    if ! GOOS="$BIN_OS" GOARCH="$BIN_ARCH" \
        make -C "$REPO_ROOT" build BINARY="$staged" >/dev/null; then
        rm -f "$REPO_ROOT/bin/$staged"
        printf 'FAIL    pg: make build failed\n' >&2
        return 1
    fi
    if ! install -m 0755 "$REPO_ROOT/bin/$staged" "$dest.tmp"; then
        rm -f "$REPO_ROOT/bin/$staged" "$dest.tmp"
        printf 'FAIL    pg: could not stage %s\n' "$dest" >&2
        return 1
    fi
    rm -f "$REPO_ROOT/bin/$staged"
    if ! mv -f "$dest.tmp" "$dest"; then
        rm -f "$dest.tmp"
        printf 'FAIL    pg: could not finalize %s\n' "$dest" >&2
        return 1
    fi
    printf 'OK      %s\n' "$dest"
}

# The launcher is a bootstrap binary, not the podman tree itself: on first use
# it downloads the static podman build (see the offline docs).
export_podman_launcher() {
    local dest="$OUT/podman-launcher-linux_${BIN_ARCH}"
    if [[ -f $dest && $FORCE != true ]]; then
        printf 'SKIP    %s (exists)\n' "$dest"
        return 0
    fi
    command -v curl >/dev/null 2>&1 || die "curl not found in PATH (required by --binaries)"
    printf 'FETCH   %s\n' "$PODMAN_LAUNCHER_URL"
    if ! curl -fsSL --connect-timeout 15 --max-time 300 -o "$dest.tmp" "$PODMAN_LAUNCHER_URL"; then
        rm -f "$dest.tmp"
        printf 'FAIL    podman-launcher: download failed\n' >&2
        return 1
    fi
    if ! { chmod 0755 "$dest.tmp" && mv -f "$dest.tmp" "$dest"; }; then
        rm -f "$dest.tmp"
        printf 'FAIL    podman-launcher: could not finalize %s\n' "$dest" >&2
        return 1
    fi
    printf 'OK      %s\n' "$dest"
}

# The runtime assets add-ons download at create time, at the versions pgcli
# pins (internal/config for juicefs/zerofs/duckdb, internal/sqlite for
# Litestream, internal/podman/ext_catalog for the DocumentDB DEBs). The names
# must match the upstream assets: PGCLI_DOWNLOAD_MIRROR resolves these
# downloads as <mirror>/<basename>. DuckDB ships amd64 only.
runtime_assets() {
    case $BIN_ARCH in
        amd64)
            printf '%s|%s|%s\n' \
                "juicefs-1.4.1-linux-amd64.tar.gz" \
                "https://github.com/juicedata/juicefs/releases/download/v1.4.1/juicefs-1.4.1-linux-amd64.tar.gz" \
                "01ee09a21a9351a465e09906f113845e1c6a19bea70f530e5e2b2125b2dd3b82"
            printf '%s|%s|%s\n' \
                "duckdb_cli-linux-amd64.zip" \
                "https://github.com/duckdb/duckdb/releases/download/v1.5.6/duckdb_cli-linux-amd64.zip" \
                "6e89deac1ebbc36eed0291caf8b567b030c7b86ac35998f71854e22b3c5d5e2f"
            printf '%s|%s|%s\n' \
                "duckdb-cli-linux-amd64.tar.gz" \
                "https://github.com/duckdb/duckdb/releases/download/v2.0.0/duckdb-cli-linux-amd64.tar.gz" \
                "c6507206baf7793c6013dbd82368469a45f20dc0e17a6f92f204602f652ed2bc"
            printf '%s|%s|%s\n' \
                "litestream-0.5.17-linux-x86_64.tar.gz" \
                "https://github.com/benbjohnson/litestream/releases/download/v0.5.17/litestream-0.5.17-linux-x86_64.tar.gz" \
                "cfb371176d164437ae869f8351cfde49bd1804ae71c61923f75c9cba9c9c006d"
            printf '%s|%s|%s\n' \
                "ubuntu24.04-postgresql-18-documentdb_1.0-0_amd64.deb" \
                "https://github.com/documentdb/documentdb/releases/download/v1.0-0/ubuntu24.04-postgresql-18-documentdb_1.0-0_amd64.deb" \
                "cc26f8225af13233f901f86292d5a8373276654454c671316cd603d20378fdbf"
            printf '%s|%s|%s\n' \
                "libicu74_74.2-1ubuntu3.1_amd64.deb" \
                "https://archive.ubuntu.com/ubuntu/pool/main/i/icu/libicu74_74.2-1ubuntu3.1_amd64.deb" \
                "c9a70989678660eed9a1e904c74fa043da8bec8e2036856fc16e31ced79b04f8"
            ;;
        arm64)
            printf '%s|%s|%s\n' \
                "juicefs-1.4.1-linux-arm64.tar.gz" \
                "https://github.com/juicedata/juicefs/releases/download/v1.4.1/juicefs-1.4.1-linux-arm64.tar.gz" \
                "1015ade83a7a93180a29f6c93ee5780a3eda52522331934ef2ef0cc0921995fd"
            printf '%s|%s|%s\n' \
                "litestream-0.5.17-linux-arm64.tar.gz" \
                "https://github.com/benbjohnson/litestream/releases/download/v0.5.17/litestream-0.5.17-linux-arm64.tar.gz" \
                "f8ca4a050095c1efbda2c4365172e61bf9d955ea0d9ac42f448b52e51819baa5"
            printf '%s|%s|%s\n' \
                "ubuntu24.04-postgresql-18-documentdb_1.0-0_arm64.deb" \
                "https://github.com/documentdb/documentdb/releases/download/v1.0-0/ubuntu24.04-postgresql-18-documentdb_1.0-0_arm64.deb" \
                "6afc91e21b72990d1d43421b79e4484d7cd55366c1d0436fa71f4cc2f119d6eb"
            printf '%s|%s|%s\n' \
                "libicu74_74.2-1ubuntu3.1_arm64.deb" \
                "https://ports.ubuntu.com/ubuntu-ports/pool/main/i/icu/libicu74_74.2-1ubuntu3.1_arm64.deb" \
                "48f93acf50dcf237a8d58ce366730a28438ce52d3f06d7a2a88b51261dd791f7"
            ;;
    esac
    # ZeroFS ships one multi-platform tarball with a single digest.
    printf '%s|%s|%s\n' \
        "zerofs-pgo-multiplatform.tar.gz" \
        "https://github.com/Barre/ZeroFS/releases/download/v2.3.5/zerofs-pgo-multiplatform.tar.gz" \
        "367b2e79e05167af8409b28322f21b1ae5de033fc40820a3c27684a9974a56f2"
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    else
        shasum -a 256 "$1" | awk '{print $1}'
    fi
}

export_asset() {
    local name=$1 url=$2 sha=$3 dest="$OUT/$1"
    if [[ -f $dest && $FORCE != true ]]; then
        printf 'SKIP    %s (exists)\n' "$dest"
        return 0
    fi
    printf 'FETCH   %s\n' "$url"
    if ! curl -fsSL --connect-timeout 15 --max-time 600 -o "$dest.tmp" "$url"; then
        rm -f "$dest.tmp"
        printf 'FAIL    %s: download failed\n' "$name" >&2
        return 1
    fi
    local got
    if ! got=$(sha256_of "$dest.tmp"); then
        rm -f "$dest.tmp"
        printf 'FAIL    %s: could not hash the download\n' "$name" >&2
        return 1
    fi
    if [[ $got != "$sha" ]]; then
        rm -f "$dest.tmp"
        printf 'FAIL    %s: sha256 mismatch (got %s, want %s)\n' "$name" "$got" "$sha" >&2
        return 1
    fi
    if ! mv -f "$dest.tmp" "$dest"; then
        rm -f "$dest.tmp"
        printf 'FAIL    %s: could not finalize %s\n' "$name" "$dest" >&2
        return 1
    fi
    printf 'OK      %s\n' "$dest"
}

if [[ $ANSIBLE_SET == true ]]; then
    # Extract image/archive pairs from the pgcli_images block. Entries are
    # "- image: ..." lines; archive is an optional following key.
    while IFS=$'\t' read -r image archive; do
        [[ -n $archive ]] || archive=$(derive_archive "$image")
        add_entry "$image" "$archive"
    done < <(
        awk -F: '
            function trim(v) {
                gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
                gsub(/^["\047]|["\047]$/, "", v)
                return v
            }
            function flush() { if (have) print img "\t" arch; have = 0 }
            /^pgcli_images:[[:space:]]*$/ { in_block = 1; next }
            in_block {
                if ($0 ~ /^[^[:space:]#]/) { flush(); in_block = 0; next }
                if ($1 ~ /^[[:space:]]*- image$/) {
                    flush()
                    img = trim(substr($0, index($0, ":") + 1))
                    arch = ""; have = 1
                } else if ($1 ~ /^[[:space:]]*image$/) {
                    img = trim(substr($0, index($0, ":") + 1))
                } else if ($1 ~ /^[[:space:]]*archive$/) {
                    arch = trim(substr($0, index($0, ":") + 1))
                }
            }
            END { if (in_block) flush() }
        ' "$ANSIBLE_FILE"
    )
else
    # Table rows carry the repository and tag in the first two columns:
    #   | `ghcr.io/mars-base/pgcli/pgcli-pg` | `18-2.59.3` | ...
    while IFS= read -r image; do
        add_entry "$image" "$(derive_archive "$image")"
    done < <(
        awk -F'|' '
            /^\|[[:space:]]*`/ {
                img = $2; tag = $3
                gsub(/`|[[:space:]]/, "", img)
                gsub(/`|[[:space:]]/, "", tag)
                if (img != "" && tag != "") print img ":" tag
            }
        ' "$MANIFEST"
    )
fi

(( ${#images[@]} > 0 )) || die "no images found in ${ANSIBLE_FILE:-$MANIFEST}"

if [[ $DRY_RUN == true ]]; then
    for i in "${!images[@]}"; do
        printf 'WOULD  %s -> %s/%s\n' "${images[$i]}" "$OUT" "${archives[$i]}"
    done
    bin_count=0
    if [[ $WITH_BINARIES == true ]]; then
        bin_count=2
        printf 'WOULD  build pg (%s) -> %s/pg\n' "$PLATFORM" "$OUT"
        printf 'WOULD  fetch %s -> %s/podman-launcher-linux_%s\n' \
            "$PODMAN_LAUNCHER_URL" "$OUT" "$BIN_ARCH"
    fi
    asset_count=0
    if [[ $WITH_ASSETS == true ]]; then
        while IFS='|' read -r name url sha; do
            printf 'WOULD  fetch %s -> %s/%s\n' "$url" "$OUT" "$name"
            asset_count=$((asset_count + 1))
        done < <(runtime_assets)
    fi
    printf '\nDry run: %d image(s), %d binary artifact(s), %d runtime asset(s); nothing pulled, built, saved, or downloaded.\n' \
        "${#images[@]}" "$bin_count" "$asset_count"
    exit 0
fi

command -v podman >/dev/null 2>&1 || die "podman not found in PATH"
if [[ $WITH_ASSETS == true ]]; then
    command -v curl >/dev/null 2>&1 || die "curl not found in PATH (required for runtime assets)"
fi
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"

bin_failed=0
if [[ $WITH_BINARIES == true ]]; then
    printf '== Binaries ==\n'
    export_pg_binary || bin_failed=$((bin_failed + 1))
    export_podman_launcher || bin_failed=$((bin_failed + 1))
    printf '\n'
fi

asset_failed=0
if [[ $WITH_ASSETS == true ]]; then
    printf '== Runtime assets ==\n'
    while IFS='|' read -r name url sha; do
        export_asset "$name" "$url" "$sha" || asset_failed=$((asset_failed + 1))
    done < <(runtime_assets)
    printf '\n'
fi

exported=0
skipped=0
failed=0
failures=()

for i in "${!images[@]}"; do
    image=${images[$i]}
    archive="$OUT/${archives[$i]}"

    if [[ -f $archive && $FORCE != true ]]; then
        printf 'SKIP    %s (exists)\n' "$archive"
        skipped=$((skipped + 1))
        continue
    fi

    printf 'PULL    %s (%s)\n' "$image" "$PLATFORM"
    if ! podman pull --platform "$PLATFORM" "$image" >/dev/null 2>&1; then
        if podman image exists "$image" 2>/dev/null; then
            warn "$image: pull failed, using the local image"
        else
            printf 'FAIL    %s: pull failed and no local image\n' "$image" >&2
            failures+=("$image")
            failed=$((failed + 1))
            continue
        fi
    fi

    tmp="$archive.tmp"
    rm -f "$tmp"
    if podman save --format docker-archive -o "$tmp" "$image" >/dev/null 2>&1; then
        mv -f "$tmp" "$archive"
        printf 'OK      %s\n' "$archive"
        exported=$((exported + 1))
    else
        rm -f "$tmp"
        printf 'FAIL    %s: podman save failed\n' "$image" >&2
        failures+=("$image")
        failed=$((failed + 1))
    fi
done

printf '\nExported: %d  Skipped: %d  Failed: %d\n' "$exported" "$skipped" "$failed"
printf 'Output:   %s\n' "$OUT"

if (( failed > 0 )); then
    printf 'Failed images:\n' >&2
    printf '  %s\n' "${failures[@]}" >&2
fi
if (( bin_failed > 0 )); then
    printf 'Failed binaries: see the FAIL lines above\n' >&2
fi
if (( asset_failed > 0 )); then
    printf 'Failed runtime assets: see the FAIL lines above\n' >&2
fi
if (( failed > 0 || bin_failed > 0 || asset_failed > 0 )); then
    exit 1
fi

cat <<EOF

Serve this directory as an offline image source:
  pg http start --listen 0.0.0.0 --port 18080 --dir "$OUT"

Then set pgcli_http_url in group_vars/all/main.yml to:
  http://<server>:18080
EOF
