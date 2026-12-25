package task

import (
	"encoding/json"
	"strings"
	"time"

	"ldp/internal/directload"
	"ldp/internal/directloadfiles"
	"ldp/internal/importdomain"
	"ldp/internal/importfiles"
	"ldp/internal/precheckcontract"
)

func FreezeNormalImport(config importdomain.Config, manifest importfiles.Manifest, name, id string, now time.Time) (string, error) {
	title, err := importdomain.TaskName(name, config.Database, config.Format, id, now)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(NormalImportSnapshot{ConfigVersion: importdomain.ConfigVersion, TaskType: importdomain.TaskType, TaskName: title, Config: config, InputManifest: manifest})
	return string(raw), err
}

func FreezeDirectLoad(config directload.Config, manifest importfiles.Manifest, name string, run PrecheckRun) (string, error) {
	if !completeDirectLoadChecks(run.Results) || !directloadfiles.Valid(manifest, config) {
		return "", ErrPrecheckInvalid
	}
	raw, err := json.Marshal(DirectLoadSnapshot{ConfigVersion: directload.ConfigVersion, TaskType: directload.TaskType, TaskName: strings.TrimSpace(name), Config: config, InputManifest: manifest, DirectLoadConfigFingerprint: run.DirectLoadConfigFingerprint, PrecheckProof: DirectLoadPrecheckProof{ID: run.PrecheckID, DraftRevision: run.DraftRevision, ConfigFingerprint: run.ConfigFingerprint, Results: run.Results}})
	return string(raw), err
}

func completeDirectLoadChecks(results []PrecheckCheckResult) bool {
	checks := precheckcontract.DirectLoadChecks("DIRECT_LOAD_PREFLIGHT")
	if len(results) != len(checks) {
		return false
	}
	for i, check := range checks {
		if results[i].Check != check || results[i].Status != "PASSED" || !precheckcontract.ValidDirectLoadResult(check, results[i].Status, results[i].EvidenceCode) {
			return false
		}
	}
	return true
}
