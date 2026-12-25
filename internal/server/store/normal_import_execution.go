package store

import (
	"ldp/internal/executionargv"
	"ldp/internal/importdomain"
	"ldp/internal/importfiles"
)

func normalImportExecutionInput(kind, raw, tool, metadata, capability string, argv []string) (*importfiles.ExecutionInput, bool) {
	if kind != importdomain.TaskType || tool != importdomain.ToolVersion || metadata != importdomain.MetadataVersion || capability != importdomain.CapabilityVersion || !executionargv.ValidNormalImport(argv) {
		return nil, false
	}
	snapshot, ok := normalImportSnapshot(raw)
	if !ok {
		return nil, false
	}
	return &importfiles.ExecutionInput{Config: snapshot.Config, Manifest: snapshot.InputManifest}, true
}
