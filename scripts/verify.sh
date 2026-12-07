#!/usr/bin/env sh
set -eu

unformatted=$(gofmt -l cmd contracts internal migrations)
if [ -n "$unformatted" ]; then
  printf 'Go files need formatting:\n%s\n' "$unformatted" >&2
  exit 1
fi

go test ./cmd/... ./contracts/... ./internal/... ./migrations/...
go vet ./cmd/... ./contracts/... ./internal/... ./migrations/...
sh "$(dirname "$0")/tests/distribution.sh"
sh "$(dirname "$0")/tests/component-naming.sh"

build_root=$(mktemp -d)
trap 'rm -rf "$build_root"' EXIT INT TERM
node "$(dirname "$0")/verify-go-builds.mjs" all "$build_root"

(
  cd web
  npm ci
  npm run lint
  npm run audit:wizards
  npm run audit:business
  npm run typecheck
  npm run test
  npm run build
)

"$(dirname "$0")/check-secrets.sh"
