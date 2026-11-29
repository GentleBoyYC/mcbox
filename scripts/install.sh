#!/usr/bin/env bash
#
# mcbox installer: put the binary on PATH and (optionally) make an interactive SSH
# login drop straight into mcbox.
#
# Design constraints, in the order they shaped this file:
#
#   1. It edits ~/.bashrc, which is the file that decides whether an operator can
#      get a shell at all. A mistake here locks someone out of a remote VPS with
#      no console access, so every write is backed up and atomic, and the hook it
#      installs can always be bypassed.
#   2. It must be idempotent. Running it twice must not append the hook twice.
#   3. It must never break `scp`, `rsync` or `ssh host 'cmd'`. Those are
#      non-interactive shells; the hook is guarded so it cannot fire in them.
#   4. It must not loop. Once mcbox exits, the shell must stay a normal prompt.
#
# The SSH hook mechanism, and why it cannot loop, is explained in full at
# write_bashrc_hook() below.

set -euo pipefail

# -----------------------------------------------------------------------------
# Constants
# -----------------------------------------------------------------------------

readonly PROGRAM_NAME="mcbox"
readonly BINARY_NAME="mcbox"

# Marker lines delimit the managed block. They are matched literally when the
# block is replaced or removed, so a re-run edits the existing block in place
# instead of stacking a second copy — that is what makes the hook idempotent.
readonly HOOK_BEGIN="# >>> mcbox ssh takeover >>>"
readonly HOOK_END="# <<< mcbox ssh takeover <<<"

# Where the binary goes. PREFIX/DESTDIR follow the usual conventions so that a
# distribution packager can stage it; a plain `curl | sudo bash` run lands in
# /usr/local/bin, which is on every sane PATH.
readonly PREFIX="${PREFIX:-/usr/local}"
readonly DESTDIR="${DESTDIR:-}"

# GitHub Releases coordinates.
#
# REPO_SLUG is the owner/repo that publishes the tagged binaries. One directory
# is published per tag, and this script assumes exactly this layout:
#
#   <RELEASE_BASE_URL>/<tag>/mcbox-linux-amd64
#   <RELEASE_BASE_URL>/<tag>/mcbox-linux-arm64
#   <RELEASE_BASE_URL>/<tag>/checksums.txt
#
# MCBOX_RELEASE_BASE_URL overrides the whole base URL, which matters for three
# real cases — not only for tests:
#
#   * a mirror: a host that cannot reach github.com can be pointed at a proxy
#     serving the same directory layout;
#   * a fork: a downstream build publishes under its own owner/repo, not
#     GentleBoyYC's;
#   * offline tests: file:///tmp/fakerelease makes the entire download path
#     exercisable with no network at all.
#
# --release-base-url sets the same base and exists so a script can pass it as a
# flag instead of having to prefix the command with an environment assignment.
#
# Neither variable is `readonly`: parse_args rewrites RELEASE_BASE_URL for
# --release-base-url, and MCBOX_GITHUB_API comes from the environment.
readonly REPO_SLUG="GentleBoyYC/mcbox"
RELEASE_BASE_URL="${MCBOX_RELEASE_BASE_URL:-https://github.com/${REPO_SLUG}/releases/download}"

# GitHub API root, used only to resolve "latest" when no --version was given.
# Overridable so the lookup can be stubbed in tests (and so a mirror that fronts
# the API needs no code change).
MCBOX_GITHUB_API="${MCBOX_GITHUB_API:-https://api.github.com}"

# Exit codes, matching cmd/mcbox: 0 ok, 1 failure, 2 usage/preflight.
readonly EXIT_USAGE=2

# -----------------------------------------------------------------------------
# Output helpers
# -----------------------------------------------------------------------------

# Colors only when talking to a terminal, so that `install.sh | tee log` does not
# fill the log with escape codes.
if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
    readonly C_RESET=$'\033[0m'
    readonly C_BOLD=$'\033[1m'
    readonly C_DIM=$'\033[2m'
    readonly C_OK=$'\033[32m'
    readonly C_WARN=$'\033[33m'
    readonly C_ERR=$'\033[31m'
else
    readonly C_RESET=""
    readonly C_BOLD=""
    readonly C_DIM=""
    readonly C_OK=""
    readonly C_WARN=""
    readonly C_ERR=""
fi

say()  { printf '%s\n' "$*"; }
ok()   { printf '%s%s%s %s\n' "$C_OK" "✓" "$C_RESET" "$*"; }
warn() { printf '%s%s%s %s\n' "$C_WARN" "!" "$C_RESET" "$*" >&2; }
die()  { printf '%s%s%s %s\n' "$C_ERR" "✗" "$C_RESET" "$*" >&2; exit 1; }
die_usage() { printf '%s%s%s %s\n' "$C_ERR" "✗" "$C_RESET" "$*" >&2; exit "$EXIT_USAGE"; }

usage() {
    cat <<EOF
${C_BOLD}${PROGRAM_NAME} installer${C_RESET}

Installs the ${PROGRAM_NAME} binary and, optionally, an SSH login hook that opens
${PROGRAM_NAME} automatically when you connect over SSH.

${C_BOLD}Usage${C_RESET}
  ./install.sh [OPTIONS]
  curl -fsSL https://raw.githubusercontent.com/${REPO_SLUG}/main/scripts/install.sh | bash
  curl -fsSL .../install.sh | bash -s -- --version v0.1.0

${C_BOLD}Options${C_RESET}
  --binary PATH        Install this pre-built binary instead of building one
                       (default: ./${BINARY_NAME}, then ./dist/${BINARY_NAME})
  --version VER        Download this release from GitHub Releases instead of
                       using a local binary. Both v0.1.0 and 0.1.0 are accepted;
                       without --version the latest release is resolved
  --from-source        Never download: require a local binary built from source
  --cn                 Accelerate the download through a GitHub mirror (for
                       mainland-China servers). Tried first, then GitHub direct;
                       the SHA-256 check is unchanged either way
  --no-cn              Never use a mirror, even if the timezone looks Chinese
  --release-base-url URL
                       Download releases from URL instead of
                       https://github.com/${REPO_SLUG}/releases/download
                       (same as MCBOX_RELEASE_BASE_URL; set it to a mirror or a
                       file:// path to test offline)
  --no-hook            Install the binary only; do not touch ~/.bashrc
  --uninstall-hook     Remove the SSH takeover block from ~/.bashrc, leaving the
                       binary in place
  --uninstall          Remove the hook AND the installed binary
  --dry-run            Print what would change, change nothing
  -h, --help           Show this help

${C_BOLD}Environment${C_RESET}
  PREFIX               Install prefix (default: /usr/local)
  DESTDIR              Staging root for packaging (default: empty)
  MCBOX_RELEASE_BASE_URL
                       Release download base URL (default: the GitHub Releases
                       URL for ${REPO_SLUG})
  MCBOX_GITHUB_API     GitHub API root used to resolve the latest tag
                       (default: https://api.github.com)
  MCBOX_CN=1           Same as --cn: use the GitHub mirror (0 disables it)
  MCBOX_DISABLE=1      Documented opt-out: the installed hook checks this and
                       stays out of the way, so a broken TUI can always be
                       bypassed without editing ~/.bashrc

${C_BOLD}Mainland China${C_RESET}
  ${C_DIM}curl -fsSL .../install.sh | bash -s -- --cn${C_RESET} downloads the binary through a
  GitHub proxy and falls back to GitHub direct if the proxy is down. The release
  checksum is always verified, so a mirror cannot substitute different bytes.

${C_BOLD}The hook only fires for interactive shells opened over SSH.${C_RESET} Non-interactive
shells (${C_DIM}scp${C_RESET}, ${C_DIM}rsync${C_RESET}, ${C_DIM}ssh host 'cmd'${C_RESET}) are never affected, and pressing Q
or Ctrl+C inside ${PROGRAM_NAME} returns you to a normal bash prompt. It also fires
after ${C_DIM}sudo -i${C_RESET}, where sudo has stripped SSH_CONNECTION from the environment.
EOF
}

# -----------------------------------------------------------------------------
# Privilege handling
# -----------------------------------------------------------------------------

# reexec_with_sudo re-runs this script under sudo when a privileged step is needed.
#
# It re-executes the script rather than wrapping individual commands in sudo so
# that the whole run has one consistent view of $HOME and $PATH, and so that the
# sudo password is asked for once. The re-exec is guarded by MCBOX_SUDO_REEXEC so
# a sudoers policy that silently ignores sudo can never produce a fork bomb.
reexec_with_sudo() {
    if [ "${MCBOX_SUDO_REEXEC:-}" = "1" ]; then
        # Already re-executed and still not root: sudo is not escalating. Do not
        # loop — explain the exact command the operator should run instead.
        return 1
    fi
    if ! command -v sudo >/dev/null 2>&1; then
        return 1
    fi
    # With no script file on disk there is nothing to hand to sudo but a string to
    # re-download, so let main() print that instead of re-executing a bare bash.
    if running_from_stdin; then
        return 1
    fi

    warn "root is required to write to $(dirname "$install_path"); re-running with sudo"
    # ${0} may be a relative path, and sudo resets the cwd to /root, so resolve it
    # to an absolute path first.
    script_path="$0"
    case "$script_path" in
        /*) : ;;
        *) script_path="$(cd "$(dirname "$script_path")" && pwd)/$(basename "$script_path")" ;;
    esac

    MCBOX_SUDO_REEXEC=1 exec sudo -- \
        env "MCBOX_SUDO_REEXEC=1" \
        "PREFIX=$PREFIX" "DESTDIR=$DESTDIR" \
        "HOME=$HOME" \
        "MCBOX_RELEASE_BASE_URL=$RELEASE_BASE_URL" \
        "MCBOX_GITHUB_API=$MCBOX_GITHUB_API" \
        "${script_path}" "$@"
}

# running_from_stdin is true when bash is reading this script off a pipe, i.e. the
# documented `curl -fsSL .../install.sh | bash` form.
#
# In that case there is no script file to re-exec, so "$0" cannot be handed to
# sudo. The subtlety that matters here: BASH_SOURCE[0] is NOT reliable for this.
# At the top level of a piped script it is empty, but *inside a function* bash
# sets it to the interpreter name ("bash"), so `[ -z "${BASH_SOURCE[0]:-}" ]` is
# false by the time any function observes it — every "re-run it yourself" message
# would then print `sudo bash <args>`, which installs nothing and drops the
# operator into an interactive root shell.
#
# The dependable signal is $0: when bash reads a script from stdin, $0 is the
# interpreter ("bash", "/usr/bin/bash", "sh", ...) and is not a readable file.
running_from_stdin() {
    case "${0:-}" in
        ""|-bash|-sh|bash|*/bash|sh|*/sh|dash|*/dash|zsh|*/zsh) return 0 ;;
    esac
    # Any other $0 must be an actual file for it to be re-executable.
    [ ! -f "$0" ]
}

# render_manual_command prints the exact command to run when sudo is unavailable or
# did not escalate. Printing it beats failing with "permission denied".
render_manual_command() {
    if running_from_stdin; then
        printf '\n  Save the script, then run it with sudo:\n\n' \
            "    curl -fsSL https://raw.githubusercontent.com/${REPO_SLUG}/main/scripts/install.sh -o install.sh" \
            "    sudo bash install.sh$(printf ' %q' "$@")"
        return 0
    fi
    printf '\n  Run it yourself with:\n\n    sudo %s\n\n' \
        "$(printf '%q ' "$0" "$@")"
}

# -----------------------------------------------------------------------------
# Platform detection
# -----------------------------------------------------------------------------

# detect_os validates the platform. mcbox manages Docker containers, reads
# /proc/meminfo and chowns bind mounts, so it is a Linux tool; pretending to
# support anything else would produce a binary that fails in confusing ways.
detect_os() {
    os_name="$(uname -s 2>/dev/null || echo unknown)"
    case "$os_name" in
        Linux)
            say "${C_DIM}platform:${C_RESET} linux"
            ;;
        Darwin)
            die "macOS is not supported: mcbox manages Linux Docker hosts over SSH.
  Install it on the Linux server instead, or run it from WSL2 on Windows."
            ;;
        CYGWIN*|MINGW*|MSYS*)
            die "Windows shells (Git Bash / MSYS / Cygwin) are not supported here.
  mcbox is installed on the Linux server you want to manage, not on your desktop.
  Use WSL2 and run this script inside it, or run it over SSH on the target host."
            ;;
        *)
            die "unsupported operating system '$os_name': mcbox targets Linux only
  (it reads /proc/meminfo, chowns bind mounts and drives the Docker daemon)."
            ;;
    esac
}

# detect_arch maps `uname -m` onto the GOARCH the release binaries are built for.
detect_arch() {
    machine="$(uname -m 2>/dev/null || echo unknown)"
    case "$machine" in
        x86_64|amd64)
            arch="amd64"
            ;;
        aarch64|arm64)
            arch="arm64"
            ;;
        armv7l|armv6l)
            die "32-bit ARM ($machine) is not supported: Minecraft needs a 64-bit JVM.
  Use a 64-bit OS image (aarch64) instead."
            ;;
        i686|i386)
            die "32-bit x86 ($machine) is not supported: Minecraft needs a 64-bit JVM."
            ;;
        *)
            die "unsupported architecture '$machine': mcbox publishes amd64 (x86_64)
  and arm64 (aarch64) binaries only."
            ;;
    esac
    say "${C_DIM}architecture:${C_RESET} $arch"
}

# -----------------------------------------------------------------------------
# Binary install
# -----------------------------------------------------------------------------

find_source_binary() {
    for candidate in "$explicit_binary" "./${BINARY_NAME}" "./dist/${BINARY_NAME}" "./build/${BINARY_NAME}"; do
        [ -n "$candidate" ] || continue
        if [ -f "$candidate" ]; then
            printf '%s' "$candidate"
            return 0
        fi
    done
    return 1
}

# -----------------------------------------------------------------------------
# Release download
# -----------------------------------------------------------------------------
#
# The headline install command is
#
#   curl -fsSL https://raw.githubusercontent.com/<repo>/main/scripts/install.sh | bash
#
# run on a bare VPS where no binary exists at all. Everything in this section
# exists to make that command work, and to make it safe: a shell | bash installer
# that fetches a binary is a remote-code-execution channel by construction, so the
# download is pinned to a tag and verified against checksums.txt before it is ever
# renamed onto PATH. There is no "just in case it fails" fallback to an
# unverified binary.

# choose_downloader prints the downloader to use and dies when there is none.
#
# curl is preferred because it is also the tool this script's own one-liner needs,
# so a host that ran the abbreviated command already has it. wget is the fallback
# for minimal images that ship busybox.
choose_downloader() {
    if command -v curl >/dev/null 2>&1; then
        printf 'curl'
        return 0
    fi
    if command -v wget >/dev/null 2>&1; then
        printf 'wget'
        return 0
    fi
    die "neither curl nor wget is installed, so the release cannot be downloaded.
  Install one of them first, e.g.:

    apt-get install -y curl        # Debian/Ubuntu
    apk add --no-cache curl        # Alpine
    dnf install -y curl            # Fedora/RHEL

  or build from source and install a local binary with --from-source."
}

# fetch_to_stdout prints the body of URL on stdout and returns non-zero on any
# HTTP/transport error (-f), so a 404 page is never mistaken for content.
fetch_to_stdout() {
    url="$1"
    case "$downloader" in
        curl) curl -fsSL -o - "$url" ;;
        wget) wget -q -O - "$url" ;;
        *) return 1 ;;
    esac
}

# download_to_file writes URL to FILE, overwriting it.
#
# The exit status is the downloader's, and the caller deletes the file when it is
# non-zero: curl/wget both leave a partial file behind on a dropped connection.
download_to_file() {
    url="$1"
    out="$2"
    case "$downloader" in
        curl) curl -fsSL --connect-timeout 15 --max-time 300 -o "$out" "$url" ;;
        wget) wget -q --timeout=300 -O "$out" "$url" ;;
        *) return 1 ;;
    esac
}

# -----------------------------------------------------------------------------
# Mainland-China acceleration for the download itself
# -----------------------------------------------------------------------------
#
# The bottleneck for a Chinese VPS is almost never the bandwidth between the
# server and GitHub's CDN; it is that github.com/releases/download is unreliable
# or blocked. GitHub proxy mirrors front that URL, so the same asset can be
# fetched from e.g. https://gh-proxy.com/https://github.com/OWNER/REPO/releases/...
#
# Two rules make this safe:
#
#   1. Mirror, then direct. A proxy that is down must not fail the install, so
#      every mirrored attempt falls back to the canonical URL.
#   2. The SHA-256 check is unchanged and unconditional. The mirror is a transport
#      detail; the release's checksums.txt is still fetched from GitHub and still
#      decides whether the bytes are installed. A hostile mirror cannot get a
#      binary installed because it cannot change the expected digest.

# CN_MIRROR_PREFIXES are tried in order when CN mode is on.
CN_MIRROR_PREFIXES="https://gh-proxy.com/ https://mirror.ghproxy.com/ https://ghfast.top/"

# cn_mirrored_url turns a canonical GitHub URL into a mirror URL.
#
# The mirrors take the full original URL as a path suffix, so the transformation
# is a plain prefix concatenation — no path surgery, which is why a mirror cannot
# accidentally be pointed at a different repository.
cn_mirrored_url() {
    canonical="$1"
    prefix="$2"
    case "$canonical" in
        https://github.com/*) printf '%s%s' "$prefix" "$canonical" ;;
        *) return 1 ;;
    esac
}

# download_with_mirrors fetches url into out, trying mirrors first when CN mode is
# on, then the canonical URL.
#
# It prints which source succeeded, so the operator can tell whether the mirror is
# actually helping. It returns non-zero only when every attempt failed.
download_with_mirrors() {
    url="$1"
    out="$2"

    if [ "$cn_mode" = "1" ]; then
        for prefix in $CN_MIRROR_PREFIXES; do
            mirrored="$(cn_mirrored_url "$url" "$prefix" 2>/dev/null || true)"
            [ -n "$mirrored" ] || continue
            say "  ${C_DIM}mirror:   $prefix${C_RESET}"
            if download_to_file "$mirrored" "$out"; then
                # A proxy can answer 200 with an HTML error page. A non-trivial
                # file that does not start like HTML is the cheap sanity check;
                # the checksum is the real one and still runs afterwards.
                if [ -s "$out" ] && ! head -c 200 "$out" | grep -qi '<!doctype\|<html'; then
                    say "  ${C_DIM}fetched via mirror${C_RESET}"
                    return 0
                fi
                rm -f "$out"
            fi
        done
        say "  ${C_DIM}mirrors unavailable; trying GitHub directly${C_RESET}"
    fi

    download_to_file "$url" "$out"
}

# detect_cn_mode decides whether CN acceleration is on.
#
# Explicit wins over inferred, always: an operator who passed --no-cn must not be
# second-guessed by a timezone. Inference only ever turns it on when the evidence
# points at a mainland-China host (TZ=Asia/Shanghai or MCBOX_CN=1).
detect_cn_mode() {
    case "${cn_requested:-}" in
        1) printf '1'; return 0 ;;
        0) printf '0'; return 0 ;;
    esac

    case "$(printf '%s' "${MCBOX_CN:-}" | tr '[:upper:]' '[:lower:]')" in
        1|true|yes|on) printf '1'; return 0 ;;
        0|false|no|off) printf '0'; return 0 ;;
    esac

    case "${TZ:-}" in
        Asia/Shanghai|Asia/Chongqing|Asia/Chungking|Asia/Harbin|Asia/Urumqi|PRC|CST-8|Etc/GMT-8)
            printf '1'; return 0 ;;
    esac

    printf '0'
}

# resolve_latest_version prints the newest release tag, e.g. `v0.1.0`.
#
# No jq: a bare VPS has none, and tag_name is the only JSON this script reads, so
# a sed extraction of the first "tag_name": "..." pair is enough — and it is
# deliberately not a JSON parser, so it cannot be confused by a nested value that
# also happens to be called tag_name, because it takes the first match only.
#
# Two independent sources are tried, because this is the one step where a wrong
# answer silently installs an old build:
#
#   1. the REST API, which reports the tag in a field;
#   2. the /releases/latest redirect, whose final URL segment is the tag. This is
#      the more robust of the two when the API is rate-limited (60 requests/hour
#      per IP, shared by NAT), but it needs curl's -w, so wget-only hosts rely on
#      (1).
#
# When both fail the message must be actionable: the user can always pin a tag.
resolve_latest_version() {
    tag=""

    api_url="${MCBOX_GITHUB_API}/repos/${REPO_SLUG}/releases/latest"
    # The `|| true` matters: a failed lookup is expected (offline host, rate
    # limit) and must fall through to the second source, not abort the script
    # under `set -e`.
    if api_json="$(fetch_to_stdout "$api_url" 2>/dev/null)" && [ -n "$api_json" ]; then
        # Extract the FIRST "tag_name" value. `tr` splits the document at braces
        # and commas first, so each field ends up on its own line: a pretty-printed
        # response already looks like that, and a minified one becomes so. Without
        # that, the greedy `.*` in the sed would match the *last* quoted tag_name
        # on a single-line body (an assets[] entry could then win over the real
        # tag). `sed -n 1p` then keeps only the first match, so a multi-line
        # answer cannot become a multi-line URL.
        tag="$(printf '%s\n' "$api_json" |
            tr '{},' '\n\n\n' |
            sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' |
            sed -n '1p')"
    fi

    if [ -z "$tag" ] && [ "$downloader" = "curl" ]; then
        # Derive the web base from RELEASE_BASE_URL so a mirror is used here too.
        # RELEASE_BASE_URL already contains the owner/repo (it ends in
        # .../OWNER/REPO/releases/download), so stripping the trailing path
        # leaves .../OWNER/REPO — appending REPO_SLUG again would duplicate it.
        # Only build the fallback when the base was recognisably a GitHub-style
        # release URL; a file:// or arbitrary mirror base has no /releases/latest
        # to ask, and guessing would just produce a confusing 404.
        web_base="${RELEASE_BASE_URL%%/releases/download*}"
        if [ "$web_base" != "$RELEASE_BASE_URL" ]; then
            effective="$(curl -fsSL -o /dev/null -w '%{url_effective}' \
                "${web_base}/releases/latest" 2>/dev/null || true)"
            case "$effective" in
                */tag/*) tag="${effective##*/tag/}" ;;
                *) tag="${effective##*/}" ;;
            esac
            # An unfollowed redirect returns the request URL itself, whose last
            # segment is "latest" — that is not a version, so discard it.
            case "$tag" in
                ""|latest|releases) tag="" ;;
            esac
        fi
    fi

    if [ -z "$tag" ]; then
        die "could not determine the latest ${PROGRAM_NAME} release.
  Tried the GitHub API:

    ${MCBOX_GITHUB_API}/repos/${REPO_SLUG}/releases/latest

  and, when curl and a GitHub-style release URL are available, the
  /releases/latest redirect as well.

  Either this host cannot reach github.com, or the API rate limit for this IP is
  exhausted. Pass the version to install explicitly:

    --version v0.1.0

  (see https://github.com/${REPO_SLUG}/releases for the available tags)."
    fi

    printf '%s' "$tag"
}

# sha256_of prints the lowercase hex SHA-256 of a file.
#
# Which tool exists is not predictable across minimal images — coreutils gives
# sha256sum, Alpine/busybox has sha256sum too, macOS has shasum, and a stripped
# container may only have openssl — so all three are tried in that order. When
# none is present the function FAILS instead of returning an empty digest: an
# empty "expected" digest must never compare equal to an empty "actual" one.
#
# The digest is cut out with parameter expansion rather than awk, so this
# function depends on nothing but the hash tool itself: on a box where the only
# available hasher is openssl, awk may well be missing too.
sha256_of() {
    file="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        # "<hex>  <name>" (or "<hex> *<name>"); the digest is the first field.
        out="$(sha256sum "$file")" || return 1
        printf '%s' "${out%% *}"
    elif command -v shasum >/dev/null 2>&1; then
        out="$(shasum -a 256 "$file")" || return 1
        printf '%s' "${out%% *}"
    elif command -v openssl >/dev/null 2>&1; then
        # Older openssl prints "SHA256(file)= <hex>", newer "SHA2-256(file)= <hex>".
        # Both put the digest after the last space.
        out="$(openssl dgst -sha256 "$file")" || return 1
        printf '%s' "${out##* }"
    else
        return 1
    fi
}

# lookup_checksum prints the digest recorded for ASSET in the checksums file on
# stdin, and fails when the asset has no line.
#
# The format is `sha256sum` output: "<lowercase hex>  <bare filename>". A leading
# `*` (binary-mode output from `sha256sum -b`) is stripped so both spellings
# match. Comparing the filename exactly is what stops a checksums.txt for a
# different release, or a file whose entry was simply forgotten, from being
# accepted: a missing entry is a hard failure, never "nothing to compare".
lookup_checksum() {
    asset="$1"
    awk -v want="$asset" '
        NF >= 2 {
            name = $2
            sub(/^\*/, "", name)
            if (name == want) {
                print tolower($1)
                found = 1
                exit
            }
        }
        END { if (!found) exit 1 }
    '
}

# download_release_binary fetches the release asset for this host's arch and
# installs it, atomically and only after the digest matches.
#
# Order of operations, and why:
#
#   1. Resolve the tag (or use --version). Everything is addressed by tag, so the
#      bytes cannot change under us the way a "latest" URL could.
#   2. Pick a downloader.
#   3. Fetch checksums.txt BEFORE the binary. If it is unavailable there is
#      nothing to verify against, and the correct behaviour is to refuse — an
#      unverified binary from a shell | bash pipeline is exactly the risk this
#      whole path has to contain.
#   4. Download the asset into a dotfile next to the target (same pattern as the
#      local copy path), so an interrupted transfer never becomes `mcbox` on PATH.
#   5. Hash it, compare, then rename. On mismatch the download is deleted.
download_release_binary() {
    downloader="$(choose_downloader)"

    # --dry-run must not touch the network, so an unresolved version is shown as
    # an explicit placeholder rather than looked up. The placeholder is angle-
    # bracketed so it is obvious the URL is not literal, and the note below spells
    # out how to make it real (pass --version).
    resolved_from_cli=0
    if [ -n "$requested_version" ]; then
        version="$requested_version"
        resolved_from_cli=1
    elif [ "$dry_run" = "1" ]; then
        version="<latest>"
    else
        version="$(resolve_latest_version)"
    fi

    asset="${BINARY_NAME}-linux-${arch}"
    release_url="${RELEASE_BASE_URL}/${version}"
    asset_url="${release_url}/${asset}"
    checksums_url="${release_url}/checksums.txt"

    say "  source:   GitHub Releases (${REPO_SLUG})"
    say "  version:  $version"
    say "  asset:    $asset"
    say "  url:      $asset_url"
    say "  target:   $install_path"

    if [ "$dry_run" = "1" ]; then
        say "  checksums: $checksums_url"
        if [ "$resolved_from_cli" = "0" ]; then
            say "  ${C_DIM}<latest> is a placeholder: a dry run does not query the"
            say "  GitHub API. The real version is resolved at install time, or pass"
            say "  --version vX.Y.Z to see the exact URL now.${C_RESET}"
        fi
        say "  ${C_DIM}(dry run: nothing downloaded, nothing written)${C_RESET}"
        return 0
    fi

    # --- checksums.txt, before anything executable ---------------------------
    say "  ${C_DIM}fetching checksums.txt${C_RESET}"
    # Fetched through the same mirror-then-direct path as the asset, but note the
    # direction of trust: this file is what decides whether the binary is accepted.
    # A mirror that serves a doctored checksums.txt therefore only harms itself —
    # the digest it publishes must match the bytes it also serves, and a mismatched
    # pair is rejected below rather than installed.
    checksums_tmp="$(mktemp)"
    if ! download_with_mirrors "$checksums_url" "$checksums_tmp"; then
        rm -f "$checksums_tmp"
        die "could not download $checksums_url
  This installer verifies every download against the release's checksums.txt and
  refuses to install a binary it cannot verify, so it will not continue without
  it.

  Check that release $version exists and publishes checksums.txt:

    https://github.com/${REPO_SLUG}/releases

  A mirror or a fork must be given with --release-base-url (or
  MCBOX_RELEASE_BASE_URL). To install a locally built binary instead, re-run with
  --from-source and a binary in ./, ./dist/ or ./build/ (or pass --binary PATH)."
    fi
    checksums="$(cat "$checksums_tmp")"
    rm -f "$checksums_tmp"
    if [ -z "$checksums" ]; then
        die "the checksums.txt downloaded from $checksums_url is empty — refusing to install."
    fi

    expected="$(printf '%s\n' "$checksums" | lookup_checksum "$asset" || true)"
    if [ -z "$expected" ]; then
        die "checksums.txt for $version has no entry for $asset — refusing to install.

  The file lists:

$(printf '%s\n' "$checksums" | sed 's/^/    /')

  This usually means the release for this tag does not publish a binary for this
  platform (this host is linux/$arch), or that checksums.txt came from another
  release. Check https://github.com/${REPO_SLUG}/releases/tag/${version}"
    fi

    # --- the asset -----------------------------------------------------------
    if ! mkdir -p "$install_dir" 2>/dev/null; then
        die "cannot create $install_dir (permission denied)."
    fi

    staging="${install_path}.tmp.$$"
    # shellcheck disable=SC2064  # expand $staging now: the trap runs later.
    trap "rm -f '$staging'" EXIT INT TERM

    say "  ${C_DIM}downloading $asset${C_RESET}"
    if ! download_with_mirrors "$asset_url" "$staging"; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "downloading $asset_url failed.
  Check that release $version publishes $asset and that this host can reach
  $RELEASE_BASE_URL. To install a local build instead, use --from-source."
    fi

    # An empty or truncated file would still hash to *something*; the digest
    # comparison below catches it, but a zero-byte download is worth its own
    # message because it points at the mirror/proxy rather than at the release.
    if [ ! -s "$staging" ]; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "downloaded $asset_url is empty — download rejected."
    fi

    if ! actual="$(sha256_of "$staging")" || [ -z "$actual" ]; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "no SHA-256 tool available, so $asset cannot be verified — download rejected.
  Install one of:

    apt-get install -y coreutils     # provides sha256sum
    apk add --no-cache coreutils     # or use openssl / perl shasum

  Verification is never skipped: this installer will not put an unverified
  binary on PATH."
    fi

    if [ "$(printf '%s' "$actual" | tr 'A-Z' 'a-z')" != "$expected" ]; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "checksum mismatch for $asset — download rejected.
  expected: $expected
  actual:   $actual

  The downloaded file was deleted and nothing was installed. This is what a
  truncated transfer, a corrupted mirror or a tampered asset looks like; re-run
  once to rule out a flaky connection, and if it persists do not use this
  mirror."
    fi

    if ! chmod 0755 "$staging"; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "making $staging executable failed."
    fi
    # Rename last: the verified bytes are the only ones that ever reach $install_path.
    if ! mv -f "$staging" "$install_path"; then
        rm -f "$staging"
        trap - EXIT INT TERM
        die "moving $staging into place failed."
    fi
    trap - EXIT INT TERM

    ok "installed $install_path"
    say "  ${C_DIM}version:  $version${C_RESET}"
    say "  ${C_DIM}sha256:   $actual${C_RESET}"
    say "  ${C_DIM}verified against $checksums_url${C_RESET}"
}

# install_binary copies or downloads the binary into place.
#
# The write is atomic: the new binary lands as a dotfile next to the target and is
# renamed over it, so a download that dies halfway through cannot leave a truncated
# `mcbox` on PATH (which would then fail with "Exec format error" for every login).
install_binary() {
    install_dir="${DESTDIR}${PREFIX}/bin"
    install_path="${install_dir}/${BINARY_NAME}"

    say ""
    say "${C_BOLD}Installing the binary${C_RESET}"

    # Where the binary comes from, in a fixed order. The order is what keeps a
    # developer's checkout from being silently replaced by a release build, and
    # what makes --from-source a real opt-out rather than a hint:
    #
    #   1. --from-source, or an explicit --binary PATH: the caller said where the
    #      binary is. Never touch the network.
    #   2. A binary found by find_source_binary: someone ran this from a checkout
    #      or staged a build artifact, so use it — the old behaviour.
    #   3. Nothing local: download and verify the release asset.
    source_binary="$(find_source_binary || true)"
    download_source=0

    if [ "$from_source" = "1" ]; then
        if [ -z "$source_binary" ]; then
            die "--from-source was given but there is no local ${BINARY_NAME} to install.
  Build one first:

    GOOS=linux GOARCH=${arch:-amd64} go build -o ${BINARY_NAME} ./cmd/mcbox

  or point the installer at a pre-built binary with --binary PATH.
  Drop --from-source to download a release instead."
        fi
    elif [ -n "$explicit_binary" ]; then
        # Already validated in parse_args, and find_source_binary returns it first.
        :
    elif [ -z "$source_binary" ]; then
        download_source=1
    fi

    if [ "$download_source" = "1" ]; then
        download_release_binary
        return 0
    fi

    say "  source:   $source_binary"
    say "  target:   $install_path"

    if [ "$dry_run" = "1" ]; then
        say "  ${C_DIM}(dry run: nothing written)${C_RESET}"
        return 0
    fi

    if ! mkdir -p "$install_dir" 2>/dev/null; then
        die "cannot create $install_dir (permission denied)."
    fi

    staging="${install_path}.tmp.$$"
    # shellcheck disable=SC2064  # expand $staging now: the trap runs later.
    trap "rm -f '$staging'" EXIT INT TERM

    if ! cp "$source_binary" "$staging"; then
        die "copying $source_binary to $staging failed."
    fi
    if ! chmod 0755 "$staging"; then
        die "making $staging executable failed."
    fi
    if ! mv -f "$staging" "$install_path"; then
        die "moving $staging into place failed."
    fi

    trap - EXIT INT TERM
    ok "installed $install_path"
}

# verify_binary runs the freshly installed binary. A binary that cannot even print
# its version (wrong architecture, truncated download) must be caught here, not by
# the operator at their next login.
#
# This also covers a download that passed its checksum but is not runnable on this
# host — a release built for the wrong libc, say. The checksum proves the bytes are
# the ones that were published; it cannot prove they execute here.
verify_binary() {
    [ "$dry_run" = "1" ] && return 0
    say ""
    say "${C_BOLD}Verifying${C_RESET}"
    if ! "$install_path" version >/dev/null 2>&1; then
        die "$install_path is installed but did not run.
  This usually means the binary was built for a different architecture
  (this host is $arch). If you installed a release, check that the tag you asked
  for publishes a linux/$arch asset; if you installed a local build, rebuild it:

    GOOS=linux GOARCH=$arch go build -o ${BINARY_NAME} ./cmd/mcbox

  Remove the broken binary with: $(basename "$0") --uninstall"
    fi
    ok "$install_path version runs"
}

# -----------------------------------------------------------------------------
# The ~/.bashrc hook
# -----------------------------------------------------------------------------

write_bashrc_hook() {
    bashrc="${HOME}/.bashrc"

    say ""
    say "${C_BOLD}SSH takeover hook${C_RESET}"
    say "  file: $bashrc"

    if [ "$dry_run" = "1" ]; then
        say "  ${C_DIM}(dry run: the block below would be written)${C_RESET}"
        render_hook_block
        return 0
    fi

    mkdir -p "$(dirname "$bashrc")"

    # Back up before the first modification, and never overwrite an older backup:
    # ~/.bashrc.mcbox.bak is the operator's ticket back to a working shell, and
    # replacing it with an already-modified file would destroy that.
    if [ -f "$bashrc" ]; then
        if [ -f "${bashrc}.mcbox.bak" ]; then
            say "  ${C_DIM}backup:   ${bashrc}.mcbox.bak (kept from an earlier run)${C_RESET}"
        else
            if ! cp "$bashrc" "${bashrc}.mcbox.bak"; then
                die "backing up $bashrc failed; nothing was changed.
  Fix the permission on $(dirname "$bashrc") and re-run."
            fi
            say "  backup:   ${bashrc}.mcbox.bak"
        fi
    fi

    # Build the new file in a temp file next to the real one, then rename: the
    # rename is atomic within a filesystem, so ~/.bashrc is never truncated to zero
    # bytes by an interrupted run.
    tmp_file="$(mktemp "${bashrc}.mcbox.XXXXXX")" || die "mktemp failed next to $bashrc"
    # shellcheck disable=SC2064
    trap "rm -f '$tmp_file'" EXIT INT TERM

    # Copy everything except a previously installed block: a re-run therefore
    # replaces the block in place instead of appending a second one.
    if [ -f "$bashrc" ]; then
        awk -v begin="$HOOK_BEGIN" -v end="$HOOK_END" '
            $0 == begin { inside = 1; next }
            $0 == end   { inside = 0; next }
            !inside     { print }
        ' "$bashrc" >"$tmp_file" || die "reading $bashrc failed"
    fi

    # Trim trailing blank lines so repeated installs do not grow the file by one
    # blank line each time.
    while [ -s "$tmp_file" ] && [ -z "$(tail -n 1 "$tmp_file")" ]; do
        : >"${tmp_file}.trimmed"
        sed '$d' "$tmp_file" >"${tmp_file}.trimmed"
        mv -f "${tmp_file}.trimmed" "$tmp_file"
    done

    printf '\n' >>"$tmp_file"
    render_hook_block >>"$tmp_file"

    if cmp -s "$tmp_file" "$bashrc" 2>/dev/null; then
        ok "the hook was already up to date"
        rm -f "$tmp_file"
        trap - EXIT INT TERM
        return 0
    fi

    if ! mv -f "$tmp_file" "$bashrc"; then
        die "replacing $bashrc failed; the original file is untouched."
    fi
    trap - EXIT INT TERM

    # Keep the mode the operator had. Some hardened images make ~/.bashrc 0600 and
    # a group-readable shell config is a (minor) information leak.
    chmod 0644 "$bashrc" 2>/dev/null || true

    ok "hook installed in $bashrc"
    say "  ${C_DIM}It fires on your next interactive SSH login. Type \`${BINARY_NAME}\` to reopen it any time.${C_RESET}"
}

# render_hook_block prints the managed block.
#
# WHY THIS CANNOT LOOP
# --------------------
# The failure mode of an "auto-launch a TUI at login" hook is an infinite loop:
# mcbox exits, bash re-runs .bashrc, mcbox starts again, forever.
#
# Two independent guards prevent it, and either one alone would be sufficient:
#
#   1. MCBOX_LAUNCHED is exported *before* mcbox starts. Every child shell mcbox
#      spawns inherits it, so if mcbox (or anything it runs) starts a login shell,
#      that shell sees the flag and skips the launch. The flag is not a session
#      marker set afterwards — it is set first, so there is no window in which a
#      nested shell could see an unset flag.
#   2. The hook runs mcbox in the *foreground* of the login shell and returns.
#      ~/.bashrc is sourced once, when the interactive shell starts; it is not
#      re-sourced when a foreground child exits. So when the operator presses Q,
#      control returns to the `if` statement, the script continues, and bash
#      presents a normal prompt. Nothing re-executes .bashrc, so there is nothing
#      to loop.
#
# Guard (1) exists on top of (2) because of `exec`: a hook that ends in
# `exec mcbox` would replace the shell, and if mcbox then started a login shell
# the cycle would be real. Writing the flag first covers that case too.
#
# WHY scp / rsync / ssh host 'cmd' ARE UNAFFECTED
# -----------------------------------------------
# Those sessions get a *non-interactive* shell, which does not source ~/.bashrc at
# all — and bash's own `[[ $- == *i* ]]` test is the explicit belt to that
# braces: even when a config file is sourced by a non-interactive shell (some
# distributions source ~/.bashrc from ~/.profile for certain shells), `$-` has no
# `i`, so the hook does nothing. This is the single most important guard in the
# block: it is what keeps `scp world.zip vps:/opt/` working.
render_hook_block() {
    cat <<'HOOK'
# >>> mcbox ssh takeover >>>
# Managed by the mcbox installer (scripts/install.sh). Everything between the
# markers is rewritten on re-install; do not edit inside the block.
# Remove it with: install.sh --uninstall-hook
#
# Fires only for an INTERACTIVE shell. `[[ $- == *i* ]]` is what keeps scp,
# rsync and `ssh host 'command'` working: those get a non-interactive shell,
# which must never be interrupted by a TUI.
#
# WHY SSH_CONNECTION IS NOT THE ONLY TEST
# ---------------------------------------
# `sudo -i` starts a login shell with a *sanitised* environment: sudo's default
# env_reset drops SSH_CONNECTION, so on the stock Ubuntu cloud image a user who
# logs in as `ubuntu` and then types `sudo -i` lands in a root shell whose
# SSH_CONNECTION is empty. Testing only SSH_CONNECTION therefore silently fails
# to launch for the most common way people actually become root.
#
# The hook also accepts SUDO_USER: when sudo runs a command, it sets SUDO_USER to
# the invoking account, and that survives `sudo -i`. It implies a real terminal
# session even though SSH_CONNECTION is gone.
#
# The third fallback walks the parent process chain: if this shell descends from
# sshd we are on an SSH session whatever the environment says. That covers
# `su -` after an SSH login, which loses both variables.
#
# Set MCBOX_NO_PS_CHECK=1 to skip the (cheap but non-trivial) process walk.
if [[ $- == *i* ]]; then
    _mcbox_is_ssh=0
    if [[ -n "${SSH_CONNECTION:-}" || -n "${SSH_TTY:-}" ]]; then
        _mcbox_is_ssh=1
    elif [[ -n "${SUDO_USER:-}" ]]; then
        # sudo -i: the variable survives env_reset, SSH_CONNECTION does not.
        _mcbox_is_ssh=1
    elif [[ "${MCBOX_NO_PS_CHECK:-0}" != "1" ]]; then
        # Walk up the parent chain looking for sshd. Depth-limited so a stuck or
        # cyclic ppid chain cannot hang the login.
        _mcbox_pid=$$
        _mcbox_depth=0
        while [[ $_mcbox_depth -lt 8 && "${_mcbox_pid:-0}" -gt 1 ]]; do
            _mcbox_comm=$(ps -o comm= -p "$_mcbox_pid" 2>/dev/null | tr -d '[:space:]')
            case "${_mcbox_comm:-}" in
                sshd*) _mcbox_is_ssh=1; break ;;
            esac
            _mcbox_pid=$(ps -o ppid= -p "$_mcbox_pid" 2>/dev/null | tr -d '[:space:]')
            _mcbox_depth=$((_mcbox_depth + 1))
        done
        unset _mcbox_pid _mcbox_depth _mcbox_comm
    fi

    if [[ "${_mcbox_is_ssh:-0}" == "1" ]]; then
        # Documented opt-out: MCBOX_DISABLE=1 in the environment, or a
        # ~/.mcbox/disabled file. An operator whose terminal is broken must always
        # have a way back to a plain shell.
        if [[ "${MCBOX_DISABLE:-0}" != "1" && ! -e "${HOME}/.mcbox/disabled" ]]; then
            # Set BEFORE launching so that any shell mcbox starts inherits it and
            # cannot re-enter this block. This is the loop guard; see the installer
            # source for the full explanation.
            if [[ "${MCBOX_LAUNCHED:-0}" != "1" ]]; then
                export MCBOX_LAUNCHED=1
                if command -v mcbox >/dev/null 2>&1; then
                    # Foreground, never `exec`: when the operator presses Q, this
                    # returns and bash presents a normal prompt below.
                    mcbox
                fi
                # Clear the flag so `mcbox` typed by hand from this shell still
                # works normally (and so a nested `bash -l` re-enters once).
                unset MCBOX_LAUNCHED
            fi
        fi
    fi
    unset _mcbox_is_ssh
fi
# <<< mcbox ssh takeover <<<
HOOK
}

# remove_bashrc_hook deletes the managed block, leaving the rest of the file alone.
remove_bashrc_hook() {
    bashrc="${HOME}/.bashrc"

    say ""
    say "${C_BOLD}Removing the SSH takeover hook${C_RESET}"
    say "  file: $bashrc"

    if [ ! -f "$bashrc" ]; then
        ok "no $bashrc, nothing to remove"
        return 0
    fi
    if ! grep -qF "$HOOK_BEGIN" "$bashrc" 2>/dev/null; then
        ok "no mcbox block in $bashrc, nothing to remove"
        return 0
    fi

    if [ "$dry_run" = "1" ]; then
        say "  ${C_DIM}(dry run: the block would be removed)${C_RESET}"
        return 0
    fi

    if [ ! -f "${bashrc}.mcbox.bak" ]; then
        cp "$bashrc" "${bashrc}.mcbox.bak" ||
            die "backing up $bashrc failed; nothing was removed."
        say "  backup:   ${bashrc}.mcbox.bak"
    fi

    tmp_file="$(mktemp "${bashrc}.mcbox.XXXXXX")" || die "mktemp failed next to $bashrc"
    # shellcheck disable=SC2064
    trap "rm -f '$tmp_file'" EXIT INT TERM

    awk -v begin="$HOOK_BEGIN" -v end="$HOOK_END" '
        $0 == begin { inside = 1; next }
        $0 == end   { inside = 0; next }
        !inside     { print }
    ' "$bashrc" >"$tmp_file" || die "reading $bashrc failed"

    if ! mv -f "$tmp_file" "$bashrc"; then
        die "replacing $bashrc failed; the original file is untouched."
    fi
    trap - EXIT INT TERM
    chmod 0644 "$bashrc" 2>/dev/null || true

    ok "hook removed from $bashrc"
    say "  ${C_DIM}Log out and back in, or run: exec bash -l${C_RESET}"
}

# uninstall_binary removes the installed binary.
uninstall_binary() {
    say ""
    say "${C_BOLD}Removing the binary${C_RESET}"
    if [ ! -f "$install_path" ]; then
        ok "$install_path is not installed"
        return 0
    fi
    if [ "$dry_run" = "1" ]; then
        say "  ${C_DIM}(dry run: $install_path would be removed)${C_RESET}"
        return 0
    fi
    rm -f "$install_path" || die "removing $install_path failed."
    ok "removed $install_path"
}

# -----------------------------------------------------------------------------
# Argument parsing
# -----------------------------------------------------------------------------

explicit_binary=""
install_hook=1
uninstall_hook=0
uninstall_all=0
dry_run=0
# requested_version is the tag to download; empty means "resolve the latest".
# from_source forces the local-binary path and is the explicit opt-out from
# downloading, as opposed to simply "no network happened to be needed".
requested_version=""
from_source=0
# version_given distinguishes "--version was passed" from "--version resolved to
# empty", so `--version=` can be rejected instead of silently meaning "latest".
version_given=0
# cn_requested is the operator's explicit answer: 1 = --cn, 0 = --no-cn, empty =
# not specified (then detect_cn_mode infers from TZ / MCBOX_CN). cn_mode is the
# resolved answer used by the download path.
cn_requested=""
cn_mode=0

# install_path defaults from PREFIX/DESTDIR so `--uninstall` can find the binary
# even before install_binary ran.
install_path="${DESTDIR}${PREFIX}/bin/${BINARY_NAME}"

parse_args() {
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -h|--help)
                usage
                exit 0
                ;;
            --binary)
                [ "$#" -ge 2 ] || die_usage "--binary requires a path argument"
                explicit_binary="$2"
                shift 2
                ;;
            --binary=*)
                explicit_binary="${1#--binary=}"
                shift
                ;;
            --version)
                [ "$#" -ge 2 ] || die_usage "--version requires a version argument"
                requested_version="$2"
                version_given=1
                shift 2
                ;;
            --version=*)
                requested_version="${1#--version=}"
                version_given=1
                shift
                ;;
            --from-source)
                from_source=1
                shift
                ;;
            --release-base-url)
                [ "$#" -ge 2 ] || die_usage "--release-base-url requires a URL argument"
                RELEASE_BASE_URL="$2"
                shift 2
                ;;
            --release-base-url=*)
                RELEASE_BASE_URL="${1#--release-base-url=}"
                shift
                ;;
            --cn)
                cn_requested=1
                shift
                ;;
            --no-cn)
                cn_requested=0
                shift
                ;;
            --no-hook)
                install_hook=0
                shift
                ;;
            --uninstall-hook)
                uninstall_hook=1
                shift
                ;;
            --uninstall)
                uninstall_hook=1
                uninstall_all=1
                shift
                ;;
            --dry-run)
                dry_run=1
                shift
                ;;
            -*)
                die_usage "unknown option '$1' (try --help)"
                ;;
            *)
                die_usage "unexpected argument '$1' (try --help)"
                ;;
        esac
    done

    if [ -n "$explicit_binary" ] && [ ! -f "$explicit_binary" ]; then
        die "--binary '$explicit_binary' does not exist"
    fi

    # Normalise the tag to the form the release directory actually uses, so that
    # `--version 0.1.0` and `--version v0.1.0` address the same URL. Doing it here
    # rather than at the use site means the dry-run output shows the final URL.
    if [ -n "$requested_version" ]; then
        case "$requested_version" in
            v*) : ;;
            *) requested_version="v${requested_version}" ;;
        esac
    elif [ "$version_given" = "1" ]; then
        # `--version=` with an empty value must not silently degrade into "resolve
        # the latest release": the operator asked for a specific tag and would
        # never learn the request was dropped.
        die_usage "--version requires a non-empty version, e.g. --version v0.1.0"
    fi

    # A trailing slash on the base URL would produce `//v0.1.0`; harmless for HTTP
    # but a double slash breaks a file:// path on some systems and looks like a
    # bug in the verbose output. Strip every trailing slash, including a bare "/".
    while [ "${RELEASE_BASE_URL%/}" != "$RELEASE_BASE_URL" ]; do
        RELEASE_BASE_URL="${RELEASE_BASE_URL%/}"
    done
    [ -n "$RELEASE_BASE_URL" ] || die_usage "--release-base-url requires a non-empty URL"

    # Asking for a release AND for a local-only install is a contradiction. Say so
    # instead of silently honouring one of the two, which would either download
    # against the operator's stated intent or ignore --version without a word.
    if [ "$from_source" = "1" ] && [ -n "$requested_version" ]; then
        die_usage "--from-source and --version are mutually exclusive: --from-source
  installs a local build, --version downloads that release. Pick one."
    fi
}

# -----------------------------------------------------------------------------
# Main
# -----------------------------------------------------------------------------

main() {
    parse_args "$@"

    say "${C_BOLD}mcbox installer${C_RESET}"
    say ""

    # Uninstall paths are pure removals: they need no architecture check and must
    # work even on a host where the binary was installed from a foreign build.
    if [ "$uninstall_hook" = "1" ]; then
        detect_os
        remove_bashrc_hook
        if [ "$uninstall_all" = "1" ]; then
            uninstall_binary
        fi
        say ""
        ok "done"
        return 0
    fi

    detect_os
    detect_arch

    # Resolve the download route before anything is fetched, and say which one was
    # chosen: an operator who typed --cn needs to see that it took effect, and one
    # who did not needs to see why a mirror is being used.
    cn_mode="$(detect_cn_mode)"
    if [ "$cn_mode" = "1" ]; then
        say "  ${C_DIM}download:${C_RESET} GitHub via mirror acceleration (CN mode)"
    else
        say "  ${C_DIM}download:${C_RESET} GitHub directly (pass --cn to use a mirror)"
    fi

    # Everything below writes to the install prefix; only ask for privileges when
    # the write is actually about to happen, and never for a dry run.
    if [ "$dry_run" != "1" ] && [ "$(id -u)" -ne 0 ]; then
        # A packager sets DESTDIR and runs as a normal user on purpose: honour it.
        if [ -z "${DESTDIR:-}" ]; then
            if reexec_with_sudo "$@"; then
                return 0
            fi
            if running_from_stdin; then
                # There is no script file to point sudo at: the operator piped it
                # in, so the only honest instruction is to fetch it to disk first.
                die "root is required to install into ${PREFIX}/bin, and this script was
  piped into bash, so it cannot re-run itself under sudo.

  Save it first, then run it:

    curl -fsSL https://raw.githubusercontent.com/${REPO_SLUG}/main/scripts/install.sh \\
      -o install.sh
    sudo bash install.sh$(printf ' %q' "$@")

  or install into your own prefix without root:

    curl -fsSL https://raw.githubusercontent.com/${REPO_SLUG}/main/scripts/install.sh \\
      -o install.sh
    PREFIX=\"\$HOME/.local\" bash install.sh$(printf ' %q' "$@")"
            fi
            die "root is required to install into ${PREFIX}/bin.
  Re-run with sudo:

    sudo $(printf '%q ' "$0" "$@")

  or install into your own prefix without root:

    PREFIX=\"\$HOME/.local\" $(printf '%q ' "$0" "$@")"
        fi
    fi

    install_binary
    verify_binary

    if [ "$install_hook" = "1" ]; then
        write_bashrc_hook
    else
        say ""
        say "${C_DIM}--no-hook given: ~/.bashrc was not modified.${C_RESET}"
    fi

    say ""
    say "${C_BOLD}Done.${C_RESET}"
    say ""
    if [ "$install_hook" = "1" ]; then
        say "Reconnect over SSH and mcbox will open automatically."
        say "Inside mcbox, ${C_BOLD}Q${C_RESET} returns you to a normal bash prompt."
    fi
    say "Run ${C_BOLD}${BINARY_NAME} doctor${C_RESET} any time to check the host and the deployment."
    say "To bypass the hook for one session: ${C_DIM}MCBOX_DISABLE=1 ssh you@this-host${C_RESET}"
    say "To remove it later: ${C_DIM}install.sh --uninstall-hook${C_RESET}"
}

# Run when executed, stay inert when sourced.
#
# The guard is what makes the ~/.bashrc rewriting testable: scripts/.install_hook_test.sh
# sources this file and calls write_bashrc_hook/remove_bashrc_hook directly against
# a throwaway HOME, instead of reimplementing the block logic and drifting from it.
#
# The `-` default is what makes `curl ... | bash` work. When bash reads the script
# from stdin there is no file, so BASH_SOURCE is empty and the array entry is
# UNSET — under `set -u` a bare ${BASH_SOURCE[0]} aborts with "unbound variable",
# which is exactly the headline install command. Defaulting to "-" gives the
# stdin case a name that never equals $0, so it is treated as "executed" rather
# than "sourced" (a sourced file always has a real path here).
if [ "${BASH_SOURCE[0]:-}" = "${0}" ] || [ -z "${BASH_SOURCE[0]:-}" ]; then
    main "$@"
fi
