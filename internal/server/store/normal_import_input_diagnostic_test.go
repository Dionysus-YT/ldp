package store

import (
	"reflect"
	"testing"

	"ldp/internal/precheckcontract"
)

func Test普通导入文件阻断证据可回读且不能冒充通过(t *testing.T) {
	var results []PrecheckCheckResult
	for _, name := range precheckcontract.NormalImportChecks("NORMAL_IMPORT_PREFLIGHT") {
		item := PrecheckCheckResult{Check: name, Status: "UNKNOWN", EvidenceCode: precheckcontract.EvidenceBlockedByInputFiles}
		switch name {
		case "TOOL_ENVIRONMENT", "NODE_RESOURCE":
			item.Status, item.EvidenceCode = "PASSED", "SYNTHETIC_OK"
		case "INPUT_FILES":
			item.Status, item.EvidenceCode = "FAILED", precheckcontract.EvidenceImportInputIncomplete
		}
		results = append(results, item)
	}
	raw, passed, err := encodeAgentPrecheckResults(results)
	if err != nil || passed || !reflect.DeepEqual(decodePrecheckResults(raw), results) {
		t.Fatal("文件阻断证据未按原顺序安全回读")
	}
	for i, item := range results {
		if item.Status == "PASSED" {
			continue
		}
		results[i].Status = "PASSED"
		raw, _, err = encodeAgentPrecheckResults(results)
		if err != nil || decodePrecheckResults(raw) != nil {
			t.Fatal("接受了使用非通过证据的通过结果")
		}
		results[i] = item
	}
}
