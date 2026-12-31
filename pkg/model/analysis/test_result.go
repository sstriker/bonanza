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
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryCreationParametersValue := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	rootModuleValue := e.GetRootModuleValue(&model_analysis_pb.RootModule_KeyBuilder{})

	// The key contains the configuration yielded by the test's
	// incoming edge transition. Callers are responsible for
	// applying it.
	configuredTarget := e.GetConfiguredTargetValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ConfiguredTarget_KeyBuilder {
			return (&model_analysis_pb.ConfiguredTarget_KeyBuilder{}).
				SetLabel(key.Message.GetLabel()).
				SetVariant(newTargetVariant(patcher, e, model_core.Patch(e, model_core.Nested(key, key.Message.GetConfigurationReference())).Merge(patcher), model_core.Message[[]model_starlark_pb.AppliedAspectView, TReference]{}).Build())
		}),
	)
	if !gotActionEncoders ||
		!gotAnalysisReaders ||
		!gotDirectoryCreationParameters ||
		!directoryCreationParametersValue.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersValue.IsSet() ||
		!rootModuleValue.IsSet() ||
		!configuredTarget.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	test := configuredTarget.Message.GetTest()
	if !test.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("target %#v is not a test", key.Message.GetLabel())
	}
	filesToRun := model_core.Nested(configuredTarget, test.GetFilesToRun())
	if !filesToRun.Message.IsSet() {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("test %#v did not provide an executable through DefaultInfo", key.Message.GetLabel())
	}

	// Like Bazel, the test is executed from the main repository's
	// directory in its runfiles directory. Unlike Bazel, runfiles
	// of the main repository are placed in a directory named after
	// the canonical name of the root module's repo, as opposed to
	// "_main".
	rootModuleName := rootModuleValue.Message.GetRootModuleName()
	rootModule, err := label.NewModule(rootModuleName)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid root module name %#v: %w", rootModuleName, err)
	}
	mainRepoComponent := rootModule.ToModuleInstance(nil).GetBareCanonicalRepo().ToComponent()

	// Create an input root containing the test's executable and
	// its runfiles.
	var rootDirectory model_filesystem.MergedDirectory[TReference]
	runfilesDirectoryComponentPath, err := addFilesToRunToMergedDirectory(ctx, e, analysisReaders, directoryReaders.DirectoryEntries, filesToRun, &rootDirectory)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to add test to input root: %w", err)
	}
	executableRunfilesPath, err := model_starlark.FileGetRunfilesPath(model_core.Nested(filesToRun, filesToRun.Message.GetExecutable()))
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to get runfiles path of test executable: %w", err)
	}
	runfilesDirectoryPath := runfilesDirectoryComponentPath.ToForwardPath()
	workingDirectoryPath := runfilesDirectoryPath.Append(mainRepoComponent)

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

	// Create the command, which executes the test directly. Like
	// Bazel, let the environment variables that Bazel sets for tests
	// take precedence over the ones provided by the rule. Paths are
	// absolute, as tests may pass them on to processes that run in
	// other directories. TEST_BINARY is relative to the working
	// directory.
	//
	// Unlike Bazel, the test is run directly instead of through
	// test-setup.sh, and JAVA_RUNFILES and PYTHON_RUNFILES are not
	// set: current rules_java and rules_python find their runfiles
	// through RUNFILES_DIR.
	//
	// Unlike Bazel, TEST_TARGET is the canonical label of the test,
	// even for tests in the main repository.
	//
	// TODO: Pass the arguments in the test's args attribute, and
	// support sharding (shard_count).
	// TODO: Set PATH, and support RunEnvironmentInfo's
	// inherited_environment and --test_env.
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
	testBinary := executableRunfilesPath.RelativeToReversible(path.ComponentPath{mainRepoComponent}).GetUNIXString()
	environment := map[string]protorecord.Built[model_command_pb.StringTemplateView]{}
	for variable := range test.GetEnvironment().Values() {
		environment[variable.GetName()] = protorecord.NewEmbedded(variable.GetValue(), func(int) *int { panic("string templates cannot contain references") })
	}
	for name, value := range map[string]string{
		"TEST_BINARY":    testBinary,
		"TEST_SIZE":      model_starlark.FormatTestSize(test.GetSize()),
		"TEST_TARGET":    key.Message.GetLabel(),
		"TEST_TIMEOUT":   strconv.FormatInt(timeoutSeconds, 10),
		"TEST_WORKSPACE": mainRepoComponent.String(),
		"TZ":             "UTC",
	} {
		environment[name] = model_command.NewPlainStringTemplate(value)
	}
	for name, inputRootPath := range map[string]path.ForwardPath{
		"RUNFILES_DIR":                runfilesDirectoryPath,
		"TEST_SRCDIR":                 runfilesDirectoryPath,
		"TEST_UNDECLARED_OUTPUTS_DIR": testDirectoryPath.Append(testUndeclaredOutputsDirectoryComponent),
		"XML_OUTPUT_FILE":             testDirectoryPath.Append(testXMLOutputFileComponent),
	} {
		environment[name] = (&model_command_pb.StringTemplateBuilder{}).
			SetParts(protorecord.BuildRepeatedMessage(
				(&model_command_pb.StringTemplate_PartBuilder{}).
					SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
					SetSuffix("/" + inputRootPath.GetUNIXString()).
					Build(),
			)).
			Build()
	}
	// Let TEST_TMPDIR and HOME refer to the temporary directory
	// that the worker creates for each action. TMPDIR is not set,
	// as it is the runner's responsibility to set it for every
	// action, not just for tests (e.g., bb_runner's
	// setTmpdirEnvironmentVariable).
	for _, name := range []string{"HOME", "TEST_TMPDIR"} {
		environment[name] = (&model_command_pb.StringTemplateBuilder{}).
			SetParts(protorecord.BuildRepeatedMessage(
				(&model_command_pb.StringTemplate_PartBuilder{}).
					SetTemporaryDirectoryAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
					Build(),
			)).
			Build()
	}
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
		newPlainArgumentList[TMetadata]("./"+testBinary),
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
	// TODO: Add support for --cache_test_results=no,
	// --runs_per_test and tests tagged "external", which require
	// rerunning tests that passed.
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
