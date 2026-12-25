[CmdletBinding()]
param([ValidateSet('Start','Stop','Upgrade','Status','AuditAccess')][string]$Action)

$ErrorActionPreference = 'Stop'
function Test-ServiceExecutable([string]$CommandLine, [string]$ExpectedPath) {
    # 只比较完整的首个参数；无空格路径可不带引号，拒绝相同前缀的其他程序。
    $match = [regex]::Match($CommandLine, '^\s*(?:"([^"\r\n]+)"|([^\s"]+))(?=\s|$)')
    if (-not $match.Success) { return $false }
    $path = if ($match.Groups[1].Success) { $match.Groups[1].Value } else { $match.Groups[2].Value }
    return [string]::Equals($path, $ExpectedPath, [StringComparison]::OrdinalIgnoreCase)
}

function Resolve-ServiceAccountSID([string]$AccountName) {
    # 服务使用 .\ 记录本机账户，先补全机器名，再由系统解析实际身份。
    if ($AccountName.StartsWith('.\', [StringComparison]::Ordinal)) {
        if ([string]::IsNullOrWhiteSpace($env:COMPUTERNAME)) { throw '无法解析本机服务账户。' }
        $AccountName = $env:COMPUTERNAME + $AccountName.Substring(1)
    }
    return ([Security.Principal.NTAccount]::new($AccountName)).Translate([Security.Principal.SecurityIdentifier])
}

function Test-ServiceAccount([string]$AccountName, [Security.Principal.SecurityIdentifier]$ExpectedSID) {
    # 名称格式、大小写或账户别名不代表身份变化；仅相同 SID 可维护已有身份。
    if ([string]::IsNullOrWhiteSpace($AccountName) -or $null -eq $ExpectedSID) { return $false }
    try {
        $accountSID = Resolve-ServiceAccountSID $AccountName
        return $null -ne $accountSID -and $accountSID.Equals($ExpectedSID)
    } catch {
        # 无法解析账户时保持拒绝，不回退到名称或仅用户名比较。
        return $false
    }
}

function Initialize-Agent([string]$ExecutablePath, [string]$ServiceStatus) {
    if ($ServiceStatus -and $ServiceStatus -ne 'Stopped') {
        return
    }
    & $ExecutablePath -initialize
    if ($LASTEXITCODE -ne 0) { throw 'Agent 关联或身份核验未完成，未启动服务；请检查接入提示后再次启动。' }
}

function Update-Launchers([string]$SourceDirectory, [string]$TargetDirectory) {
    # 当前 PowerShell 已解析完整脚本；更新入口后，下次菜单使用新版本。
    foreach ($launcher in @('启动.cmd','manage.ps1')) {
        $inputPath = Join-Path $SourceDirectory $launcher
        $targetPath = Join-Path $TargetDirectory $launcher
        Copy-Item -LiteralPath $inputPath -Destination $targetPath -Force
        if ((Get-FileHash -LiteralPath $inputPath).Hash -ne (Get-FileHash -LiteralPath $targetPath).Hash) {
            throw '启动入口安装校验失败，未声明升级成功。'
        }
    }
}

function Convert-ServiceCommand([string]$CommandLine, [string]$OldPath, [string]$NewPath) {
    # 仅替换已核验的程序参数，原启动参数和数据目录逐字保留。
    if (-not (Test-ServiceExecutable $CommandLine $OldPath)) { throw '原服务程序路径不匹配，未迁移。' }
    $match = [regex]::Match($CommandLine, '^\s*(?:"([^"\r\n]+)"|([^\s"]+))(?=\s|$)')
    return '"' + $NewPath + '"' + $CommandLine.Substring($match.Length)
}

function Resolve-ServiceInstallation([string]$NewName, [string]$OldName, [string]$Action) {
    $current = Get-Service -Name $NewName -ErrorAction SilentlyContinue
    $previous = Get-Service -Name $OldName -ErrorAction SilentlyContinue
    if ($current -and $previous) { throw '新旧服务同时存在，未操作任何服务；请核对安装状态。' }
    if ($previous) {
        if ($Action -notin @('Upgrade', 'Stop', 'Status')) {
            throw '检测到旧名称服务，请从原安装目录选择“3 升级”完成命名迁移。'
        }
        return [pscustomobject]@{ Name=$OldName; IsLegacy=$true; Service=$previous }
    }
    return [pscustomobject]@{ Name=$NewName; IsLegacy=$false; Service=$current }
}

function Set-ServiceStartMode($Registration, [string]$Mode) {
    if ($Mode -eq 'Auto') { $Mode = 'Automatic' }
    $result = Invoke-CimMethod -InputObject $Registration -MethodName ChangeStartMode -Arguments @{ StartMode=$Mode }
    if ($result.ReturnValue -ne 0) { throw '服务启动方式更新失败。' }
}

function Install-AppService([string]$ExecutablePath, [Security.SecureString]$Password) {
    # 与首次安装共用标准输入通道，密码不进入 argv、服务配置或恢复目录。
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($Password)
    try {
        $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        $plain | & $ExecutablePath -install-service
        if ($LASTEXITCODE -ne 0) { throw '服务安装失败，请检查原账户密码与系统权限。' }
    } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer); $plain=$null }
}

function Assert-ListenerReleased([string]$ExecutablePath, [string]$DataDirectory) {
    & $ExecutablePath -check-stopped -data-dir $DataDirectory
    if ($LASTEXITCODE -ne 0) { throw '控制面监听地址核验失败，未允许替换程序。请查看上方诊断。' }
}

function Copy-ServiceRuntimeSettings([string]$OldName, [string]$NewName) {
    # 服务级环境只在本机注册表之间传递，不打印、不进入恢复目录或进程参数。
    $oldKey = Get-Item -LiteralPath "HKLM:\SYSTEM\CurrentControlSet\Services\$OldName"
    try {
        $environment = $oldKey.GetValue('Environment',$null,[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $delayed = $oldKey.GetValue('DelayedAutoStart',$null)
        $newKey = "HKLM:\SYSTEM\CurrentControlSet\Services\$NewName"
        if ($null -ne $environment) { New-ItemProperty -LiteralPath $newKey -Name Environment -PropertyType MultiString -Value $environment -Force | Out-Null }
        if ($null -ne $delayed) { New-ItemProperty -LiteralPath $newKey -Name DelayedAutoStart -PropertyType DWord -Value $delayed -Force | Out-Null }
    } finally { $environment=$null; $oldKey.Dispose() }
}

function Start-AppService([string]$ServiceName, [string]$ExecutablePath, [bool]$Agent) {
    Start-Service -Name $ServiceName
    $controller = Get-Service -Name $ServiceName
    try { $controller.WaitForStatus('Running',[TimeSpan]::FromSeconds(30)) } finally { $controller.Dispose() }
    Start-Sleep -Seconds 3
    if ((Get-Service -Name $ServiceName).Status -ne 'Running') { throw '服务启动后退出。' }
    if (-not $Agent) {
        for ($attempt = 1; $attempt -le 6; $attempt++) {
            & $ExecutablePath -health-check
            if ($LASTEXITCODE -eq 0) { return }
            if ($attempt -lt 6) { Start-Sleep -Seconds 1 }
        }
        throw '控制面健康检查未通过，不能视为启动成功。'
    }
}

function Remove-AppService([string]$ServiceName) {
    $controller = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if (-not $controller) { return }
    try {
        if ($controller.Status -ne 'Stopped') {
            Stop-Service -Name $ServiceName
            $controller.WaitForStatus('Stopped',[TimeSpan]::FromSeconds(60))
        }
    } finally { $controller.Dispose() }
    & sc.exe delete $ServiceName | Out-Null
    if ($LASTEXITCODE -ne 0) { throw '服务注册删除失败，请保留恢复材料。' }
}

function Invoke-ServiceNameMigration([string]$SourceDirectory, [string]$InstallDirectory,
    [string]$OldName, [string]$NewName, [string]$OldExecutable, [string]$NewExecutable,
    $Registration, [bool]$Agent) {
    if (Test-Path -LiteralPath $NewExecutable) { throw '新旧程序同时存在，无法确认安装状态，未迁移。' }
    if ($Registration.StartMode -notin @('Auto','Manual')) { throw '原服务已禁用或启动方式未知，未迁移。' }
    $commandLine = Convert-ServiceCommand $Registration.PathName $OldExecutable $NewExecutable
    if ([IO.Path]::GetFullPath($InstallDirectory) -ne $InstallDirectory -or
        [IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($OldExecutable)) -ne $InstallDirectory -or
        [IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($NewExecutable)) -ne $InstallDirectory) { throw '迁移程序路径越界。' }
    $originalStatus = (Get-Service -Name $OldName).Status
    if ($originalStatus -notin @('Running','Stopped')) { throw '原服务状态未知或正在转换，未迁移。' }
    $wasRunning = $originalStatus -eq 'Running'
    $backup = Join-Path $InstallDirectory ('.ldp-migration-' + [guid]::NewGuid().ToString('N'))
    $files = @([IO.Path]::GetFileName($OldExecutable),'启动.cmd','manage.ps1')
    if (-not $Agent) { $files += @('web','agents') }
    $sourceExecutable = Join-Path $SourceDirectory ([IO.Path]::GetFileName($NewExecutable))
    $password = Read-Host '命名迁移需以原 Windows 账户重建服务，请输入该账户密码（不是 PIN）' -AsSecureString
    $stopped = $false
    $committed = $false
    $restored = $false
    try {
        # 快照仅包含程序资源；配置、数据库、身份和日志始终留在原位置。
        New-Item -ItemType Directory -Path $backup | Out-Null
        foreach ($file in $files) {
            $original = Join-Path $InstallDirectory $file
            if (Test-Path -LiteralPath $original) { Copy-Item -LiteralPath $original -Destination (Join-Path $backup $file) -Recurse }
        }
        if ((Get-FileHash -LiteralPath $OldExecutable).Hash -ne (Get-FileHash -LiteralPath (Join-Path $backup ([IO.Path]::GetFileName($OldExecutable)))).Hash) { throw '原程序恢复副本校验失败，未停服。' }
        Stop-App
        $stopped = $true
        if (-not $Agent) {
            Assert-ListenerReleased $sourceExecutable (Join-Path $InstallDirectory 'data')
        }
        # 原服务暂时禁用，迁移中断也不能让两个自动服务同时使用同一份状态。
        Set-ServiceStartMode $Registration 'Disabled'
        Remove-Item -LiteralPath $OldExecutable
        Copy-Item -LiteralPath $sourceExecutable -Destination $NewExecutable
        if ((Get-FileHash -LiteralPath $sourceExecutable).Hash -ne (Get-FileHash -LiteralPath $NewExecutable).Hash) { throw '新版程序安装校验失败。' }
        if (-not $Agent) {
            foreach ($directory in @('web','agents')) {
                $target = Join-Path $InstallDirectory $directory
                if (Test-Path -LiteralPath $target) { Remove-Item -LiteralPath $target -Recurse }
                Copy-Item -LiteralPath (Join-Path $SourceDirectory $directory) -Destination $target -Recurse
            }
        }
        Update-Launchers $SourceDirectory $InstallDirectory
        Install-AppService $NewExecutable $password
        $newRegistration = Get-CimInstance Win32_Service -Filter "Name='$NewName'"
        $startMode = if ($Registration.StartMode -eq 'Auto') { 'Automatic' } else { $Registration.StartMode }
        $change = Invoke-CimMethod -InputObject $newRegistration -MethodName Change -Arguments @{ PathName=$commandLine; StartMode=$startMode }
        if ($change.ReturnValue -ne 0) { throw '原启动参数恢复失败。' }
        Copy-ServiceRuntimeSettings $OldName $NewName
        if ($wasRunning) {
            Start-AppService $NewName $NewExecutable $Agent
        } elseif ((Get-Service -Name $NewName).Status -ne 'Stopped') {
            throw '原服务处于停止状态，迁移不得隐式启动新服务。'
        }
        # 删除旧注册是提交点；此后清理失败只保留恢复副本，不回退已成功的新服务。
        if ($service -is [IDisposable]) { $service.Dispose() }
        Remove-AppService $OldName
        $committed = $true
    } catch {
        $migrationError = $_
        if ($stopped) {
            try {
                Remove-AppService $NewName
                if (-not $Agent) {
                    Assert-ListenerReleased $sourceExecutable (Join-Path $InstallDirectory 'data')
                }
                if (Test-Path -LiteralPath $NewExecutable) { Remove-Item -LiteralPath $NewExecutable }
                foreach ($file in $files) {
                    $target = Join-Path $InstallDirectory $file
                    if (Test-Path -LiteralPath $target) { Remove-Item -LiteralPath $target -Recurse }
                    $saved = Join-Path $backup $file
                    if (Test-Path -LiteralPath $saved) { Copy-Item -LiteralPath $saved -Destination $target -Recurse }
                }
                Set-ServiceStartMode $Registration $Registration.StartMode
                if ($wasRunning) { Start-AppService $OldName $OldExecutable $Agent }
                $restored = $true
            } catch { throw "命名迁移失败，原服务恢复也未完成；恢复材料位于 $backup。请保留配置和身份。" }
        } else {
            # 停服后的端口核验也可能失败，此时资源未动，只恢复原运行状态。
            if ($wasRunning -and (Get-Service -Name $OldName).Status -eq 'Stopped') { Start-AppService $OldName $OldExecutable $Agent }
            $restored = $true
        }
        throw [InvalidOperationException]::new('命名迁移未完成，原安装已恢复；请检查失败原因后重试。', $migrationError.Exception)
    } finally {
        $password.Dispose()
        if (($committed -or $restored) -and (Test-Path -LiteralPath $backup)) {
            # backup 由本次调用在明确安装目录内创建，只清理该次资源快照。
            if ([IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($backup)) -ne $InstallDirectory) { throw '恢复目录越界。' }
            try { Remove-Item -LiteralPath $backup -Recurse } catch { Write-Warning "服务状态已确认，恢复副本暂留：$backup" }
        }
    }
}
function Invoke-InitialAuditAccess([string]$ExecutablePath, [string]$ServiceStatus) {
    # 沿用原账户和安装目录，授权操作不隐式停止、启动服务或改写身份配置。
    if ($ServiceStatus -ne 'Stopped') { throw '请先选择“2 停止”并确认控制面停止，再执行首次审计授权。' }
    Write-Host '仅为固定 admin 授予 CAP_AUDIT_LOG 审计读取，不增加业务对象权限。入口只可使用一次，撤权后不能重授。'
    $confirmation = Read-Host '确认请输入 GRANT_AUDIT_LOG admin，其他输入取消'
    if ($confirmation -cne 'GRANT_AUDIT_LOG admin') { throw '已取消首次审计授权。' }
    $secret = Read-Host '现有 admin 密码（不会重置密码）' -AsSecureString
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
    try {
        $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        "$plain`n$confirmation" | & $ExecutablePath -bootstrap-audit-access
        if ($LASTEXITCODE -ne 0) { throw '首次授权未确认完成，请核对上方结果。配置与身份须保留；服务保持停止。' }
    } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer); $plain = $null; $secret.Dispose() }
}
$OutputEncoding = [Text.UTF8Encoding]::new($false)
[Console]::InputEncoding = [Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$root = [IO.Path]::GetFullPath($PSScriptRoot)
$isAgent = Test-Path -LiteralPath (Join-Path $root 'agent-config.json')
$canonicalName = if ($isAgent) { 'ldp_agent' } else { 'ldp_server' }
$legacyName = if ($isAgent) { 'OBDataOrchAgent' } else { 'OBDataOrch' }
$binary = "$canonicalName.exe"
$legacyBinary = if ($isAgent) { 'agent.exe' } else { 'control-plane.exe' }
if (-not $Action) {
    Write-Host '1 启动（首次自动安装）  2 停止  3 升级  4 查看状态'
    else { Write-Host '6 首次授权 admin 审计读取（需先停止控制面）' }
    $choice = Read-Host '选择操作，直接回车启动'
    $Action = switch ($choice) { '2' {'Stop'} '3' {'Upgrade'} '4' {'Status'} '6' {'AuditAccess'} default {'Start'} }
}
if ($Action -eq 'AuditAccess' -and $isAgent) { throw '首次审计授权仅适用于控制面，请使用控制面原安装目录的启动入口。' }
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw '请右键“启动.cmd”，选择“以管理员身份运行”；安装与服务操作需要本机管理员权限。'
}
$installation = Resolve-ServiceInstallation $canonicalName $legacyName $Action
$service = $installation.Service
$isLegacy = $installation.IsLegacy
$name = $installation.Name
$executable = Join-Path $root $(if ($isLegacy) { $legacyBinary } else { $binary })
if ($service) {
    $registration = Get-CimInstance Win32_Service -Filter "Name='$name'"
    if (-not (Test-ServiceExecutable $registration.PathName $executable)) {
        throw '已有服务安装在其他目录。请使用原安装目录的启动入口，不能创建第二份身份。'
    }
    $accountSID = [Security.Principal.WindowsIdentity]::GetCurrent().User
    if (-not (Test-ServiceAccount $registration.StartName $accountSID)) {
        throw '请使用原安装账户维护服务，不能更换身份保护账户。'
    }
}
function Stop-App {
    if ($service -and $service.Status -ne 'Stopped') {
        Stop-Service -Name $name
        (Get-Service $name).WaitForStatus('Stopped',[TimeSpan]::FromSeconds(60))
    }
    if (-not $isAgent) {
        $settingsPath = Join-Path $root 'data\settings.json'
        if (Test-Path -LiteralPath $settingsPath) {
            $settings = Get-Content -Raw -LiteralPath $settingsPath | ConvertFrom-Json
            $port = ([Uri]$settings.publicUrl).Port
            if (Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue) { throw '监听端口仍未关闭，已停止升级。' }
        }
    }
}
if ($Action -eq 'Status') { if ($service) { $service | Format-Table Name,Status } else { Write-Host '尚未安装，选择启动完成首次安装。' }; exit }
if ($Action -eq 'Stop') { Stop-App; Write-Host '服务已停止，配置与身份已保留。'; exit }
if ($Action -eq 'AuditAccess') {
    if (-not $service) { throw '控制面尚未安装，请先选择“1 启动”完成初始化，再正常停止服务。' }
    Invoke-InitialAuditAccess $executable ((Get-Service -Name $name).Status.ToString())
    exit
}
if ($Action -eq 'Upgrade') {
    if (-not $service) { throw '请先完成首次安装。' }
    $source = [IO.Path]::GetFullPath((Read-Host '输入新版安装包解压目录'))
    if ($source -eq $root -or $source.StartsWith($root + [IO.Path]::DirectorySeparatorChar,[StringComparison]::OrdinalIgnoreCase)) { throw '新版安装包须位于原安装目录之外。' }
    $newBinary = Join-Path $source $binary
    if (-not (Test-Path -LiteralPath $newBinary -PathType Leaf)) { throw '新版安装包缺少程序。' }
    & $newBinary -version
    if ($LASTEXITCODE -ne 0) { throw '新版程序校验失败。' }
    foreach ($launcher in @('启动.cmd','manage.ps1')) {
        if (-not (Test-Path -LiteralPath (Join-Path $source $launcher) -PathType Leaf)) { throw '新版安装包缺少启动入口，未停止原服务。' }
    }
    if (-not $isAgent) {
        foreach ($required in @('web\index.html','agents\windows-x86_64\ldp_agent.exe','agents\linux-x86_64\ldp_agent','agents\linux-aarch64\ldp_agent')) {
            if (-not (Test-Path -LiteralPath (Join-Path $source $required) -PathType Leaf)) { throw "新版安装包缺少 $required，未停止原服务。" }
        }
    }
    if ($isLegacy) {
        Invoke-ServiceNameMigration $source $root $name $canonicalName $executable (Join-Path $root $binary) $registration $isAgent
        Write-Host "命名迁移完成：$canonicalName。配置与身份已保留；Agent 请在原节点页面核对心跳。"
        exit
    }
    if ([IO.Path]::GetDirectoryName([IO.Path]::GetFullPath($executable)) -ne $root) { throw '程序目标越界。' }
    $wasRunning = $service.Status -eq 'Running'
    $backupName = '.ldp-upgrade-' + [guid]::NewGuid().ToString('N')
    $backup = Join-Path $root $backupName
    $stateDirectory = Join-Path $root 'data'
    $stateBackup = Join-Path $stateDirectory $backupName
    $upgradeHelper = Join-Path $backup ('helper' + [IO.Path]::GetExtension($binary))
    $resources = @($binary, '启动.cmd', 'manage.ps1')
    if ($isAgent) { $resources += @('agent-config.json') }
    else { $resources += @('web', 'agents') }
    $stopped = $replacing = $stateSaved = $committed = $restored = $false
    New-Item -ItemType Directory -Path $backup | Out-Null
    try {
        foreach ($resource in $resources) {
            $original = Join-Path $root $resource
            if (Test-Path -LiteralPath $original) { Copy-Item -LiteralPath $original -Destination $backup -Recurse }
        }
        Copy-Item -LiteralPath $newBinary -Destination $upgradeHelper
        if ((Get-FileHash -LiteralPath $newBinary).Hash -ne (Get-FileHash -LiteralPath $upgradeHelper).Hash) { throw '停服前无法校验新版程序副本。' }
        Stop-App
        $stopped = $true
        if (-not $isAgent) {
            & $upgradeHelper -upgrade-backup $backupName -data-dir $stateDirectory
            if ($LASTEXITCODE -ne 0) { throw '未能生成一致的控制面升级备份。' }
            $stateSaved = $true
        }
        $replacing = $true
        Remove-Item -LiteralPath $executable -Force
        Copy-Item -LiteralPath $upgradeHelper -Destination $executable
        if ((Get-FileHash -LiteralPath $upgradeHelper).Hash -ne (Get-FileHash -LiteralPath $executable).Hash) { throw '新版程序安装校验失败。' }
        if ($isAgent) {
            Initialize-Agent $executable 'Stopped'
        } else {
            foreach ($directory in @('web','agents')) {
                $destination = Join-Path $root $directory
                if (Test-Path -LiteralPath $destination) { Remove-Item -LiteralPath $destination -Recurse -Force }
                Copy-Item -LiteralPath (Join-Path $source $directory) -Destination $destination -Recurse
            }
        }
        Update-Launchers $source $root
        Start-AppService $name $executable $isAgent
        if ($stateSaved) {
            & $upgradeHelper -upgrade-commit $backupName -data-dir $stateDirectory
            if ($LASTEXITCODE -ne 0) { throw '无法结束控制面升级试启动。' }
        }
        $committed = $true
    } catch {
        $upgradeFailure = $_
        if (-not $isAgent -and (Test-Path -LiteralPath (Join-Path $stateBackup 'committed'))) { $committed = $true }
        if ($stopped -and -not $committed) {
            try {
                if ($replacing) {
                    Stop-App
                }
                # 即使备份命令在写标记后异常退出，也能识别本次已生成的快照。
                $pendingMarker = Join-Path $stateDirectory '.ldp-upgrade-pending'
                if (-not $isAgent -and (Test-Path -LiteralPath $pendingMarker) -and
                    (Get-Content -Raw -LiteralPath $pendingMarker) -eq $backupName) { $stateSaved = $true }
                if ($stateSaved) {
                    & $upgradeHelper -upgrade-restore $backupName -data-dir $stateDirectory
                    if ($LASTEXITCODE -ne 0) { throw '恢复数据库和日志失败。' }
                }
                if ($replacing) {
                    foreach ($resource in $resources) {
                        $destination = Join-Path $root $resource
                        if (Test-Path -LiteralPath $destination) { Remove-Item -LiteralPath $destination -Recurse -Force }
                        $original = Join-Path $backup $resource
                        if (Test-Path -LiteralPath $original) { Copy-Item -LiteralPath $original -Destination $destination -Recurse }
                    }
                }
                if ($wasRunning) { Start-AppService $name $executable $isAgent }
                $restored = $true
            } catch {
                throw "升级失败且恢复未完成，请保留 $backup 和 $stateBackup。$($_.Exception.Message)"
            }
        }
        throw $upgradeFailure
    } finally {
        if ($committed -or $restored -or -not $stopped) {
            foreach ($directory in @($backup, $stateBackup)) {
                if (Test-Path -LiteralPath $directory) {
                    try { Remove-Item -LiteralPath $directory -Recurse -Force }
                    catch { Write-Warning "升级备份仍保留在 $directory。" }
                }
            }
        }
    }
    $upgradeStarted = $true
}
if ($isAgent -and -not $upgradeStarted) {
    $agentServiceStatus = if ($service) { (Get-Service -Name $name).Status.ToString() } else { '' }
    Initialize-Agent $executable $agentServiceStatus
}
if (-not $service) {
    if (-not $isAgent) {
        if (-not (Test-Path -LiteralPath (Join-Path $root 'data\settings.json'))) {
            $address = Read-Host '控制面访问地址（例如 http://orch.example.internal:8080）'
            $secret = Read-Host '设置 admin 密码（至少 8 个字符）' -AsSecureString
            $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
            try {
                $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
                "$address`n$plain" | & $executable -initialize
                if ($LASTEXITCODE -ne 0) { throw '首次配置失败。' }
            } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer); $plain = $null; $secret.Dispose() }
        }
    }
    Write-Host '服务固定使用当前 Windows 账户，以保留加密身份。只在首次安装时需要其 Windows 密码（不是 PIN）。'
    $secret = Read-Host '当前 Windows 账户密码' -AsSecureString
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
    try {
        $plain = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        $plain | & $executable -install-service
        if ($LASTEXITCODE -ne 0) { throw '服务安装失败，请检查账户与系统权限。已有身份已保留。' }
    } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer); $plain=$null; $secret.Dispose() }
}
try {
    if (-not $upgradeStarted) { Start-AppService $name $executable $isAgent }
} catch {
    $serviceLogHint = if ($isAgent) { 'logs\ldp_agent.log' } else { 'logs\ldp_server.log' }
    throw [InvalidOperationException]::new("后台服务未成功启动，请检查 $serviceLogHint。", $_.Exception)
}
if (-not $isAgent) {
    $settings = Get-Content -Raw -LiteralPath (Join-Path $root 'data\settings.json') | ConvertFrom-Json
    Write-Host "已启动：$($settings.publicUrl)。"
} else { Write-Host 'Agent 服务已启动；请在节点页面确认在线状态。' }
