package analysis_test

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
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

	directoryEntriesReader := model_parser.LookupParsedObjectReader(
		bct.parsedObjectPoolIngester,
		model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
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

		// Whether the working directory is part of the input
		// root.
		workingDirectoryExists bool
	}

	// compute calls ComputeTestResultValue() against a test whose
	// executable is an output file having the provided label, and
	// returns the properties of the action that it requests to be
	// executed.
	compute := func(t *testing.T, targetLabel, executableLabel string, args []string, ruleEnvironment map[string]string, timeout model_starlark_pb.TestTimeout) (model_analysis_pb.TestResult_ValueView, executedTest, error) {
		var environmentVariables []protorecord.Built[model_command_pb.EnvironmentVariableView]
		for _, name := range slices.Sorted(maps.Keys(ruleEnvironment)) {
			environmentVariables = append(environmentVariables, (&model_command_pb.EnvironmentVariableBuilder{}).
				SetName(name).
				SetValue((&model_command_pb.StringTemplateBuilder{}).SetPrefix(ruleEnvironment[name]).Build()).
				Build())
		}

		executable := (&model_starlark_pb.FileBuilder{}).
			SetLabel(executableLabel).
			SetOwner((&model_starlark_pb.File_OwnerBuilder{}).
				SetTargetName("test").Build())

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
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).Return(bct.newDirectoryCreationParameters(), true)
		e.EXPECT().GetDirectoryCreationParametersValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.DirectoryCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.DirectoryCreationParameters_ValueBuilder {
			return &model_analysis_pb.DirectoryCreationParameters_ValueBuilder{}
		}))
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: directoryEntriesReader,
		}, true)
		e.EXPECT().GetFileCreationParametersValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.FileCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileCreationParameters_ValueBuilder {
			return &model_analysis_pb.FileCreationParameters_ValueBuilder{}
		}))
		e.EXPECT().GetConfiguredTargetValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.ConfiguredTarget_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ConfiguredTarget_ValueBuilder {
			return (&model_analysis_pb.ConfiguredTarget_ValueBuilder{}).
				SetTest((&model_analysis_pb.ConfiguredTarget_Value_TestBuilder{}).
					SetExecutable(executable.Build()).
					SetEnvironment(protorecord.BuildRepeatedMessage(environmentVariables...)).
					SetPlatformPkixPublicKey([]byte("test platform")).
					SetSize(model_starlark_pb.TestSize_SMALL).
					SetTimeout(timeout).
					SetArgs(protorecord.BuildRepeatedString(args...)).
					Build())
		}))
		// The executable is placed both at its own location and
		// in its runfiles directory.
		e.EXPECT().GetToolRootValue(eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ToolRoot_KeyBuilder {
			return (&model_analysis_pb.ToolRoot_KeyBuilder{}).
				SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel(targetLabel).Build())
		})).
			DoAndReturn(func(model_core.PatchedMessage[*model_analysis_pb.ToolRoot_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.ToolRoot_ValueView, model_core.CreatedObjectTree] {
				file := model_core.NewSimpleMessage[model_core.CreatedObjectTree](protorecord.ToView(executable.Build()))
				inputRootPath, err := model_starlark.FileGetInputRootPath(file, nil)
				require.NoError(t, err)
				runfilesPath, err := model_starlark.FileGetRunfilesPath(file)
				require.NoError(t, err)
				newExecutable := func(name string) []*model_filesystem_pb.DirectoryEntryBuilder {
					return newTestDirectory(&testLeaves{
						Files: []*testFileNode{{
							Name:       name,
							Properties: (&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(true),
						}},
					})
				}
				wrap := func(directoryPath path.ComponentPath, directory []*model_filesystem_pb.DirectoryEntryBuilder) []*model_filesystem_pb.DirectoryEntryBuilder {
					for _, component := range slices.Backward(directoryPath) {
						directory = singleChildDirectoryContents(component.String(), directory)
					}
					return directory
				}
				name := inputRootPath[len(inputRootPath)-1].String()
				runfilesDirectory := wrap(
					runfilesPath[:len(runfilesPath)-1],
					newExecutable(runfilesPath[len(runfilesPath)-1].String()),
				)
				rootDirectory := wrap(
					inputRootPath[:len(inputRootPath)-1],
					withDirectories(newExecutable(name), directoryNode(name+".runfiles", runfilesDirectory)),
				)
				return newBuilderView[model_analysis_pb.ToolRoot_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ToolRoot_ValueBuilder {
					return (&model_analysis_pb.ToolRoot_ValueBuilder{}).
						SetRootDirectory(protorecord.BuildAll[model_filesystem_pb.DirectoryEntryView](rootDirectory))
				})
			}).
			MaxTimes(1)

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

				directory, err := model_filesystem.DirectoryDereference(ctx, directoryEntriesReader, model_core.Nested(action, action.Message.GetInputRootReference()))
				require.NoError(t, err)
				test.workingDirectoryExists = true
				for _, name := range strings.Split(test.workingDirectory, "/") {
					node, directoryIndex, err := model_filesystem.DirectoryLookupNode(ctx, directoryEntriesReader, directory, path.MustNewComponent(name))
					require.NoError(t, err)
					if !node.IsSet() || node.Message.WhichKind() != model_filesystem_pb.DirectoryLeaf_Node_Directory_case {
						test.workingDirectoryExists = false
						break
					}
					directory, err = model_filesystem.DirectoryGetChild(ctx, directoryEntriesReader, directory, directoryIndex)
					require.NoError(t, err)
				}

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
			}).
			MaxTimes(1)

		value, err := bct.computer.ComputeTestResultValue(
			ctx,
			newBuilderView[model_analysis_pb.TestResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TestResult_KeyBuilder {
				return (&model_analysis_pb.TestResult_KeyBuilder{}).SetLabel(targetLabel)
			}),
			e,
		)
		if err != nil {
			return model_analysis_pb.TestResult_ValueView{}, executedTest{}, err
		}
		return model_core.Unpatch(e, model_core.BuildPatched(value)).Decay().Message, test, nil
	}

	t.Run("Command", func(t *testing.T) {
		value, test, err := compute(t, "@@main+//foo:test", "@@main+//foo:test", nil, map[string]string{"FROM_RULE": "value"}, model_starlark_pb.TestTimeout_MODERATE)
		require.NoError(t, err)

		// The exit code and whether the test timed out should
		// be propagated.
		require.Equal(t, int64(1), value.GetExitCode())
		require.True(t, value.GetTimedOut())

		require.Equal(t, model_analysis_pb.FailureDeclaration_TEST, test.failureDeclaration)
		require.Equal(t, []byte("test platform"), test.platformPkixPublicKey)

		// The test should be run from the directory of its
		// repository inside its runfiles directory.
		require.Equal(t, "bazel-out/none/bin/external/main+/foo/test.runfiles/main+", test.workingDirectory)
		require.True(t, test.workingDirectoryExists)
		require.Equal(t, []string{"./foo/test"}, test.arguments)
		require.Equal(t, map[string]string{
			"BAZEL_TEST":                  "1",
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

	t.Run("EnvironmentPrecedence", func(t *testing.T) {
		// The rule may override variables that merely have a
		// default value, but not ones that describe the test.
		defaults := []string{"HOME", "RUNFILES_DIR", "TEST_SRCDIR", "TEST_TMPDIR", "TZ"}
		fixed := []string{
			"BAZEL_TEST",
			"TEST_BINARY",
			"TEST_SIZE",
			"TEST_TARGET",
			"TEST_TIMEOUT",
			"TEST_UNDECLARED_OUTPUTS_DIR",
			"TEST_WORKSPACE",
			"XML_OUTPUT_FILE",
		}
		ruleEnvironment := map[string]string{}
		for _, name := range slices.Concat(defaults, fixed) {
			ruleEnvironment[name] = "/from/rule"
		}
		_, test, err := compute(t, "@@main+//foo:test", "@@main+//foo:test", nil, ruleEnvironment, model_starlark_pb.TestTimeout_MODERATE)
		require.NoError(t, err)
		require.Len(t, test.environment, len(ruleEnvironment))
		for _, name := range defaults {
			require.Equal(t, "/from/rule", test.environment[name], name)
		}
		for _, name := range fixed {
			require.NotEqual(t, "/from/rule", test.environment[name], name)
		}
	})

	t.Run("Arguments", func(t *testing.T) {
		// The arguments of the test should be passed to its
		// executable literally, without splitting them.
		_, test, err := compute(t, "@@main+//foo:test", "@@main+//foo:test", []string{"--flag", "a b", "", "$HOME"}, nil, model_starlark_pb.TestTimeout_MODERATE)
		require.NoError(t, err)
		require.Equal(t, []string{"./foo/test", "--flag", "a b", "", "$HOME"}, test.arguments)
	})

	t.Run("ExternalRepository", func(t *testing.T) {
		// Tests in external repositories should be run from the
		// directory of their own repository, and TEST_WORKSPACE
		// should be set accordingly. The directory of the main
		// repository doesn't need to exist.
		_, test, err := compute(t, "@@dep+//foo:test", "@@dep+//foo:test", nil, nil, model_starlark_pb.TestTimeout_MODERATE)
		require.NoError(t, err)
		require.Equal(t, "bazel-out/none/bin/external/dep+/foo/test.runfiles/dep+", test.workingDirectory)
		require.True(t, test.workingDirectoryExists)
		require.Equal(t, []string{"./foo/test"}, test.arguments)
		require.Equal(t, "foo/test", test.environment["TEST_BINARY"])
		require.Equal(t, "${INPUT_ROOT}/bazel-out/none/bin/external/dep+/foo/test.runfiles", test.environment["TEST_SRCDIR"])
		require.Equal(t, "dep+", test.environment["TEST_WORKSPACE"])
	})

	t.Run("ExecutableInOtherRepository", func(t *testing.T) {
		// The working directory would not exist if the
		// executable is part of another repository.
		_, _, err := compute(t, "@@main+//foo:test", "@@dep+//foo:test", nil, nil, model_starlark_pb.TestTimeout_MODERATE)
		require.EqualError(t, err, "executable \"@@dep+//foo:test\" of test \"@@main+//foo:test\" is not part of the same repository")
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
			_, test, err := compute(t, "@@main+//foo:test", "@@main+//foo:test", nil, nil, timeout)
			require.NoError(t, err)
			require.Equal(t, seconds, test.executionTimeoutSeconds, timeout.String())
			require.Equal(t, strconv.FormatInt(seconds, 10), test.environment["TEST_TIMEOUT"], timeout.String())
		}
	})
}
