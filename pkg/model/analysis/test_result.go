package analysis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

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
	"bonanza.build/pkg/starlark/eval"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
)

var runEnvironmentInfoProviderIdentifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@builtins_core+//:exports.bzl%RunEnvironmentInfo"))

// encodeTest extracts the properties that are needed to execute a
// test from the provider instances returned by a test rule.
func (tc *targetContext[TReference, TMetadata]) encodeTest(
	thread *eval.Thread,
	providerInstances []*model_starlark.Struct[TReference, TMetadata],
	test model_starlark_pb.RuleTarget_TestView,
	patcher *model_core.ReferencePatcher[TMetadata],
) (protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView], error) {
	encodedTest := (&model_analysis_pb.ConfiguredTarget_Value_TestBuilder{}).
		SetSize(test.GetSize()).
		SetTimeout(test.GetTimeout())
	for _, providerInstance := range providerInstances {
		providerIdentifier, err := providerInstance.GetProviderIdentifier()
		if err != nil {
			return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, err
		}
		switch providerIdentifier {
		case defaultInfoProviderIdentifier:
			filesToRun, err := providerInstance.Attr(thread, "files_to_run")
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to obtain files to run of test: %w", err)
			}
			filesToRunStruct, ok := filesToRun.(*model_starlark.Struct[TReference, TMetadata])
			if !ok {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("files_to_run of DefaultInfo is not a struct")
			}
			encodedFilesToRun, executable, err := tc.newFilesToRunProviderFromStruct(thread, filesToRunStruct)
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to encode files to run of test: %w", err)
			}
			// Leave files_to_run unset if the test has no
			// executable, so that it can still be built.
			// TestResult reports the error.
			if executable == nil {
				encodedFilesToRun.Discard()
			} else {
				encodedTest.SetFilesToRun(encodedFilesToRun.Merge(patcher).Build())
			}
		case runEnvironmentInfoProviderIdentifier:
			environment, err := providerInstance.Attr(thread, "environment")
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to obtain environment of RunEnvironmentInfo: %w", err)
			}
			environmentDict, ok := environment.(eval.Dict)
			if !ok {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("environment of RunEnvironmentInfo is not a dict")
			}
			variables := map[string]string{}
			var errIter error
			for name, value := range environmentDict.Items(thread, &errIter) {
				nameStr, ok1, err1 := eval.AsString(thread, name)
				valueStr, ok2, err2 := eval.AsString(thread, value)
				if err := errors.Join(err1, err2); err != nil {
					return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, err
				}
				if !ok1 || !ok2 {
					return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("environment of RunEnvironmentInfo must map strings to strings")
				}
				variables[nameStr] = valueStr
			}
			if errIter != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errIter
			}
			encodedVariables := make([]protorecord.Built[model_command_pb.EnvironmentVariableView], 0, len(variables))
			for _, name := range slices.Sorted(maps.Keys(variables)) {
				encodedVariables = append(encodedVariables, (&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(model_command.NewPlainStringTemplate(variables[name])).
					Build())
			}
			encodedTest.SetEnvironment(protorecord.BuildRepeatedMessage(encodedVariables...))
		}
	}

	execGroups := tc.namedExecGroups.Message
	execGroupIndex, ok := sort.Find(
		execGroups.Len(),
		func(i int) int { return strings.Compare("test", execGroups.At(i).GetName()) },
	)
	if !ok {
		return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("test rule does not have a \"test\" execution group")
	}
	encodedTest.SetPlatformPkixPublicKey(tc.execGroups[execGroupIndex].platformPkixPublicKey)
	return encodedTest.Build(), nil
}

// getTestTimeoutSeconds returns the number of seconds a test may run,
// using the same values as Bazel's default for --test_timeout.
func getTestTimeoutSeconds(timeout model_starlark_pb.TestTimeout) int64 {
	switch timeout {
	case model_starlark_pb.TestTimeout_SHORT:
		return 60
	case model_starlark_pb.TestTimeout_MODERATE:
		return 300
	case model_starlark_pb.TestTimeout_LONG:
		return 900
	default:
		return 3600
	}
}

var (
	// Names of the directory in the input root in which a test may
	// write files, and the files and directories contained in it.
	testDirectoryComponent                  = path.MustNewComponent("_bonanza_test")
	testUndeclaredOutputsDirectoryComponent = path.MustNewComponent("outputs")
	testXMLOutputFileComponent              = path.MustNewComponent("test.xml")
)

// newInputRootPathStringTemplate creates a StringTemplate that expands
// to the absolute path of a file or directory in the input root.
func newInputRootPathStringTemplate(p path.ForwardPath) protorecord.Built[model_command_pb.StringTemplateView] {
	return (&model_command_pb.StringTemplateBuilder{}).
		SetParts(protorecord.BuildRepeatedMessage(
			(&model_command_pb.StringTemplate_PartBuilder{}).
				SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
				SetSuffix("/" + p.GetUNIXString()).
				Build(),
		)).
		Build()
}

// newTemporaryDirectoryStringTemplate creates a StringTemplate that
// expands to the absolute path of the temporary directory that the
// worker creates for each action.
func newTemporaryDirectoryStringTemplate() protorecord.Built[model_command_pb.StringTemplateView] {
	return (&model_command_pb.StringTemplateBuilder{}).
		SetParts(protorecord.BuildRepeatedMessage(
			(&model_command_pb.StringTemplate_PartBuilder{}).
				SetTemporaryDirectoryAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
				Build(),
		)).
		Build()
}

func (c *baseComputer[TReference, TMetadata]) ComputeTestResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.TestResult_KeyView, TReference], e TestResultEnvironment[TReference, TMetadata]) (PatchedTestResultValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryCreationParametersValue := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})

	// The key contains the configuration yielded by the test's
	// incoming edge transition, which TestSummary applies.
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

	// Create an input root containing the test's executable and
	// its runfiles. This also creates the main repository's
	// directory in the runfiles directory, from which the test is
	// executed.
	var rootDirectory model_filesystem.MergedDirectory[TReference]
	executablePathString, err := addFilesToRunToMergedDirectory(ctx, e, analysisReaders, directoryReaders.DirectoryEntries, filesToRun, &rootDirectory)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to add test executable to input root: %w", err)
	}
	executablePath, err := parseForwardPath(executablePathString, path.NewRelativeScopeWalker)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid path of test executable %#v: %w", executablePathString, err)
	}
	executableRunfilesPathString, err := model_starlark.FileGetRunfilesPath(model_core.Nested(filesToRun, filesToRun.Message.GetExecutable()))
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to get runfiles path of test executable: %w", err)
	}
	executableRunfilesPath, err := parseForwardPath(executableRunfilesPathString, path.NewRelativeScopeWalker)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid runfiles path of test executable %#v: %w", executableRunfilesPathString, err)
	}
	executablePathComponents := executablePath.ToList()
	if len(executablePathComponents) == 0 {
		return PatchedTestResultValue[TMetadata]{}, errors.New("test executable has an empty path")
	}
	executableName := executablePathComponents[len(executablePathComponents)-1]
	runfilesDirectoryName, ok := path.NewComponent(executableName.String() + ".runfiles")
	if !ok {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("invalid name of runfiles directory of test executable %#v", executablePathString)
	}
	runfilesDirectoryPath := path.NewForwardPath(executablePathComponents[:len(executablePathComponents)-1]...).Append(runfilesDirectoryName)
	workingDirectoryPath := runfilesDirectoryPath.Append(componentMainWorkspaceName)

	// Create a directory in which the test may write its
	// undeclared outputs. Temporary files are written to the
	// temporary directory that the worker creates for each
	// action, which resides outside the input root.
	rootDirectory.GetOrCreateDirectory(testDirectoryComponent).GetOrCreateDirectory(testUndeclaredOutputsDirectoryComponent)
	testDirectoryPath := path.NewForwardPath(testDirectoryComponent)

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
	// TODO: Set PATH, and support RunEnvironmentInfo's
	// inherited_environment and --test_env.
	// TODO: Return undeclared outputs and the XML output file.
	timeoutSeconds := getTestTimeoutSeconds(test.GetTimeout())
	testBinary := executableRunfilesPath.RelativeToReversible(path.NewForwardPath(componentMainWorkspaceName)).GetUNIXString()
	environment := map[string]protorecord.Built[model_command_pb.StringTemplateView]{}
	for variable := range test.GetEnvironment().Values() {
		environment[variable.GetName()] = protorecord.NewEmbedded(variable.GetValue(), noReferences)
	}
	for name, value := range map[string]string{
		"TEST_BINARY":    testBinary,
		"TEST_SIZE":      strings.ToLower(test.GetSize().String()),
		"TEST_TARGET":    key.Message.GetLabel(),
		"TEST_TIMEOUT":   strconv.FormatInt(timeoutSeconds, 10),
		"TEST_WORKSPACE": componentMainWorkspaceName.String(),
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
		environment[name] = newInputRootPathStringTemplate(inputRootPath)
	}
	// Let TEST_TMPDIR and HOME refer to the temporary directory
	// that the worker creates for each action. TMPDIR is not set,
	// as it is the runner's responsibility to set it for every
	// action, not just for tests (e.g., bb_runner's
	// setTmpdirEnvironmentVariable).
	for _, name := range []string{"HOME", "TEST_TMPDIR"} {
		environment[name] = newTemporaryDirectoryStringTemplate()
	}
	referenceFormat := c.referenceFormat
	environmentVariableList, err := convertTemplateDictToEnvironmentVariableList(ctx, environment, actionEncoders.Encoder, referenceFormat, e)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, err
	}
	command, err := buildCommand(
		ctx,
		actionEncoders.Encoder,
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
	createdCommand, err := model_core.MarshalAndEncodeDeterministic(
		command,
		referenceFormat,
		actionEncoders.Encoder,
	)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (protorecord.PayloadBuilder, error) {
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
	createdAction, err := model_core.MarshalAndEncodeDeterministic(action, referenceFormat, actionEncoders.Encoder)
	if err != nil {
		return PatchedTestResultValue[TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the test. Allow the action to time out, so that
	// tests that time out can be reported as such, as opposed to
	// causing evaluation to fail.
	//
	// Results of tests that failed or timed out are not written to
	// the evaluation cache, meaning that subsequent builds run them
	// again. Results of tests that passed are reused. This
	// corresponds to Bazel's --cache_test_results=auto.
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
			SetAllowTimeout(true).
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
			SetStatus(getTestStatus(actionResult.Message)).
			SetExitCode(actionResult.Message.GetExitCode()).
			SetOutputsReference(outputsReference.Message),
		outputsReference.Patcher,
	), nil
}

// getTestStatus returns the status of a test, given the result of the
// action that executed it.
func getTestStatus(actionResult model_analysis_pb.ActionResult_ValueView) model_analysis_pb.TestResult_Value_Status {
	if actionResult.GetTimedOut() {
		return model_analysis_pb.TestResult_Value_TIMEOUT
	}
	if actionResult.GetExitCode() != 0 {
		return model_analysis_pb.TestResult_Value_FAILED
	}
	return model_analysis_pb.TestResult_Value_PASSED
}
