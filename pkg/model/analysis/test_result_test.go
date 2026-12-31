package analysis_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// renderTestStringTemplate converts a StringTemplate to a string,
// replacing directives with placeholders.
func renderTestStringTemplate(t *testing.T, template model_command_pb.StringTemplateView) string {
	var sb strings.Builder
	sb.WriteString(template.GetPrefix())
	for part := range template.GetParts().Values() {
		switch part.WhichDirective() {
		case model_command_pb.StringTemplate_Part_InputRootAbsolutePath_case:
			sb.WriteString("${INPUT_ROOT}")
		case model_command_pb.StringTemplate_Part_TemporaryDirectoryAbsolutePath_case:
			sb.WriteString("${TEMPORARY_DIRECTORY}")
		default:
			t.Fatal("unknown directive")
		}
		sb.WriteString(part.GetSuffix())
	}
	return sb.String()
}

func TestComputeTestResultValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)
	actionEncoders := bct.newActionEncoders()

	commandReader := model_parser.LookupParsedObjectReader(
		bct.parsedObjectPoolIngester,
		model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, model_command_pb.CommandView](),
	)

	// executedTest contains the properties of the action that
	// TestResult requests to be executed.
	type executedTest struct {
		executionTimeoutSeconds int64
		failureDeclaration      model_analysis_pb.FailureDeclaration
		platformPkixPublicKey   []byte
		workingDirectory        string
		arguments               []string
		environment             map[string]string
	}

	// compute calls ComputeTestResultValue() against a test whose
	// executable is an output file named //foo:test in the root
	// module, and returns the properties of the action that it
	// requests to be executed.
	compute := func(t *testing.T, timeout model_starlark_pb.TestTimeout) (model_analysis_pb.TestResult_ValueView, executedTest, error) {
		e := NewMockTestResultEnvironmentForTesting(ctrl)
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).
			AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(func(entry model_core.MetadataEntry[model_core.CreatedObjectTree]) model_core.CreatedObjectTree {
				return entry.Metadata
			}).
			AnyTimes()
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(actionEncoders, true)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true)
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).Return(bct.newDirectoryCreationParameters(), true)
		e.EXPECT().GetDirectoryCreationParametersValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.DirectoryCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.DirectoryCreationParameters_ValueBuilder {
			return &model_analysis_pb.DirectoryCreationParameters_ValueBuilder{}
		}))
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true)
		e.EXPECT().GetFileCreationParametersValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.FileCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileCreationParameters_ValueBuilder {
			return &model_analysis_pb.FileCreationParameters_ValueBuilder{}
		}))
		e.EXPECT().GetRootModuleValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.RootModule_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RootModule_ValueBuilder {
			return (&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("main")
		}))
		e.EXPECT().GetConfiguredTargetValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.ConfiguredTarget_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredTarget_ValueBuilder {
			return (&model_analysis_pb.ConfiguredTarget_ValueBuilder{}).
				SetTest((&model_analysis_pb.ConfiguredTarget_Value_TestBuilder{}).
					SetFilesToRun((&model_analysis_pb.FilesToRunProviderBuilder{}).
						SetExecutable((&model_starlark_pb.FileBuilder{}).
							SetLabel("@@main+//foo:test").
							SetOwner((&model_starlark_pb.File_OwnerBuilder{}).
								SetTargetName("test").Build()).Build()).Build()).
					SetEnvironment(protorecord.BuildRepeatedMessage(
						(&model_command_pb.EnvironmentVariableBuilder{}).
							SetName("FROM_RULE").
							SetValue((&model_command_pb.StringTemplateBuilder{}).SetPrefix("value").Build()).
							Build(),
						// Variables set by Bazel take
						// precedence.
						(&model_command_pb.EnvironmentVariableBuilder{}).
							SetName("TEST_TARGET").
							SetValue((&model_command_pb.StringTemplateBuilder{}).SetPrefix("overridden").Build()).
							Build(),
					)).
					SetPlatformPkixPublicKey([]byte("test platform")).
					SetSize(model_starlark_pb.TestSize_SMALL).
					SetTimeout(timeout).
					Build())
		}))
		// The executable is placed both at its own location and
		// in its runfiles directory. Its contents are irrelevant.
		e.EXPECT().GetFileRootValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.FileRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileRoot_ValueBuilder {
			return &model_analysis_pb.FileRoot_ValueBuilder{}
		})).Times(2)

		var test executedTest
		e.EXPECT().GetActionResultValue(gomock.Any()).
			DoAndReturn(func(patchedKey model_core.PatchedMessage[*model_analysis_pb.ActionResult_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.ActionResult_ValueView, model_core.CreatedObjectTree] {
				key := model_core.Unpatch(e, model_core.BuildPatched(patchedKey)).Decay()
				executeRequest := key.Message.GetExecuteRequest()
				test.executionTimeoutSeconds = executeRequest.GetExecutionTimeout().GetSeconds()
				test.failureDeclaration = key.Message.GetFailureDeclaration()
				test.platformPkixPublicKey = executeRequest.GetPlatformPkixPublicKey()

				action, err := model_parser.Dereference(
					ctx,
					model_parser.LookupParsedObjectReader(
						bct.parsedObjectPoolIngester,
						model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, model_command_pb.ActionView](),
					),
					model_core.Nested(key, executeRequest.GetActionReference()),
				)
				require.NoError(t, err)
				command, err := model_parser.Dereference(ctx, commandReader, model_core.Nested(action, action.Message.GetCommandReference()))
				require.NoError(t, err)
				test.workingDirectory = command.Message.GetWorkingDirectory()

				arguments, err := spill.GetList(ctx, commandReader, command, model_command_pb.CommandView.GetArguments)
				require.NoError(t, err)
				var errIter error
				for argument := range btree.AllLeaves(
					ctx,
					model_parser.LookupParsedObjectReader(
						bct.parsedObjectPoolIngester,
						model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_command_pb.Command_ArgumentNodeView]](),
					),
					arguments,
					&errIter,
				) {
					test.arguments = append(test.arguments, renderTestStringTemplate(t, argument.Message))
				}
				require.NoError(t, errIter)

				environmentVariables, err := spill.GetList(ctx, commandReader, command, model_command_pb.CommandView.GetEnvironmentVariables)
				require.NoError(t, err)
				test.environment = map[string]string{}
				for environmentVariable := range btree.AllLeaves(
					ctx,
					model_parser.LookupParsedObjectReader(
						bct.parsedObjectPoolIngester,
						model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_command_pb.EnvironmentVariableListView]](),
					),
					environmentVariables,
					&errIter,
				) {
					test.environment[environmentVariable.Message.GetName()] = renderTestStringTemplate(t, environmentVariable.Message.GetValue())
				}
				require.NoError(t, errIter)

				return newBuilderView[model_analysis_pb.ActionResult_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionResult_ValueBuilder {
					return (&model_analysis_pb.ActionResult_ValueBuilder{}).
						SetExitCode(1).
						SetTimedOut(true)
				})
			})

		value, err := bct.computer.ComputeTestResultValue(
			ctx,
			newBuilderView[model_analysis_pb.TestResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TestResult_KeyBuilder {
				return (&model_analysis_pb.TestResult_KeyBuilder{}).SetLabel("@@main+//foo:test")
			}),
			e,
		)
		if err != nil {
			return model_analysis_pb.TestResult_ValueView{}, executedTest{}, err
		}
		return model_core.Unpatch(e, model_core.BuildPatched(value)).Decay().Message, test, nil
	}

	t.Run("Command", func(t *testing.T) {
		value, test, err := compute(t, model_starlark_pb.TestTimeout_MODERATE)
		require.NoError(t, err)

		// The exit code and whether the test timed out should
		// be propagated.
		require.Equal(t, int64(1), value.GetExitCode())
		require.True(t, value.GetTimedOut())

		require.Equal(t, model_analysis_pb.FailureDeclaration_TEST, test.failureDeclaration)
		require.Equal(t, []byte("test platform"), test.platformPkixPublicKey)

		// The test should be run from the directory of the main
		// repository inside its runfiles directory, which is
		// named after the root module's canonical repo name.
		require.Equal(t, "bazel-out/none/bin/external/main+/foo/test.runfiles/main+", test.workingDirectory)
		require.Equal(t, []string{"./foo/test"}, test.arguments)
		require.Equal(t, map[string]string{
			"FROM_RULE":                   "value",
			"HOME":                        "${TEMPORARY_DIRECTORY}",
			"RUNFILES_DIR":                "${INPUT_ROOT}/bazel-out/none/bin/external/main+/foo/test.runfiles",
			"TEST_BINARY":                 "foo/test",
			"TEST_SIZE":                   "small",
			"TEST_SRCDIR":                 "${INPUT_ROOT}/bazel-out/none/bin/external/main+/foo/test.runfiles",
			"TEST_TARGET":                 "@@main+//foo:test",
			"TEST_TIMEOUT":                "300",
			"TEST_TMPDIR":                 "${TEMPORARY_DIRECTORY}",
			"TEST_UNDECLARED_OUTPUTS_DIR": "${INPUT_ROOT}/_bonanza_test/outputs",
			"TEST_WORKSPACE":              "main+",
			"TZ":                          "UTC",
			"XML_OUTPUT_FILE":             "${INPUT_ROOT}/_bonanza_test/test.xml",
		}, test.environment)
	})

	t.Run("Timeouts", func(t *testing.T) {
		// Timeouts should use the same values as Bazel's
		// default value of --test_timeout.
		for timeout, seconds := range map[model_starlark_pb.TestTimeout]int64{
			model_starlark_pb.TestTimeout_SHORT:    60,
			model_starlark_pb.TestTimeout_MODERATE: 300,
			model_starlark_pb.TestTimeout_LONG:     900,
			model_starlark_pb.TestTimeout_ETERNAL:  3600,
		} {
			_, test, err := compute(t, timeout)
			require.NoError(t, err)
			require.Equal(t, seconds, test.executionTimeoutSeconds, timeout.String())
			require.Equal(t, strconv.FormatInt(seconds, 10), test.environment["TEST_TIMEOUT"], timeout.String())
		}
	})
}
