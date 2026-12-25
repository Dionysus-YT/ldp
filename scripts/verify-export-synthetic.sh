#!/usr/bin/env sh
set -eu

# S0/S1 验证使用隔离夹具，不允许外部存储连通性探测。
LDP_ENABLE_AGENT_STORAGE_CONNECTIVITY_PROBE=false \
go test -count=1 \
  ./internal/server/exportdomain \
  ./internal/agent/agentexec \
  ./internal/agent/agentexecution \
  ./internal/agent/agentwire \
  ./internal/server/httpapi \
  ./internal/integration \
  ./internal/server/deployment

printf '%s\n' 'S0/S1 Export 合成验证通过：未使用真实网络、凭据、用户数据库或 OBDUMPER。'
