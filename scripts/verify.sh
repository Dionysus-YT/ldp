#!/usr/bin/env sh
set -eu

cd "$(dirname "$0")/.."

node scripts/verify-go.mjs
node --test "scripts/*/*.test.mjs"
sh scripts/tests/distribution.sh
sh scripts/tests/component-naming.sh

build_root=$(mktemp -d)
trap 'rm -rf "$build_root"' EXIT INT TERM
node scripts/verify-go-builds.mjs all "$build_root"

npm --prefix web ci
npm --prefix web run verify

sh scripts/check-secrets.sh
