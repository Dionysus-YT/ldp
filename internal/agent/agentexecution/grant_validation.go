package agentexecution

import (
	"bytes"
	"encoding/hex"
	"strings"

	"ldp/internal/agent/agentwire"
	"ldp/internal/directload"
	"ldp/internal/directloadfiles"
	"ldp/internal/executionargv"
	"ldp/internal/importdomain"
)

func validGrant(grant agentwire.ExecutionGrant) bool {
	// v11 有 79 个固定字段，按每个字段最多两个令牌保留受限容量。
	if grant.TaskID == "" || grant.ExecutionID == "" || grant.LeaseID == "" || grant.LeaseEpoch < 1 || len(grant.EnvelopeDigest) != 64 || len(grant.Argv) == 0 || len(grant.Argv) > 160 {
		return false
	}
	if grant.TaskType == importdomain.TaskType {
		return grant.DirectLoad == nil && grant.NormalImport != nil && grant.NormalImport.Manifest.Valid(grant.NormalImport.Config) && executionargv.ValidNormalImport(grant.Argv)
	}
	if grant.TaskType == directload.TaskType {
		if grant.NormalImport != nil || grant.DirectLoad == nil || len(grant.DirectLoad.DirectLoadConfigFingerprint) != 64 || strings.ToLower(grant.DirectLoad.DirectLoadConfigFingerprint) != grant.DirectLoad.DirectLoadConfigFingerprint || grant.DirectLoad.CompatibilityMode != "MYSQL" && grant.DirectLoad.CompatibilityMode != "ORACLE" {
			return false
		}
		if _, err := hex.DecodeString(grant.DirectLoad.DirectLoadConfigFingerprint); err != nil {
			return false
		}
		return directloadfiles.Valid(grant.DirectLoad.Manifest, grant.DirectLoad.Config) && executionargv.MatchesDirectLoad(grant.Argv, grant.DirectLoad.Config)
	}
	if grant.DirectLoad != nil || grant.NormalImport != nil || grant.TaskType != "OBDUMPER_EXPORT" {
		return false
	}
	_, ok := executionPathArguments(grant.Argv)
	return ok
}

// validExecutionSysSlot 复核冻结命令与短时 sys 槽位成对，防止额外材料或缺失材料进入进程。
func validExecutionSysSlot(argv []string, slot agentwire.DatabaseConnectionSlot) bool {
	required, userCount := false, 0
	for _, token := range argv {
		if token == "--add-extra-message" {
			if required {
				return false
			}
			required = true
		}
		if token == "--sys-user" {
			userCount++
		}
	}
	if !required {
		return userCount == 0 && len(slot.SysUsername) == 0 && len(slot.SysPassword) == 0
	}
	if userCount != 1 || len(slot.SysUsername) == 0 || len(slot.SysPassword) == 0 {
		return false
	}
	username := slot.SysUsername
	if boundary := bytes.IndexByte(username, '@'); boundary >= 0 {
		username = username[:boundary]
	}
	return bytes.Equal([]byte(executionSysUserArgument(argv)), username)
}

func executionSysUserArgument(argv []string) string {
	for index, token := range argv {
		if token == "--sys-user" && index+1 < len(argv) {
			return argv[index+1]
		}
	}
	return ""
}
