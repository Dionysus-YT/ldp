package agentexecution

import (
	"context"

	"ldp/internal/agent/agentlocalpreflight"
	"ldp/internal/agent/agentwire"
	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/outputpath"
)

// preparedInput 持有本次执行已验证的路径和复查动作，不保存凭据。
type preparedInput struct {
	paths       executionPaths
	localOutput string
	checkWrites func() error
}

func (w *Worker) prepareInput(ctx context.Context, grant agentwire.ExecutionGrant) (preparedInput, error) {
	isImport := grant.TaskType == importdomain.TaskType
	isDirect := grant.TaskType == directload.TaskType
	var executionPaths executionPaths
	var ok bool
	switch {
	case isImport:
		executionPaths, ok = w.normalImportPaths(ctx, grant)
	case isDirect:
		executionPaths, ok = w.directLoadPaths(ctx, grant)
	case grant.TaskType == "OBDUMPER_EXPORT":
		executionPaths, ok = executionPathsFromArgv(w.Runtime.TargetPlatform, grant.Argv)
	}
	if !ok {
		return preparedInput{}, ErrExecutionRejected
	}
	writePaths := []string{executionPaths.TmpPath}
	if !isImport && !isDirect {
		writePaths = append(writePaths, executionPaths.LogPath)
		if !executionPaths.StorageOutput {
			writePaths = append(writePaths, executionPaths.OutputPath)
		}
	}
	checkWriteDirectories := func() error {
		for _, path := range writePaths {
			if path != "" {
				if err := agentlocalpreflight.ValidateWriteDirectory(w.Runtime.TargetPlatform, path, w.Runtime.AllowedRoots); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := checkWriteDirectories(); err != nil {
		return preparedInput{}, err
	}
	var localOutputPath string
	if !isImport && !isDirect && !executionPaths.StorageOutput {
		localOutputPath, ok = outputpath.LocalFilesystemPath(w.Runtime.TargetPlatform, executionPaths.OutputPath)
		if !ok {
			return preparedInput{}, ErrExecutionRejected
		}
	}

	return preparedInput{paths: executionPaths, localOutput: localOutputPath, checkWrites: checkWriteDirectories}, nil
}
