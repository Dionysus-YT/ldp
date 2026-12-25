$ErrorActionPreference = 'Stop'

Push-Location -LiteralPath (Split-Path $PSScriptRoot -Parent)
try {
    node scripts/verify-go.mjs
    if ($LASTEXITCODE -ne 0) { throw "Go verification failed with exit code $LASTEXITCODE" }

    node --test "scripts/*/*.test.mjs"
    if ($LASTEXITCODE -ne 0) { throw "Script tests failed with exit code $LASTEXITCODE" }
    & "$PSScriptRoot/tests/distribution.ps1"
    & "$PSScriptRoot/tests/component-naming.ps1"

    $temp = [IO.Path]::GetFullPath([IO.Path]::GetTempPath())
    $buildRoot = Join-Path $temp ("ldp-verify-" + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $buildRoot | Out-Null
    try {
        node scripts/verify-go-builds.mjs all $buildRoot
        if ($LASTEXITCODE -ne 0) { throw "Go cross-build verification failed with exit code $LASTEXITCODE" }
    }
    finally {
        if ([IO.Path]::GetDirectoryName($buildRoot) -ne $temp.TrimEnd('\','/')) {
            throw "Refusing to remove unexpected verification path: $buildRoot"
        }
        Remove-Item -LiteralPath $buildRoot -Recurse -Force
    }

    npm --prefix web ci
    if ($LASTEXITCODE -ne 0) { throw "npm ci failed with exit code $LASTEXITCODE" }
    npm --prefix web run verify
    if ($LASTEXITCODE -ne 0) { throw "Frontend verification failed with exit code $LASTEXITCODE" }

    & "$PSScriptRoot/check-secrets.ps1"
}
finally {
    Pop-Location
}
