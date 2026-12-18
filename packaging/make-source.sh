#!/bin/sh
# Makes the two source files an OBS build needs: svmm-agent-VERSION.tar.gz (the tag) and
# vendor.tar.gz (the Go modules, since OBS builds have no network). Run in a clean clone:
#   packaging/make-source.sh 0.5.0 [OUTDIR]
set -eu
ver=${1:?usage: make-source.sh VERSION [OUTDIR]}
out=${2:-.}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"; out=$(cd "$out" && pwd)
cd "$root"
git archive --prefix="svmm-agent-$ver/" -o "$out/svmm-agent-$ver.tar.gz" HEAD
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
git archive HEAD go.mod go.sum | tar -x -C "$tmp"
git archive HEAD | tar -x -C "$tmp"
( cd "$tmp" && go mod vendor )
tar -C "$tmp" -czf "$out/vendor.tar.gz" vendor
echo "wrote $out/svmm-agent-$ver.tar.gz and $out/vendor.tar.gz"
