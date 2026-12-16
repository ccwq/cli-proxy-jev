#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

case "${1:-}" in
  windows-amd64)
    target_os=windows
    binary=cli-proxy-jev.exe
    archive=cli-proxy-jev-windows-amd64.zip
    ;;
  linux-amd64)
    target_os=linux
    binary=cli-proxy-jev
    archive=cli-proxy-jev-linux-amd64.tar.gz
    ;;
  *)
    printf 'Usage: bash scripts/package-release.sh {windows-amd64|linux-amd64}\n' >&2
    exit 2
    ;;
esac

mkdir -p dist
stage=$(mktemp -d dist/.release-XXXXXX)
cleanup() {
  rm -f -- "$stage/$binary" "$stage/$archive" "$stage/${archive%.gz}" \
    "$stage/config.example.yaml" "$stage/README.md" "$stage/LICENSE"
  rmdir -- "$stage"
}
trap cleanup EXIT

CGO_ENABLED=0 GOOS="$target_os" GOARCH=amd64 \
  go build -trimpath -buildvcs=false -o "$stage/$binary" ./cmd/cli-proxy-jev

# Only these files may enter a release archive.
files=("$binary" config.example.yaml README.md LICENSE)
cp -- config.example.yaml README.md LICENSE "$stage/"
if [[ "$target_os" == windows ]]; then
  (cd "$stage" && zip -q "$archive" "${files[@]}")
else
  # Set archive modes explicitly; Windows build hosts may not preserve execute bits.
  tar -C "$stage" --mode=0755 -cf "$stage/${archive%.gz}" -- "$binary"
  tar -C "$stage" --mode=0644 -rf "$stage/${archive%.gz}" -- config.example.yaml README.md LICENSE
  gzip -n -c -- "$stage/${archive%.gz}" > "$stage/$archive"
fi
mv -f -- "$stage/$archive" "dist/$archive"
printf 'Created dist/%s\n' "$archive"
