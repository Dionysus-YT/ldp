$ErrorActionPreference = 'Stop'
$tokens=$null; $errors=$null
$managerPath = Join-Path $PSScriptRoot '../distribution/manage.ps1'
$ast = [Management.Automation.Language.Parser]::ParseFile($managerPath,[ref]$tokens,[ref]$errors)
if ($errors.Count) { throw $errors[0] }
# 只载入被测事务；系统服务、密码输入和系统账户均由合成端口替代。
foreach ($functionName in @('Test-ServiceExecutable','Convert-ServiceCommand','Resolve-ServiceInstallation','Update-Launchers','Invoke-ServiceNameMigration')) {
    $definition = $ast.Find({ param($node) $node -is [Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $functionName },$true)
    if (-not $definition) { throw "缺少迁移函数 $functionName。" }
    . ([scriptblock]::Create($definition.Extent.Text))
}
$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('ldp-naming-' + [guid]::NewGuid().ToString('N'))
function Read-Host { param([string]$Prompt,[switch]$AsSecureString)
    if (-not $AsSecureString) { throw '迁移不得使用普通文本读取账户密码。' }
    return ConvertTo-SecureString 'synthetic-service-password' -AsPlainText -Force
}
function Get-Service { param([string]$Name,[string]$ErrorAction)
    if ($script:serviceStates.ContainsKey($Name)) { return [pscustomobject]@{Status=$script:serviceStates[$Name]} }
    return $null
}
function Stop-App {
    $script:events.Add('stop-old') | Out-Null
    $script:serviceStates[$script:oldName]='Stopped'
    if ($script:scenario -eq 'stop-failure') { throw '合成停服核验失败。' }
}
function Set-ServiceStartMode { param($Registration,[string]$Mode)
    $script:events.Add("mode-$Mode") | Out-Null
}
function Assert-ListenerReleased { param([string]$ExecutablePath,[string]$DataDirectory)
    $script:events.Add('check-stopped') | Out-Null
}
function Copy-ServiceRuntimeSettings { param([string]$OldName,[string]$NewName)
    $script:events.Add('copy-runtime-settings') | Out-Null
}
function Install-AppService { param([string]$ExecutablePath,[Security.SecureString]$Password)
    if ($Password.Length -eq 0) { throw '合成口令未传递。' }
    $script:events.Add('install-new') | Out-Null
    $script:serviceStates[$script:newName]='Stopped'
    if ($script:scenario -eq 'install-failure') { throw '合成安装失败。' }
}
function Get-CimInstance { param([string]$ClassName,[string]$Filter)
    return [pscustomobject]@{Name=$script:newName}
}
function Invoke-CimMethod { param($InputObject,[string]$MethodName,$Arguments)
    $script:changedCommand=$Arguments.PathName
    $script:changedMode=$Arguments.StartMode
    return [pscustomobject]@{ReturnValue=0}
}
function Start-AppService { param([string]$ServiceName,[string]$ExecutablePath,[bool]$Agent)
    $script:events.Add("start-$ServiceName") | Out-Null
    $script:serviceStates[$ServiceName]='Running'
    if ($ServiceName -eq $script:newName -and $script:scenario -in @('health-failure','restore-failure')) { throw '合成健康失败。' }
    if ($ServiceName -eq $script:oldName -and $script:scenario -eq 'restore-failure') { throw '合成恢复失败。' }
}
function Remove-AppService { param([string]$ServiceName)
    $script:events.Add("remove-$ServiceName") | Out-Null
    $script:serviceStates.Remove($ServiceName)
}
try {
    foreach ($state in @('fresh','canonical','legacy','conflict','legacy-start')) {
        $script:serviceStates=@{}
        if ($state -in @('canonical','conflict')) { $script:serviceStates.ldp_server='Running' }
        if ($state -in @('legacy','conflict','legacy-start')) { $script:serviceStates.OBDataOrch='Running' }
        $action = if ($state -eq 'legacy-start') { 'Start' } else { 'Upgrade' }
        $rejected=$false
        try { $resolved=Resolve-ServiceInstallation 'ldp_server' 'OBDataOrch' $action } catch { $rejected=$true }
        if (($state -in @('conflict','legacy-start')) -ne $rejected) { throw '新旧服务冲突或旧名启动未失败关闭。' }
        if (-not $rejected -and (($state -eq 'legacy') -ne $resolved.IsLegacy)) { throw '安装来源识别错误。' }
        Write-Output "PASS: discovery $state"
    }
    foreach ($script:scenario in @('server-success','agent-success','server-stopped','agent-stopped','install-failure','health-failure','stop-failure','restore-failure','disabled','collision','wrong-path','pending')) {
        $base = Join-Path $testRoot $script:scenario
        $root = Join-Path $base 'installed'
        $source = Join-Path $base 'new'
        $agent = $script:scenario -in @('agent-success','agent-stopped')
        $script:oldName = if ($agent) { 'OBDataOrchAgent' } else { 'OBDataOrch' }
        $script:newName = if ($agent) { 'ldp_agent' } else { 'ldp_server' }
        $oldBinary = if ($agent) { 'agent.exe' } else { 'control-plane.exe' }
        $oldExecutable=Join-Path $root $oldBinary
        $newExecutable=Join-Path $root "$script:newName.exe"
        $script:serviceStates=@{}; $script:serviceStates[$script:oldName]='Running'
        if ($script:scenario -in @('server-stopped','agent-stopped')) { $script:serviceStates[$script:oldName]='Stopped' }
        $script:events=[Collections.Generic.List[string]]::new()
        New-Item -ItemType Directory -Path $root,$source,(Join-Path $root 'data') | Out-Null
        Set-Content -LiteralPath $oldExecutable -Value 'original-program'
        Set-Content -LiteralPath (Join-Path $source "$script:newName.exe") -Value 'new-program'
        foreach ($file in @('启动.cmd','manage.ps1')) {
            Set-Content -LiteralPath (Join-Path $root $file) -Value 'original-launcher'
            Set-Content -LiteralPath (Join-Path $source $file) -Value 'new-launcher'
        }
        foreach ($file in @('data/identity','data/settings.json','agent-config.json','ldp_server-ca.pem')) { Set-Content -LiteralPath (Join-Path $root $file) -Value 'original-state' }
        if (-not $agent) {
            foreach ($directory in @('web','agents')) {
                New-Item -ItemType Directory -Path (Join-Path $root $directory),(Join-Path $source $directory) | Out-Null
                Set-Content -LiteralPath (Join-Path $root "$directory/retained") -Value 'original-resource'
                Set-Content -LiteralPath (Join-Path $source "$directory/replacement") -Value 'new-resource'
            }
        }
        $registration=[pscustomobject]@{PathName=('"' + $oldExecutable + '" -data-dir "E:\synthetic data"');StartMode='Auto'}
        if ($script:scenario -eq 'disabled') { $registration.StartMode='Disabled' }
        if ($script:scenario -eq 'collision') { Set-Content -LiteralPath $newExecutable -Value 'conflicting-program' }
        if ($script:scenario -eq 'wrong-path') { $registration.PathName='"E:\other\control-plane.exe"' }
        if ($script:scenario -eq 'pending') { $script:serviceStates[$script:oldName]='StopPending' }
        $failed=$false; $failure=$null
        try { Invoke-ServiceNameMigration $source $root $script:oldName $script:newName $oldExecutable $newExecutable $registration $agent } catch { $failed=$true; $failure=$_.Exception }
        if ($script:scenario -in @('server-success','agent-success','server-stopped','agent-stopped')) {
            if ($failed -or (Test-Path -LiteralPath $oldExecutable) -or (Get-Content -LiteralPath $newExecutable) -ne 'new-program') { throw "迁移成功场景失败：$script:scenario；$failure" }
            $expectedStatus = if ($script:scenario -in @('server-stopped','agent-stopped')) { 'Stopped' } else { 'Running' }
            if ($script:serviceStates.ContainsKey($script:oldName) -or $script:serviceStates[$script:newName] -ne $expectedStatus) { throw '迁移未保留原服务状态。' }
            if ($script:changedCommand -cne ('"' + $newExecutable + '" -data-dir "E:\synthetic data"') -or $script:changedMode -ne 'Automatic') { throw '迁移改变原启动参数或自启方式。' }
            if ($script:events.IndexOf('stop-old') -gt $script:events.IndexOf('install-new') -or $script:events.IndexOf("start-$script:newName") -gt $script:events.IndexOf("remove-$script:oldName")) { throw '迁移提交顺序错误。' }
            if ($expectedStatus -eq 'Stopped' -and $script:events.Contains("start-$script:newName")) { throw '停止状态迁移仍启动了新服务。' }
        } else {
            if (-not $failed -or (Get-Content -LiteralPath $oldExecutable) -ne 'original-program') { throw "失败场景未保留原程序：$script:scenario" }
            if ($script:scenario -ne 'collision' -and (Test-Path -LiteralPath $newExecutable)) { throw '失败后仍保留待运行的新程序。' }
            if ($script:scenario -in @('disabled','collision','wrong-path','pending') -and $script:events.Count -ne 0) { throw '预检失败仍操作服务。' }
            if (-not $agent -and (Get-Content -LiteralPath (Join-Path $root 'web/retained')) -ne 'original-resource') { throw '失败后未恢复原静态资源。' }
        }
        foreach ($file in @('data/identity','data/settings.json','agent-config.json','ldp_server-ca.pem')) {
            if ((Get-Content -LiteralPath (Join-Path $root $file)) -ne 'original-state') { throw '迁移覆盖了配置、身份或信任。' }
        }
        $backups=@(Get-ChildItem -LiteralPath $root -Directory -Filter '.ldp-migration-*')
        if (($script:scenario -eq 'restore-failure') -ne ($backups.Count -eq 1)) { throw '恢复材料保留或清理不符合实际事务状态。' }
        Write-Output "PASS: $script:scenario"
    }
} finally {
    $resolved=[IO.Path]::GetFullPath($testRoot)
    $temp=[IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\','/') + [IO.Path]::DirectorySeparatorChar
    if (-not $resolved.StartsWith($temp,[StringComparison]::OrdinalIgnoreCase)) { throw '测试清理路径越界。' }
    if (Test-Path -LiteralPath $resolved) { Remove-Item -LiteralPath $resolved -Recurse -Force }
}
