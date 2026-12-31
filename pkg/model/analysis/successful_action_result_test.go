package analysis_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	cdc "github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestSuccessfulActionResult(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)
	capturer := createdObjectTreeCapturer{}

	// newEnvironment creates an environment in which an action
	// completes with a given exit code and logs. Logs need to be
	// sorted by name.
	type log struct {
		name     string
		contents string
	}
	newEnvironment := func(t *testing.T, exitCode int64, logs ...log) *MockSuccessfulActionResultEnvironmentForTesting {
		outputsPatcher := model_core.NewReferencePatcher[model_core.CreatedObjectTree]()
		var outputLogs []protorecord.Built[model_command_pb.LogView]
		for _, log := range logs {
			outputLog := (&model_command_pb.LogBuilder{}).SetName(log.name)
			contents, err := model_filesystem.CreateFileMerkleTree(
				ctx,
				bct.newFileCreationParameters(),
				cdc.NewBytesPeeker([]byte(log.contents)),
				model_filesystem.NewSimpleFileMerkleTreeCapturer[model_core.CreatedObjectTree](capturer),
			)
			require.NoError(t, err)
			if contents.Message.IsSet() {
				outputLog.SetContents(contents.Merge(outputsPatcher))
			}
			outputLogs = append(outputLogs, outputLog.Build())
		}

		e := NewMockSuccessfulActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().GetActionResultValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.ActionResult_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionResult_ValueBuilder {
				value := (&model_analysis_pb.ActionResult_ValueBuilder{}).SetExitCode(exitCode)
				if len(logs) > 0 {
					outputs := util.Must(
						model_core.NewDeterministicMessageObjectCreator[model_core.CreatedObjectTree, model_command_pb.OutputsView](
							object.SHA256V1ReferenceFormat,
							model_encoding.NewChainedDeterministicBinaryEncoder(nil),
						).CreateObject(model_core.NewPatchedMessage(
							(&model_command_pb.OutputsBuilder{}).
								SetLogs(protorecord.BuildRepeatedMessage(outputLogs...)).
								Build(),
							outputsPatcher,
						)),
					)
					value.SetOutputsReference(util.Must(patcher.CaptureAndAddDecodableReference(ctx, outputs, capturer)).Build())
				}
				return value
			}))
		return e
	}
	compute := func(e *MockSuccessfulActionResultEnvironmentForTesting) (model_analysis.PatchedSuccessfulActionResultValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeSuccessfulActionResultValue(
			ctx,
			model_core.NewSimpleMessage[model_core.CreatedObjectTree](model_analysis_pb.SuccessfulActionResult_KeyView{}),
			e,
		)
	}

	t.Run("Success", func(t *testing.T) {
		// There should be no need to obtain the parameters for
		// accessing the output of actions that succeed.
		value, err := compute(newEnvironment(t, 0, log{name: "stderr", contents: "warning: unused variable\n"}))
		require.NoError(t, err)
		require.True(t, value.Message.HasOutputsReference())
	})

	t.Run("MissingDependency", func(t *testing.T) {
		e := newEnvironment(t, 1)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any())
		e.EXPECT().GetFileAccessParametersObject(gomock.Any())
		_, err := compute(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	line := strings.Repeat("x", 99) + "\n"
	for name, testCase := range map[string]struct {
		logs          []log
		expectedError string
	}{
		"NoOutputs": {
			expectedError: "action completed with non-zero exit code 1",
		},
		"EmptyLogs": {
			logs: []log{
				{name: "stderr"},
				{name: "stdout", contents: "\n"},
			},
			expectedError: "action completed with non-zero exit code 1",
		},
		"BothLogs": {
			logs: []log{
				{name: "stderr", contents: "a.c:1: error: expected ';'\ncompilation terminated.\n"},
				{name: "stdout", contents: "Compiling a.c\n"},
			},
			expectedError: "action completed with non-zero exit code 1\n" +
				"stdout:\nCompiling a.c\n" +
				"stderr:\na.c:1: error: expected ';'\ncompilation terminated.",
		},
		"InvalidUTF8": {
			// Error messages are stored in Protobuf strings.
			logs:          []log{{name: "stderr", contents: "caf\xe9"}},
			expectedError: "action completed with non-zero exit code 1\nstderr:\ncaf?",
		},
		"ManyLines": {
			// Only complete lines at the end should be
			// returned if logs are large. This log is large
			// enough to consist of multiple chunks.
			logs: []log{{name: "stderr", contents: strings.Repeat(line, 20000) + "last\n"}},
			expectedError: "action completed with non-zero exit code 1\n" +
				"stderr:\n[truncated; log is 2000005 bytes in size]\n" + strings.Repeat(line, 10485) + "last",
		},
		"BothLarge": {
			// The limit should apply to both logs combined,
			// with standard error taking precedence.
			logs: []log{
				{name: "stderr", contents: strings.Repeat("y", 2000000)},
				{name: "stdout", contents: strings.Repeat("z", 2000000)},
			},
			expectedError: "action completed with non-zero exit code 1\n" +
				"stdout:\n[truncated; log is 2000000 bytes in size]\n\n" +
				"stderr:\n[truncated; log is 2000000 bytes in size]\n" + strings.Repeat("y", 1<<20),
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvironment(t, 1, testCase.logs...)
			e.EXPECT().GetDirectoryAccessParametersObject(
				eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
			).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				CommandOutputs: model_parser.LookupParsedObjectReader(
					bct.parsedObjectPoolIngester,
					model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, model_command_pb.OutputsView](),
				),
			}, true)
			e.EXPECT().GetFileAccessParametersObject(
				eqKey(&model_analysis_pb.FileAccessParameters_KeyBuilder{}),
			).Return(bct.newFileReader(), true)
			_, err := compute(e)
			require.EqualError(t, err, testCase.expectedError)
		})
	}
}
