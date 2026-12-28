package analysis

import (
	"context"
	"fmt"
	"strconv"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

var (
	// Names of the directory in the input root in which a test may
	// write files, and the files and directories contained in it.
	testDirectoryComponent                  = path.MustNewComponent("_bonanza_test")
	testUndeclaredOutputsDirectoryComponent = path.MustNewComponent("outputs")
	testXMLOutputFileComponent              = path.MustNewComponent("test.xml")
)

func (c *baseComputer[TReference, TMetadata]) ComputeTestResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.TestResult_KeyView, TReference], e TestResultEnvironment[TReference, TMetadata]) (PatchedTestResultValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryCreationParametersValue := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})

	// The key contains the configuration yielded by the test's
	// incoming edge transition. Callers are responsible for
	// applying it.
	newTargetID := func(patcher *model_core.ReferencePatcher[TMetadata]) protorecord.Built[model_analysis_pb.TargetIdView] {
		return (&model_analysis_pb.TargetIdBuilder{}).
			SetLabel(key.Message.GetLabel()).
			SetVariant(newTargetVariant(patcher, e, model_core.Patch(e, model_core.Nested(key, key.Message.GetConfigurationReference())).Merge(patcher), model_core.Message[[]model_starlark_pb.AppliedAspectView, TReference]{}).Build()).
			Build()
	}
	configuredTarget := e.GetConfiguredTargetValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ConfiguredTarget_KeyBuilder {
			return (&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetTarget(newTargetID(patcher))
		}),
	)
	if !gotActionEncoders ||
		!gotDirectoryCreationParameters ||
		!directoryCreationParametersValue.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersValue.IsSet() ||
		!configuredTarget.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	test := configuredTarget.Message.GetTest()
	if !test.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("target %#v is not a test", key.Message.GetLabel())
	}
	executable := model_core.Nested(configuredTarget, test.GetExecutable())
	if !executable.Message.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("test %#v did not provide an executable through DefaultInfo", key.Message.GetLabel())
	}

	// Unlike Bazel, which executes all tests from the main
	// repository's directory in their runfiles directory, the test
	// is executed from the directory of the repository containing
	// the test. This prevents the root module from being treated
	// specially, meaning that a test behaves the same, regardless
	// of which module is the root module. Paths of the form
	// ../${repo}/${path}, such as the ones returned by
	// File.short_path, resolve to the same files from either
	// directory. As the executable of the test is stored in this
	// directory, it always exists.
	//
	// Also unlike Bazel, runfiles of the main repository are placed
	// in a directory named after its canonical name, as opposed to
	// "_main".
	testLabel, err := label.NewCanonicalLabel(key.Message.GetLabel())
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid test label %#v: %w", key.Message.GetLabel(), err)
	}
	testRepoComponent := testLabel.GetCanonicalRepo().ToComponent()

	executableRunfilesPath, err := model_starlark.FileGetRunfilesPath(executable)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to get runfiles path of test executable: %w", err)
	}
	if executableRunfilesPath[0] != testRepoComponent {
		// Bazel requires the executable to be created by the
		// test rule itself.
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("executable %#v of test %#v is not part of the same repository", executable.Message.GetLabel(), key.Message.GetLabel())
	}
	executablePath, err := model_starlark.FileGetInputRootPath(executable, nil)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to get path of test executable: %w", err)
	}
	runfilesDirectoryPath := append(
		executablePath[:len(executablePath)-1:len(executablePath)-1],
		path.MustNewComponent(executablePath[len(executablePath)-1].String()+model_starlark.RunfilesDirectorySuffix),
	).ToForwardPath()
	workingDirectoryPath := runfilesDirectoryPath.Append(testRepoComponent)

	// Create an input root containing the test's executable and
	// its runfiles.
	toolRoot := e.GetToolRootValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ToolRoot_KeyBuilder {
			return (&model_analysis_pb.ToolRoot_KeyBuilder{}).
				SetTarget(newTargetID(patcher))
		}),
	)
	if !toolRoot.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	var rootDirectory model_filesystem.MergedDirectory[TReference]
	rootDirectory.MergeDirectoryContents(model_core.Nested(toolRoot, toolRoot.Message.GetRootDirectory()))

	// Create a directory in which the test may write its
	// undeclared outputs. Temporary files are written to the
	// temporary directory that the worker creates for each
	// action, which resides outside the input root.
	rootDirectory.GetOrCreateDirectory(testDirectoryComponent).GetOrCreateDirectory(testUndeclaredOutputsDirectoryComponent)
	testDirectoryPath := path.ComponentPath{testDirectoryComponent}.ToForwardPath()

	createdRootDirectory, err := model_filesystem.CreateMergedDirectory(
		ctx,
		directoryReaders.DirectoryEntries,
		directoryCreationParameters,
		e,
		model_filesystem.MergeConflictPolicyError,
		&rootDirectory,
	)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, err
	}

	// Create the command, which executes the test directly. Paths
	// in environment variables are absolute, as tests may pass them
	// on to processes that run in other directories. TEST_BINARY is
	// relative to the working directory.
	//
	// Unlike Bazel, the test is run directly instead of through
	// test-setup.sh, and JAVA_RUNFILES and PYTHON_RUNFILES are not
	// set: current rules_java and rules_python find their runfiles
	// through RUNFILES_DIR.
	//
	// Unlike Bazel, TEST_TARGET is the canonical label of the test,
	// even for tests in the main repository.
	//
	// TODO: Support sharding (shard_count) and retrying flaky tests
	// (flaky).
	// TODO: Set PATH, USER and LOGNAME, and support
	// RunEnvironmentInfo's inherited_environment and --test_env.
	// TODO: Return undeclared outputs and the XML output file.
	//
	// The timeout uses the same values as Bazel's default value of
	// --test_timeout.
	var timeoutSeconds int64
	switch timeout := test.GetTimeout(); timeout {
	case model_starlark_pb.TestTimeout_SHORT:
		timeoutSeconds = 60
	case model_starlark_pb.TestTimeout_MODERATE:
		timeoutSeconds = 300
	case model_starlark_pb.TestTimeout_LONG:
		timeoutSeconds = 900
	case model_starlark_pb.TestTimeout_ETERNAL:
		timeoutSeconds = 3600
	default:
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid timeout %s", timeout)
	}
	testBinary := executableRunfilesPath.RelativeToReversible(path.ComponentPath{testRepoComponent}).GetUNIXString()
	newInputRootPathTemplate := func(inputRootPath path.ForwardPath) model_core.PatchedMessage[protorecord.Built[model_command_pb.StringTemplateView], TMetadata] {
		return model_core.NewSimplePatchedMessage[TMetadata]((&model_command_pb.StringTemplateBuilder{}).
			SetParts(protorecord.BuildRepeatedMessage(
				(&model_command_pb.StringTemplate_PartBuilder{}).
					SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
					SetSuffix("/" + inputRootPath.GetUNIXString()).
					Build(),
			)).
			Build())
	}
	newTemporaryDirectoryTemplate := func() model_core.PatchedMessage[protorecord.Built[model_command_pb.StringTemplateView], TMetadata] {
		return model_core.NewSimplePatchedMessage[TMetadata]((&model_command_pb.StringTemplateBuilder{}).
			SetParts(protorecord.BuildRepeatedMessage(
				(&model_command_pb.StringTemplate_PartBuilder{}).
					SetTemporaryDirectoryAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
					Build(),
			)).
			Build())
	}

	// Like Bazel, provide default values for the following
	// environment variables, which the rule may override.
	//
	// Let TEST_TMPDIR and HOME refer to the temporary directory
	// that the worker creates for each action. TMPDIR is not set,
	// as it is the runner's responsibility to set it for every
	// action, not just for tests (e.g., bb_runner's
	// setTmpdirEnvironmentVariable).
	environment := map[string]model_core.PatchedMessage[protorecord.Built[model_command_pb.StringTemplateView], TMetadata]{
		"HOME":         newTemporaryDirectoryTemplate(),
		"RUNFILES_DIR": newInputRootPathTemplate(runfilesDirectoryPath),
		"TEST_SRCDIR":  newInputRootPathTemplate(runfilesDirectoryPath),
		"TEST_TMPDIR":  newTemporaryDirectoryTemplate(),
		"TZ":           model_core.NewSimplePatchedMessage[TMetadata](model_command.NewPlainStringTemplate("UTC")),
	}
	setEnvironmentVariable := func(name string, value model_core.PatchedMessage[protorecord.Built[model_command_pb.StringTemplateView], TMetadata]) {
		if previousValue, ok := environment[name]; ok {
			previousValue.Discard()
		}
		environment[name] = value
	}
	for variable := range test.GetEnvironment().Values() {
		setEnvironmentVariable(variable.GetName(), model_core.Patch(e, model_core.Nested(configuredTarget, variable.GetValue())))
	}

	// Like Bazel, let the following environment variables take
	// precedence over the ones provided by the rule.
	for name, value := range map[string]string{
		"BAZEL_TEST":     "1",
		"TEST_BINARY":    testBinary,
		"TEST_SIZE":      model_starlark.FormatTestSize(test.GetSize()),
		"TEST_TARGET":    key.Message.GetLabel(),
		"TEST_TIMEOUT":   strconv.FormatInt(timeoutSeconds, 10),
		"TEST_WORKSPACE": testRepoComponent.String(),
	} {
		setEnvironmentVariable(name, model_core.NewSimplePatchedMessage[TMetadata](model_command.NewPlainStringTemplate(value)))
	}
	setEnvironmentVariable("TEST_UNDECLARED_OUTPUTS_DIR", newInputRootPathTemplate(testDirectoryPath.Append(testUndeclaredOutputsDirectoryComponent)))
	setEnvironmentVariable("XML_OUTPUT_FILE", newInputRootPathTemplate(testDirectoryPath.Append(testXMLOutputFileComponent)))

	referenceFormat := c.referenceFormat
	environmentVariableList, err := convertTemplateDictToEnvironmentVariableList(ctx, environment, &actionEncoders.Creators, referenceFormat, e)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, err
	}
	command, err := buildCommand(
		ctx,
		&actionEncoders.Creators,
		referenceFormat,
		e,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(workingDirectoryPath.GetUNIXString()),
		model_core.Nested(directoryCreationParametersValue, directoryCreationParametersValue.Message.GetDirectoryCreationParameters()),
		model_core.Nested(fileCreationParametersValue, fileCreationParametersValue.Message.GetFileCreationParameters()),
		// Prefix the path with "./", so that the
		// executable is not looked up through PATH if it
		// resides in the working directory.
		newPlainArgumentList[TMetadata](append([]string{"./" + testBinary}, test.GetArgs().ToSlice()...)...),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, err
	}
	createdCommand, err := actionEncoders.Creators.CommandCommand.CreateObject(model_core.BuildPatched(command))
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		commandReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdCommand, e)
		if err != nil {
			return nil, err
		}
		inputRootReference, err := createdRootDirectory.CaptureDirectoryReference(ctx, directoryCreationParameters, e)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(commandReference.Build()).
			SetInputRootReference(inputRootReference.Merge(patcher).Build()), nil
	})
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := actionEncoders.Creators.CommandAction.CreateObject(model_core.BuildPatched(action))
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the test. Declare the action to be a test, so that
	// tests that time out can be reported as such, as opposed to
	// causing evaluation to fail.
	//
	// TODO: Results of tests that failed or timed out are cached
	// like those of tests that passed. Add a way to rerun them,
	// similar to Bazel's --cache_test_results=auto.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdAction, e)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(test.GetPlatformPkixPublicKey()).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(timeoutSeconds).Build()).Build()).
			SetFailureDeclaration(model_analysis_pb.FailureDeclaration_TEST), nil
	})
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to create action result key: %w", err)
	}
	actionResult := e.GetActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Refer to the outputs of the action for the logs of the
	// test, as these are already stored by the action.
	outputsReference := model_core.Patch(e, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TestResult_ValueBuilder{}).
			SetExitCode(actionResult.Message.GetExitCode()).
			SetTimedOut(actionResult.Message.GetTimedOut()).
			SetOutputsReference(outputsReference.Message),
		outputsReference.Patcher,
	), nil
}

// TestResultEnvironmentForTesting is used to generate mocks for testing
// ComputeTestResultValue().
type TestResultEnvironmentForTesting TestResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
