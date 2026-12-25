#!/usr/bin/env sh
set -eu

# 与 PowerShell 扫描保持参数边界一致，允许引号参数并排除 custom-placeholder 误报。
pattern='(mysql|obclient)[[:space:]]+(.*[^[:alnum:]_-])?-[pP][^[:space:]]+|BEGIN[[:space:]]+(RSA[[:space:]]+|EC[[:space:]]+|OPENSSH[[:space:]]+)?PRIVATE[[:space:]]+KEY|AKIA[0-9A-Z]{16}'
# 仅报告文件名，避免将命中内容写入临时文件或日志。只有 1 表示无匹配。
if git grep --untracked -IlE "$pattern" -- cmd contracts internal migrations web .github; then
  printf 'Potential secret material found:\n' >&2
  exit 1
else
  status=$?
  [ "$status" -eq 1 ] || exit "$status"
fi
printf 'Secret scan passed.\n'
