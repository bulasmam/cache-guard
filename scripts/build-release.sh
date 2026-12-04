#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "usage: $0 <git-tag>" >&2
  exit 2
fi

tag="$1"
semver_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\+([0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*))?$'
if [[ ! "$tag" =~ $semver_re ]]; then
  echo "error: tag must be a semantic version like v1.2.3, v1.2.3-rc.1, or v1.2.3-rc.1+build.5" >&2
  exit 2
fi

root_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root_dir"

dist_dir="$root_dir/dist"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

rm -rf "$dist_dir"
mkdir -p "$dist_dir"

build_archive() {
  local goos="$1"
  local goarch="$2"
  local pkg="cache-guard-${goos}-${goarch}"
  local pkg_dir="$tmp_dir/$pkg"
  local binary="cache-guard"
  local ldflags="-s -w -X main.version=${tag}"

  mkdir -p "$pkg_dir"
  if [[ "$goos" == "windows" ]]; then
    binary="cache-guard.exe"
  fi

  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
    -trimpath \
    -ldflags "$ldflags" \
    -o "$pkg_dir/$binary" \
    ./cmd/cache-guard

  cp README.md LICENSE "$pkg_dir/"

  if [[ "$goos" == "windows" ]]; then
    (cd "$tmp_dir" && zip -q -r "$dist_dir/$pkg.zip" "$pkg")
  else
    tar -C "$tmp_dir" -czf "$dist_dir/$pkg.tar.gz" "$pkg"
  fi
}

build_archive linux amd64
build_archive linux arm64
build_archive darwin amd64
build_archive darwin arm64
build_archive windows amd64
build_archive windows arm64

(
  cd "$dist_dir"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum cache-guard-* > SHA256SUMS
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 cache-guard-* > SHA256SUMS
  else
    echo "error: sha256sum or shasum is required to write SHA256SUMS" >&2
    exit 1
  fi
)

echo "built release artifacts in $dist_dir"
ls -lh "$dist_dir"
