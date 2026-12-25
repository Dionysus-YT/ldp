[CmdletBinding()]
param(
    [string]$OutputDirectory = (Join-Path (Split-Path -Parent $PSScriptRoot) ('artifacts\release-' + (Get-Date -Format 'yyyyMMdd-HHmmss'))),
    [ValidatePattern('^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$')]
    [string]$Version = '1.0.0-rc.6',
    [ValidateNotNullOrEmpty()]
    [string]$Target
)
$ErrorActionPreference = 'Stop'
$buildTargets = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'build-targets.json') -Raw -Encoding UTF8 | ConvertFrom-Json
$serverTargets = $buildTargets
if ($Target) {
    $serverTargets = @($buildTargets | Where-Object { $_.id -ceq $Target })
    if ($serverTargets.Count -eq 0) {
        throw "不支持构建目标 $Target。可选目标为 $($buildTargets.id -join '、')。"
    }
}
Add-Type -AssemblyName System.IO.Compression, System.IO.Compression.FileSystem
$repository = Split-Path -Parent $PSScriptRoot
$output = [IO.Path]::GetFullPath($OutputDirectory)
if (Test-Path -LiteralPath $output) { throw '构建输出必须是新的独立目录，不能覆盖安装目录。' }
New-Item -ItemType Directory -Path $output | Out-Null
$savedOS=$env:GOOS; $savedArch=$env:GOARCH; $savedCGO=$env:CGO_ENABLED
Push-Location $repository
try {
    $commit = (git rev-parse HEAD).Trim()
    if ($LASTEXITCODE -ne 0) { throw '无法取得发布源码版本。' }
    $dirty = @(git status --porcelain --untracked-files=normal).Count -gt 0
    if ($LASTEXITCODE -ne 0) { throw '无法核对发布源码状态。' }
    if ($dirty) { $commit += '-dirty' }
    $buildTime = [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ')
    $linkFlags = "-X ldp/internal/buildinfo.Version=$Version -X ldp/internal/buildinfo.Commit=$commit -X ldp/internal/buildinfo.BuildTime=$buildTime"
    Push-Location web
    try { npm run build; if ($LASTEXITCODE -ne 0) { throw '网页构建失败。' } } finally { Pop-Location }
    $env:CGO_ENABLED='0'
    # 只打包清单中的本地原包，不访问外网，不从开发运行目录收集文件。
    $installerRoot = Join-Path $repository 'var\installers'
    $installerManifest = Get-Content -LiteralPath (Join-Path $repository 'internal\server\deployment\installers.json') -Raw -Encoding UTF8 | ConvertFrom-Json
    $installerFiles = foreach ($entry in $installerManifest.PSObject.Properties) {
        $source = Join-Path $installerRoot $entry.Name
        if (-not (Test-Path -LiteralPath $source -PathType Leaf)) { Write-Warning "未提供安装包：$($entry.Name)"; continue }
        $file = Get-Item -LiteralPath $source
        if ($file.Length -eq 0 -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw "无效安装包：$($entry.Name)" }
        if ($entry.Value.sha256 -and (Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash -ne $entry.Value.sha256) { throw "安装包校验失败：$($entry.Name)" }
        $source
    }
    $agentPayload = $null
    foreach ($serverTarget in $serverTargets) {
        $env:GOOS = $serverTarget.goos
        $env:GOARCH = $serverTarget.goarch
        $platform = $serverTarget.id
        $packageName = "ldp_server-$platform"
        $directory = Join-Path $output $packageName
        New-Item -ItemType Directory -Path $directory | Out-Null
        Write-Output "构建控制面 $platform"
        go build -trimpath -ldflags $linkFlags -o (Join-Path $directory "ldp_server$($serverTarget.extension)") ./cmd/ldp_server
        if ($LASTEXITCODE -ne 0) { throw "控制面 $platform 构建失败。" }
        Copy-Item -LiteralPath (Join-Path $repository 'web\dist') -Destination (Join-Path $directory 'web') -Recurse
        $installerDirectory = New-Item -ItemType Directory -Path (Join-Path $directory 'installers')
        foreach ($source in $installerFiles) { Copy-Item -LiteralPath $source -Destination $installerDirectory.FullName }
        # 每个控制面包都附带完整的 Agent 下载资源，由首个包构建一次。
        if ($null -eq $agentPayload) {
            $agentPayload = Join-Path $directory 'agents'
            foreach ($agentTarget in $buildTargets) {
                $env:GOOS = $agentTarget.goos
                $env:GOARCH = $agentTarget.goarch
                $agentPlatform = $agentTarget.id
                $agentDirectory=Join-Path $agentPayload $agentPlatform
                New-Item -ItemType Directory -Path $agentDirectory -Force | Out-Null
                Write-Output "构建 Agent $agentPlatform"
                go build -trimpath -ldflags $linkFlags -o (Join-Path $agentDirectory "ldp_agent$($agentTarget.extension)") ./cmd/ldp_agent
                if ($LASTEXITCODE -ne 0) { throw "Agent $agentPlatform 构建失败。" }
                if ($agentTarget.goos -eq 'windows') { Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'distribution\启动.cmd'),(Join-Path $PSScriptRoot 'distribution\manage.ps1') -Destination $agentDirectory }
                else { Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'distribution\start.sh') -Destination $agentDirectory }
            }
        } else {
            Copy-Item -LiteralPath $agentPayload -Destination (Join-Path $directory 'agents') -Recurse
        }
        if ($serverTarget.goos -eq 'windows') { Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'distribution\启动.cmd'),(Join-Path $PSScriptRoot 'distribution\manage.ps1') -Destination $directory }
        else { Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'distribution\start.sh') -Destination $directory }
        # 显式使用正斜杠写入条目名，确保 Windows PowerShell 生成的 ZIP 可在 Linux 正确解压。
        $archive = [IO.Compression.ZipFile]::Open("$directory.zip", [IO.Compression.ZipArchiveMode]::Create)
        try {
            foreach ($file in [IO.Directory]::EnumerateFiles($directory, '*', [IO.SearchOption]::AllDirectories)) {
                $relative = $file.Substring($directory.Length + 1).Replace('\', '/')
                [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file, "$packageName/$relative", [IO.Compression.CompressionLevel]::Optimal)
            }
        } finally {
            $archive.Dispose()
        }
    }
    $packages = @(Get-ChildItem -LiteralPath $output -Filter '*.zip' -File | Sort-Object Name | ForEach-Object {
        [ordered]@{ name = $_.Name; sizeBytes = $_.Length; sha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $_.FullName).Hash.ToLowerInvariant() }
    })
    $sums = ($packages | ForEach-Object { "$($_.sha256)  $($_.name)" }) -join "`n"
    [IO.File]::WriteAllText((Join-Path $output 'SHA256SUMS.txt'), $sums + "`n", [Text.UTF8Encoding]::new($false))
    $manifest = [ordered]@{ formatVersion = 'ldp-release-v1'; version = $Version; commit = $commit; buildTime = $buildTime; packages = $packages }
    [IO.File]::WriteAllText((Join-Path $output 'release-manifest.json'), ($manifest | ConvertTo-Json -Depth 5) + "`n", [Text.UTF8Encoding]::new($false))
    Write-Output "安装包已生成：$output"
} finally { $env:GOOS=$savedOS; $env:GOARCH=$savedArch; $env:CGO_ENABLED=$savedCGO; Pop-Location }
