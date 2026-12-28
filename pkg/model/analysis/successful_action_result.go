package analysis

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

const (
	// Limit on the size of logs of failed actions that are read.
	maximumFailedActionLogSizeBytes = 1 << 24
	// Limit on the part of these logs that becomes part of the error
	// message.
	maximumFailedActionLogTailSizeBytes = 1 << 13
)

// getLogTail returns the last lines of a log in a form that can be made
// part of an error message.
func getLogTail(data []byte) string {
	data = bytes.TrimRight(data, "\n")
	prefix := ""
	if len(data) > maximumFailedActionLogTailSizeBytes {
		data = data[len(data)-maximumFailedActionLogTailSizeBytes:]
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			// Don't return part of a line.
			data = data[i+1:]
		}
		prefix = "[...]\n"
	}
	tail, _ := bytesToValidString(data)
	return prefix + tail
}

func (baseComputer[TReference, TMetadata]) ComputeSuccessfulActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.SuccessfulActionResult_KeyView, TReference], e SuccessfulActionResultEnvironment[TReference, TMetadata]) (PatchedSuccessfulActionResultValue[TMetadata], error) {
	patchedExecuteRequest := model_core.Patch(e, model_core.Nested(key, key.Message.GetExecuteRequest()))
	actionResult := e.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(patchedExecuteRequest.Message).
				SetFailureDeclaration(model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR),
			patchedExecuteRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return PatchedSuccessfulActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	if exitCode := actionResult.Message.GetExitCode(); exitCode != 0 {
		// Include what the command printed, as that tends to be
		// needed to know what's wrong.
		directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
		fileReader, gotFileReader := getFileReader(e)
		if !gotDirectoryReaders || !gotFileReader {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
		if err != nil {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d, but failed to obtain its outputs: %w", exitCode, err)
		}
		var logs strings.Builder
		for _, name := range []string{model_command.StdoutLogName, model_command.StderrLogName} {
			data, err := model_command.MaybeReadLogByName(ctx, fileReader, outputs, name, maximumFailedActionLogSizeBytes)
			if err != nil {
				fmt.Fprintf(&logs, "\n%s is not available: %s", name, err)
			} else if tail := getLogTail(data); tail != "" {
				fmt.Fprintf(&logs, "\n%s:\n%s", name, tail)
			}
		}
		return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d%s", exitCode, logs.String())
	}

	patchedOutputsReference := model_core.Patch(e, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.SuccessfulActionResult_ValueBuilder{}).SetOutputsReference(patchedOutputsReference.Message),
		patchedOutputsReference.Patcher,
	), nil
}
