#!/bin/bash
# Repackage the platform bundles with OURCOMPUTE naming: fresh client binary
# (built from this repo) + the bundled Strata runtime carried over from the
# previous package. Output goes to the site download dir.
set -eu
DL="${1:-/opt/inference/freeai/cloud/site/download}"
BUILD=/tmp/opencode/build
STAGE=/tmp/opencode/pkg-stage

# build fresh binaries
cd "$(dirname "$0")/../client"
for t in "linux amd64" "linux arm64" "darwin amd64" "darwin arm64" "windows amd64"; do
  set -- $t; ext=""; [ "$1" = windows ] && ext=.exe
  CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -o "$BUILD/ourcompute-node-$1-$2$ext" .
done

repack() { # old_name new_name platform_binary
  local old="$DL/$1" new="$DL/$2" bin="$BUILD/$3"
  [ -f "$old" ] || { echo "skip $1 (missing)"; return; }
  rm -rf "$STAGE"; mkdir -p "$STAGE"
  case "$old" in
    *.tar.gz) tar xzf "$old" -C "$STAGE" ;;
    *.zip)    unzip -q "$old" -d "$STAGE" ;;
  esac
  if [ -d "$STAGE/FREE.AI" ]; then mv "$STAGE/FREE.AI" "$STAGE/OURCOMPUTE"; fi
  find "$STAGE/OURCOMPUTE/bin" -maxdepth 1 -type f -delete
  local tname="ourcompute-node"; case "$bin" in *.exe) tname="ourcompute-node.exe";; esac
  cp "$bin" "$STAGE/OURCOMPUTE/bin/$tname"
  chmod +x "$STAGE/OURCOMPUTE/bin/$tname"
  rm -f "$old"
  case "$new" in
    *.tar.gz) tar czf "$new" -C "$STAGE" OURCOMPUTE ;;
    *.zip)    (cd "$STAGE" && zip -qr "$new" OURCOMPUTE) ;;
  esac
  echo "packed $new"
}

repack ourcompute-linux.tar.gz  ourcompute-linux.tar.gz  ourcompute-node-linux-amd64
repack ourcompute-mac.zip       ourcompute-mac.zip       ourcompute-node-darwin-arm64
repack ourcompute-mac-intel.zip ourcompute-mac-intel.zip ourcompute-node-darwin-amd64
repack ourcompute-windows.zip   ourcompute-windows.zip   ourcompute-node-windows-amd64.exe

# bare fallback binaries
for b in "$BUILD"/ourcompute-node-*; do cp "$b" "$DL/"; done
rm -f "$DL"/freeai-node-* 
echo done
