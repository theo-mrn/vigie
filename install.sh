#!/bin/sh
# Vigie installer for Linux and macOS (amd64, arm64).
#
#   curl -fsSL https://raw.githubusercontent.com/theo-mrn/vigie/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/theo-mrn/vigie/main/install.sh | sh -s -- --version 1.2.0
#
# What it does:
#   1. picks the release archive for this OS and CPU (latest release by default);
#   2. downloads it with checksums.txt and checks its SHA-256 (always);
#   3. if cosign is installed, checks that checksums.txt was signed by this
#      repository's release workflow (Sigstore keyless); --require-signature
#      makes this check mandatory;
#   4. installs the binary in ~/.local/bin (no root needed), or in --bin-dir.
#      sudo is used only when the target directory is not writable.
#
# Run with --help for options. Windows: use the zip from the releases page.
#
# The whole script is wrapped in main(), called on the last line: a truncated
# download (curl | sh) runs nothing.

set -eu

REPO="theo-mrn/vigie"
OIDC_ISSUER="https://token.actions.githubusercontent.com"

usage() {
	cat <<EOF
Install Vigie, the security-first Kubernetes terminal client.

Usage: install.sh [options]

Options:
  -v, --version VERSION   install this version (e.g. 1.2.0 or v1.2.0) instead of the latest
  -b, --bin-dir DIR       install the binary in DIR (default: ~/.local/bin)
      --require-signature fail if the cosign signature cannot be checked
      --uninstall         remove vigie from the install directory
  -h, --help              show this help

Environment (same meaning as the options):
  VIGIE_VERSION, VIGIE_BIN_DIR, VIGIE_REQUIRE_SIGNATURE=1
  VIGIE_DOWNLOAD_URL      base URL of release assets, for a mirror
                          (default: https://github.com/${REPO}/releases/download)

Examples:
  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sh
  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sh -s -- -b /usr/local/bin
EOF
}

# --- output -----------------------------------------------------------------

if [ -t 2 ] && [ -z "${NO_COLOR:-}" ]; then
	C_RED=$(printf '\033[31m') C_YEL=$(printf '\033[33m') C_GRN=$(printf '\033[32m')
	C_BLD=$(printf '\033[1m') C_RST=$(printf '\033[0m')
else
	C_RED='' C_YEL='' C_GRN='' C_BLD='' C_RST=''
fi

info() { printf '%s\n' "$*" >&2; }
ok() { printf '%s✓%s %s\n' "$C_GRN" "$C_RST" "$*" >&2; }
warn() { printf '%swarning:%s %s\n' "$C_YEL" "$C_RST" "$*" >&2; }
die() {
	printf '%serror:%s %s\n' "$C_RED" "$C_RST" "$*" >&2
	exit 1
}

has() { command -v "$1" >/dev/null 2>&1; }

# --- platform ---------------------------------------------------------------

detect_os() {
	case "$(uname -s)" in
	Linux) echo linux ;;
	Darwin) echo darwin ;;
	MINGW* | MSYS* | CYGWIN*) die "Windows: download the zip from https://github.com/${REPO}/releases" ;;
	*) die "unsupported OS: $(uname -s) (Linux and macOS only)" ;;
	esac
}

detect_arch() {
	arch=$(uname -m)
	# A shell running under Rosetta reports x86_64 on Apple silicon: prefer
	# the native binary.
	if [ "$arch" = x86_64 ] && [ "$(uname -s)" = Darwin ] &&
		[ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = 1 ]; then
		arch=arm64
	fi
	case "$arch" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) die "unsupported CPU architecture: $arch (amd64 and arm64 only; build from source with 'go install')" ;;
	esac
}

# --- download ---------------------------------------------------------------

# GNU wget can refuse to follow a redirect to plain HTTP; busybox wget
# (Alpine) has no such option.
wget_https_only() {
	if wget --help 2>&1 | grep -q -- --https-only; then echo --https-only; fi
}

# download URL FILE
download() {
	if has curl; then
		curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$2" "$1"
	elif has wget; then
		# shellcheck disable=SC2046 # empty when unsupported
		wget -q $(wget_https_only) -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

# Prints the tag of the latest (non-prerelease) release, e.g. v1.2.0.
latest_tag() {
	if has curl; then
		# The /releases/latest page redirects to /releases/tag/<tag>: no API
		# call, so no API rate limit.
		url=$(curl -fsSL --proto '=https' --tlsv1.2 -o /dev/null -w '%{url_effective}' \
			"https://github.com/${REPO}/releases/latest") || return 1
		tag=${url##*/}
	else
		# shellcheck disable=SC2046
		tag=$(wget -q $(wget_https_only) -O - "https://api.github.com/repos/${REPO}/releases/latest" |
			sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1) || return 1
	fi
	case "$tag" in
	v[0-9]*) echo "$tag" ;;
	*) return 1 ;;
	esac
}

sha256_of() {
	if has sha256sum; then
		sha256sum "$1" | cut -d ' ' -f 1
	elif has shasum; then
		shasum -a 256 "$1" | cut -d ' ' -f 1
	else
		die "sha256sum or shasum is required to check the download"
	fi
}

# --- install ----------------------------------------------------------------

# Runs a command, through sudo when DIR (first argument) is not writable.
as_needed() {
	dir=$1
	shift
	if [ -w "$dir" ]; then
		"$@"
	elif has sudo; then
		info "sudo is needed to write to ${dir}"
		sudo "$@"
	else
		die "${dir} is not writable and sudo is not available (use --bin-dir)"
	fi
}

# Creates DIR, through sudo if its nearest existing parent is not writable.
make_dir() {
	[ -d "$1" ] && return 0
	parent=$1
	while [ ! -d "$parent" ]; do parent=$(dirname "$parent"); done
	as_needed "$parent" mkdir -p "$1"
}

path_hint() {
	case ":${PATH}:" in
	*":$1:"*) return 0 ;;
	esac
	case "${SHELL:-}" in
	*/zsh) rc=.zshrc ;;
	*/bash) rc=.bashrc ;;
	*/fish) rc='' ;;
	*) rc=.profile ;;
	esac
	warn "$1 is not in your PATH"
	if [ -n "$rc" ]; then
		info "  add it with:  echo 'export PATH=\"$1:\$PATH\"' >> ~/${rc}"
	else
		info "  add it with:  fish_add_path $1"
	fi
}

uninstall() {
	target="$1/vigie"
	[ -e "$target" ] || die "vigie is not installed in $1"
	as_needed "$1" rm -f "$target"
	ok "removed $target"
	info "Configuration, plugins and audit log are kept (the vigie/ folders of your XDG config and state directories)."
}

main() {
	version=${VIGIE_VERSION:-}
	bin_dir=${VIGIE_BIN_DIR:-}
	require_sig=${VIGIE_REQUIRE_SIGNATURE:-0}
	base_url=${VIGIE_DOWNLOAD_URL:-https://github.com/${REPO}/releases/download}
	action=install

	while [ $# -gt 0 ]; do
		case "$1" in
		-v | --version)
			[ $# -ge 2 ] || die "$1 needs a value"
			version=$2
			shift 2
			;;
		--version=*) version=${1#*=} && shift ;;
		-b | --bin-dir)
			[ $# -ge 2 ] || die "$1 needs a value"
			bin_dir=$2
			shift 2
			;;
		--bin-dir=*) bin_dir=${1#*=} && shift ;;
		--require-signature) require_sig=1 && shift ;;
		--uninstall) action=uninstall && shift ;;
		-h | --help) usage && exit 0 ;;
		*) die "unknown option: $1 (see --help)" ;;
		esac
	done

	if [ -z "$bin_dir" ]; then
		[ -n "${HOME:-}" ] || die "HOME is not set: use --bin-dir"
		bin_dir="${HOME}/.local/bin"
	fi
	case "$bin_dir" in
	/*) ;;
	*) bin_dir="$(pwd)/${bin_dir}" ;;
	esac
	bin_dir=${bin_dir%/}

	if [ "$action" = uninstall ]; then
		uninstall "$bin_dir"
		return
	fi

	os=$(detect_os)
	arch=$(detect_arch)

	has curl || has wget || die "curl or wget is required"
	has sha256sum || has shasum || die "sha256sum or shasum is required to check the download"
	has tar || die "tar is required"

	if [ -z "$version" ]; then
		tag=$(latest_tag) || die "could not find the latest release (pass --version)"
	else
		tag="v${version#v}"
	fi
	# The tag ends up in URLs and file names: accept only a version string.
	case "$tag" in
	v[0-9]*) ;;
	*) die "invalid version: $version" ;;
	esac
	case "${tag#v}" in
	*[!0-9A-Za-z.+-]*) die "invalid version: $version" ;;
	esac
	ver=${tag#v}

	archive="vigie_${ver}_${os}_${arch}.tar.gz"
	info "Installing ${C_BLD}vigie ${tag}${C_RST} (${os}/${arch}) in ${bin_dir}"

	tmp=$(mktemp -d 2>/dev/null || mktemp -d -t vigie)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT TERM

	download "${base_url}/${tag}/${archive}" "${tmp}/${archive}" ||
		die "download failed: ${base_url}/${tag}/${archive}"
	download "${base_url}/${tag}/checksums.txt" "${tmp}/checksums.txt" ||
		die "download failed: checksums.txt"

	# 1. Signature of checksums.txt (keyless, identity = the release workflow at this tag).
	if has cosign; then
		download "${base_url}/${tag}/checksums.txt.sigstore.json" "${tmp}/checksums.txt.sigstore.json" ||
			die "download failed: checksums.txt.sigstore.json"
		if cosign verify-blob \
			--bundle "${tmp}/checksums.txt.sigstore.json" \
			--certificate-identity "https://github.com/${REPO}/.github/workflows/release.yml@refs/tags/${tag}" \
			--certificate-oidc-issuer "$OIDC_ISSUER" \
			"${tmp}/checksums.txt" >"${tmp}/cosign.log" 2>&1; then
			ok "signature of checksums.txt verified (cosign, release workflow ${tag})"
		else
			cat "${tmp}/cosign.log" >&2
			die "cosign could not verify the signature of checksums.txt: not installing"
		fi
	elif [ "$require_sig" = 1 ]; then
		die "--require-signature: cosign is not installed (https://docs.sigstore.dev/cosign/system_config/installation/)"
	else
		warn "cosign not found: signature not checked (only the SHA-256 checksum is)"
	fi

	# 2. The archive matches the (signed) checksums.
	want=$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1; exit }' "${tmp}/checksums.txt")
	[ -n "$want" ] || die "${archive} is not listed in checksums.txt"
	got=$(sha256_of "${tmp}/${archive}")
	[ "$want" = "$got" ] || die "checksum mismatch for ${archive} (expected ${want}, got ${got})"
	ok "checksum verified (sha256)"

	tar -xzf "${tmp}/${archive}" -C "$tmp" vigie || die "could not extract vigie from ${archive}"
	# Downloads from a browser carry the quarantine flag; curl ones do not,
	# but a mirror or proxy may. The binaries are not notarized (ADR 0005).
	if [ "$os" = darwin ] && has xattr; then
		xattr -d com.apple.quarantine "${tmp}/vigie" 2>/dev/null || true
	fi
	"${tmp}/vigie" version >/dev/null 2>&1 || die "the downloaded binary does not run on this machine"

	make_dir "$bin_dir"
	as_needed "$bin_dir" install -m 0755 "${tmp}/vigie" "${bin_dir}/vigie"
	ok "installed ${bin_dir}/vigie"

	path_hint "$bin_dir"
	found=$(command -v vigie 2>/dev/null || true)
	if [ -n "$found" ] && [ "$found" != "${bin_dir}/vigie" ]; then
		warn "another vigie comes first in your PATH: ${found}"
	fi

	info ""
	info "Run ${C_BLD}vigie${C_RST} to open your current Kubernetes context."
	info "Shell completion: vigie completion --help"
}

main "$@"
