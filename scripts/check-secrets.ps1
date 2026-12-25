$ErrorActionPreference = 'Stop'

# 密码选项必须从独立命令参数开始，避免将 custom-placeholder 等属性误判成 -p。
$pattern = '(mysql|obclient)\s+.*(?<![\w-])-[pP]\S+|BEGIN\s+(RSA\s+|EC\s+|OPENSSH\s+)?PRIVATE\s+KEY|AKIA[0-9A-Z]{16}'
$files = git -c core.quotePath=false ls-files --cached --others --exclude-standard -- cmd contracts internal migrations web .github
if ($LASTEXITCODE -ne 0) {
    throw "git ls-files failed with exit code $LASTEXITCODE"
}
$matches = foreach ($file in $files) {
    if (-not (Test-Path -LiteralPath $file -PathType Leaf)) {
        continue
    }
    Select-String -LiteralPath $file -Pattern $pattern
}
if ($matches) {
    $details = $matches | ForEach-Object { "{0}:{1}" -f $_.Path, $_.LineNumber }
    Write-Error "Potential secret material found:`n$($details -join "`n")"
}
Write-Output 'Secret scan passed.'
