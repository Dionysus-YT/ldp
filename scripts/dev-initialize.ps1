$ErrorActionPreference = 'Stop'
$OutputEncoding = [Text.UTF8Encoding]::new($false)
$repository = Split-Path -Parent $PSScriptRoot
$executable = Join-Path $repository 'var/dev/ldp_server/ldp_server.exe'
$settingsPath = Join-Path $repository 'var/dev/ldp_server/data/settings.json'
$firstInitialization = -not (Test-Path -LiteralPath $settingsPath)
$secret = Read-Host '设置开发环境 admin 密码（至少 8 个字符）' -AsSecureString
$pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
try {
    $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
    "https://127.0.0.1:18443`n$plain" | & $executable -initialize
    if ($LASTEXITCODE -ne 0) { throw '开发环境初始化失败。' }
    # 正式安装默认启用任务能力；全新开发实例仍由 -RealExecution/-NormalImport 明确开启。
    if ($firstInitialization) {
        $settings = Get-Content -LiteralPath $settingsPath -Raw | ConvertFrom-Json
        $settings.realExecutionEnabled = $false
        $settings.normalImportExecutionEnabled = $false
        $settings.directLoadProbeEnabled = $false
        $settings.directLoadExecutionEnabled = $false
        [IO.File]::WriteAllText($settingsPath, ($settings | ConvertTo-Json -Depth 10), [Text.UTF8Encoding]::new($false))
    }
} finally {
    [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer)
    $plain = $null
    $secret.Dispose()
}
