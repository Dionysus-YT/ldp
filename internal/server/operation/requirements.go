// Package operation 集中定义三种任务的固定要求，未知类型不提供默认行为。
package operation

import (
	"errors"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/precheckcontract"
)

const Export = "OBDUMPER_EXPORT"

type Requirements struct {
	Kind                          string
	Input, Output, Evidence       string
	Checks                        []string
	Expert, Write, Admin, Confirm bool
}

func For(kind string, remote, expert bool) (Requirements, error) {
	r := Requirements{Kind: kind, Expert: expert}
	if remote && kind != Export {
		return Requirements{}, errors.New("unsupported storage")
	}
	switch kind {
	case Export:
		r.Input = "DATABASE_SELECTION"
		r.Output = "LOCAL_FILES"
		r.Evidence = "EXPORT_ARTIFACTS"
		r.Checks = precheckcontract.FixedChecks()
		if remote {
			r.Output = "OBJECT_STORAGE"
			r.Evidence = "REMOTE_TOOL_RESULT"
			r.Checks = precheckcontract.StorageOutputChecks()
		}
	case importdomain.TaskType:
		r.Input = "FILE_MANIFEST"
		r.Output = "DATABASE"
		r.Evidence = "IMPORT_PHASES"
		r.Checks = precheckcontract.NormalImportChecks("NORMAL_IMPORT_PREFLIGHT")
		r.Write = true
		r.Admin = expert
		r.Confirm = expert
	case directload.TaskType:
		r.Input = "SINGLE_TABLE_MANIFEST"
		r.Output = "DATABASE"
		r.Evidence = "DIRECT_LOAD_COMMIT"
		r.Checks = precheckcontract.DirectLoadChecks("DIRECT_LOAD_PREFLIGHT")
		r.Expert = true
		r.Write = true
		r.Admin = true
		r.Confirm = true
	default:
		return Requirements{}, errors.New("unknown task type")
	}
	return r, nil
}

// 生产环境是当前资源事实，提交和执行时单独复核，不使用旧环境授权。
func (r Requirements) RequiresAdministrator(environment string) bool {
	return r.Admin || r.Write && (environment == "PRODUCTION" || environment == "PROD")
}
