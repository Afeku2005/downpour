#!/bin/sh
# Builds Downpour for every system into dist/.
set -e
cd "$(dirname "$0")"
rm -rf dist && mkdir dist
b() { CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -ldflags "-s -w $4" -o "dist/$3" . ; }
b windows amd64 Downpour.exe "-H windowsgui"
b darwin arm64 downpour-mac-apple-silicon
b darwin amd64 downpour-mac-intel
b linux amd64 downpour-linux
(cd dist && python3 -m zipfile -c Downpour-Windows.zip Downpour.exe)
