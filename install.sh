#!/bin/sh
# Installs the latest hostundo release to /usr/local/bin/hostundo:
#   curl -fsSL https://raw.githubusercontent.com/Chandan-yad/hostundo/main/install.sh | sh
# Pin a version with HOSTUNDO_VERSION=v0.2.0. It checks the download against the release's
# SHA256SUMS and, when the GitHub CLI is logged in, that GitHub Actions built it from this repository.
# Nothing is installed if a check fails.
set -eu

repo=Chandan-yad/hostundo

die() {
	echo "hostundo install: $*" >&2
	exit 1
}

main() {
	[ "$(uname -s)" = Linux ] || die "hostundo runs on Linux only"
	command -v curl >/dev/null || die "curl is needed"
	command -v sha256sum >/dev/null || die "sha256sum is needed"
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "no release build for $(uname -m); build it instead: go install github.com/$repo@latest" ;;
	esac
	version=${HOSTUNDO_VERSION:-latest}
	case $version in
	latest) url=https://github.com/$repo/releases/latest/download ;;
	v[0-9]*.[0-9]*.[0-9]*) url=https://github.com/$repo/releases/download/$version ;;
	*) die "HOSTUNDO_VERSION must look like v0.2.0" ;;
	esac
	bin=hostundo-linux-$arch

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	cd "$tmp"
	for f in "$bin" SHA256SUMS; do
		curl -fsSL --proto '=https' --tlsv1.2 -o "$f" "$url/$f" || die "could not download $url/$f (is $version a release?)"
	done
	grep "  $bin\$" SHA256SUMS | sha256sum -c - >/dev/null 2>&1 || die "$bin does not match SHA256SUMS; not installing"
	if command -v gh >/dev/null && gh auth status >/dev/null 2>&1; then
		gh attestation verify "$bin" --repo "$repo" >/dev/null || die "$bin was not built by $repo's CI; not installing"
		echo "Checked: GitHub Actions built $bin from $repo."
	else
		echo "Checked the SHA-256. To also check who built it, install and log in to the GitHub CLI and run this again."
	fi

	sudo=
	[ "$(id -u)" = 0 ] || sudo=sudo
	$sudo install -m 0755 "$bin" /usr/local/bin/hostundo
	echo "Installed $(/usr/local/bin/hostundo version) to /usr/local/bin/hostundo."
	echo "Next: sudo hostundo snap -label before-agent   (then let the agent work, and run: sudo hostundo diff)"
}

# Everything runs from here, so a download cut off half way runs nothing.
main "$@"
