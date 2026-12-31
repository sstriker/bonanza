package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/storage/object"
)

// maximumStdoutErrSizeBytes is the maximum size of the output of a failed
// action that is included in the error message. Like Bazel, use a limit
// of 1 MiB, which is the default of --experimental_ui_max_stdouterr_bytes.
//
// Unlike Bazel, the limit applies to standard output and standard error
// combined. Error messages are stored in the result of the build, which
// needs to fit in a single object.
//
// TODO: Add support for --experimental_ui_max_stdouterr_bytes.
const maximumStdoutErrSizeBytes = 1 << 20

// readLogTail returns the contents of a log in a form that can be made
// part of an error message. If the log is empty or was not captured, an
// empty string is returned.
//
// Unlike Bazel, which omits logs that are too large, return the last
// lines of the log. These tend to state why the action failed.
func readLogTail[TReference object.BasicReference](ctx context.Context, fileReader *model_filesystem.FileReader[TReference], log model_core.Message[model_command_pb.LogView, TReference], maximumSizeBytes int) (string, error) {
	contents, err := model_filesystem.NewFileContentsEntry(model_core.Nested(log, log.Message.GetContents()))
	if err != nil {
		return "", fmt.Errorf("invalid contents: %w", err)
	}
	sizeBytes := contents.GetEndBytes()
	data := make([]byte, min(sizeBytes, uint64(maximumSizeBytes)))
	offsetBytes := sizeBytes - uint64(len(data))
	if _, err := fileReader.FileReadAt(ctx, contents, data, offsetBytes); err != nil {
		return "", err
	}

	// Replace invalid sequences by a single byte, so that the
	// resulting string doesn't exceed the maximum size.
	tail := strings.TrimRight(strings.ToValidUTF8(string(data), "?"), "\n")
	if offsetBytes > 0 {
		// Omit the first line, as it is likely incomplete.
		if _, remainder, ok := strings.Cut(tail, "\n"); ok {
			tail = remainder
		}
		tail = fmt.Sprintf("[truncated; log is %d bytes in size]\n%s", sizeBytes, tail)
	}
	return tail, nil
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
		// Include the output of the action in the error message.
		// Only request the parameters for accessing it here, so
		// that successful actions don't depend on them.
		directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
		fileReader, gotFileReader := getFileReader(e)
		if !gotDirectoryReaders || !gotFileReader {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
		if err != nil {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d, but failed to obtain its outputs: %w", exitCode, err)
		}

		// Give precedence to standard error, as that is where
		// errors tend to be written.
		stderr, err := readLogTail(ctx, fileReader, model_command.GetLog(outputs, model_command.StderrLogName), maximumStdoutErrSizeBytes)
		if err != nil {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d, but failed to read its standard error: %w", exitCode, err)
		}
		stdout, err := readLogTail(ctx, fileReader, model_command.GetLog(outputs, model_command.StdoutLogName), max(maximumStdoutErrSizeBytes-len(stderr), 0))
		if err != nil {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d, but failed to read its standard output: %w", exitCode, err)
		}
		message := fmt.Sprintf("action completed with non-zero exit code %d", exitCode)
		if stdout != "" {
			message += "\nstdout:\n" + stdout
		}
		if stderr != "" {
			message += "\nstderr:\n" + stderr
		}
		return PatchedSuccessfulActionResultValue[TMetadata]{}, errors.New(message)
	}

	patchedOutputsReference := model_core.Patch(e, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.SuccessfulActionResult_ValueBuilder{}).SetOutputsReference(patchedOutputsReference.Message),
		patchedOutputsReference.Patcher,
	), nil
}

// SuccessfulActionResultEnvironmentForTesting is used to generate mocks
// for testing ComputeSuccessfulActionResultValue().
type SuccessfulActionResultEnvironmentForTesting SuccessfulActionResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
