$ErrorActionPreference = 'Stop'

$unformatted = gofmt -l cmd contracts internal migrations
if ($unformatted) {
    throw "Go files need formatting:`n$unformatted"
}

go test ./cmd/... ./contracts/... ./internal/... ./migrations/...
if ($LASTEXITCODE -ne 0) { throw "Go tests failed with exit code $LASTEXITCODE" }
go vet ./cmd/... ./contracts/... ./internal/... ./migrations/...
if ($LASTEXITCODE -ne 0) { throw "Go vet failed with exit code $LASTEXITCODE" }

& "$PSScriptRoot/tests/distribution.ps1"
& "$PSScriptRoot/tests/component-naming.ps1"

$buildRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("ob-data-orch-verify-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $buildRoot | Out-Null
try {
    node "$PSScriptRoot/verify-go-builds.mjs" all $buildRoot
    if ($LASTEXITCODE -ne 0) { throw "Go cross-build verification failed with exit code $LASTEXITCODE" }
}
finally {
    $resolvedBuildRoot = [System.IO.Path]::GetFullPath($buildRoot)
    $resolvedTempRoot = [System.IO.Path]::GetFullPath([System.IO.Path]::GetTempPath())
    if (-not $resolvedBuildRoot.StartsWith($resolvedTempRoot, [System.StringComparison]::OrdinalIgnoreCase)) {
        throw "Refusing to remove unexpected verification path: $resolvedBuildRoot"
    }
    Remove-Item -LiteralPath $resolvedBuildRoot -Recurse -Force
}

Push-Location web
try {
    npm ci
    if ($LASTEXITCODE -ne 0) { throw "npm ci failed with exit code $LASTEXITCODE" }
    npm run lint
    if ($LASTEXITCODE -ne 0) { throw "Frontend lint failed with exit code $LASTEXITCODE" }
    npm run audit:wizards
    if ($LASTEXITCODE -ne 0) { throw "Wizard architecture audit failed with exit code $LASTEXITCODE" }
    npm run audit:business
    if ($LASTEXITCODE -ne 0) { throw "Business architecture audit failed with exit code $LASTEXITCODE" }
    npm run typecheck
    if ($LASTEXITCODE -ne 0) { throw "Frontend typecheck failed with exit code $LASTEXITCODE" }
    npm run test
    if ($LASTEXITCODE -ne 0) { throw "Frontend tests failed with exit code $LASTEXITCODE" }
    npm run build
    if ($LASTEXITCODE -ne 0) { throw "Frontend build failed with exit code $LASTEXITCODE" }
}
finally {
    Pop-Location
}

& "$PSScriptRoot/check-secrets.ps1"
