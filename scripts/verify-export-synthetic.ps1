$ErrorActionPreference = 'Stop'

# S0/S1 验证使用隔离夹具，不允许外部存储连通性探测。
$probeVariables = @(
    'LDP_ENABLE_AGENT_STORAGE_CONNECTIVITY_PROBE'
)
$originalValues = @{}
foreach ($name in $probeVariables) {
    $originalValues[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
    [Environment]::SetEnvironmentVariable($name, 'false', 'Process')
}

try {
    # 这些包只使用临时 SQLite、合成身份、假 Agent、假工具和临时工作区。
    $packages = @(
        './internal/server/exportdomain',
        './internal/agent/agentexec',
        './internal/agent/agentexecution',
        './internal/agent/agentwire',
        './internal/server/httpapi',
        './internal/integration',
        './internal/server/deployment'
    )
    go test -count=1 $packages
    if ($LASTEXITCODE -ne 0) {
        throw "S0/S1 Export 合成验证失败，退出码 $LASTEXITCODE"
    }
    Write-Host 'S0/S1 Export 合成验证通过：未使用真实网络、凭据、用户数据库或 OBDUMPER。'
}
finally {
    foreach ($name in $probeVariables) {
        $value = $originalValues[$name]
        if ($null -eq $value) {
            Remove-Item -LiteralPath "Env:$name" -ErrorAction SilentlyContinue
        } else {
            [Environment]::SetEnvironmentVariable($name, $value, 'Process')
        }
    }
}
