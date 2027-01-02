package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

type createInitialConfigurationEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	valueEncodingEnvironment[TReference, TMetadata]
	labelResolverEnvironment[TReference]
	getExpectedTransitionOutputEnvironment[TReference, TMetadata]
}

// initialConfigurationBuildSetting contains all of the values that were
// provided for a single build setting. Depending on whether the build
// setting type is repeatable, either the last or all values are used to
// determine the build setting's definitive value.
type initialConfigurationBuildSetting[TReference any] struct {
	expectedOutput expectedTransitionOutput[TReference]
	values         []string
}

func (c *baseComputer[TReference, TMetadata]) createInitialConfiguration(
	ctx context.Context,
	e createInitialConfigurationEnvironment[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	thread *eval.Thread,
	rootPackage label.CanonicalPackage,
	configuration model_analysis_pb.CommandLineConfigurationView,
) (model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata], error) {
	valueEncodingOptionsFactory, err := c.newValueEncodingOptionsFactory(e)
	if err != nil {
		return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, err
	}

	// Walk over all provided build setting overrides and group all
	// values belonging to the same build setting together.
	var buildSettings []initialConfigurationBuildSetting[TReference]
	originalBuildSettingLabelIndices := map[string]int{}
	visibleBuildSettingLabelIndices := map[string]int{}
	missingDependencies := false
	for buildSettingOverride := range configuration.GetBuildSettingOverrides().Values() {
		index, ok := originalBuildSettingLabelIndices[buildSettingOverride.GetLabel()]
		if !ok {
			apparentBuildSettingLabel, err := rootPackage.AppendLabel(buildSettingOverride.GetLabel())
			if err != nil {
				return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("invalid build setting label %#v: %w", buildSettingOverride.GetLabel(), err)
			}
			canonicalBuildSettingLabel, err := label.Canonicalize(newLabelResolver(e), rootPackage.GetCanonicalRepo(), apparentBuildSettingLabel)
			if err != nil {
				if errors.Is(err, evaluation.ErrMissingDependency) {
					missingDependencies = true
					continue
				}
				return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("build setting %#v: %w", buildSettingOverride.GetLabel(), err)
			}
			expectedOutput, err := getExpectedTransitionOutput[TReference, TMetadata](e, rootPackage, canonicalBuildSettingLabel)
			if err != nil {
				if errors.Is(err, evaluation.ErrMissingDependency) {
					missingDependencies = true
					continue
				}
				return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("build setting %#v: %w", buildSettingOverride.GetLabel(), err)
			}
			if !expectedOutput.isFlag {
				return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("build setting with label %#v is not callable on the command line", expectedOutput.label)
			}
			index, ok = visibleBuildSettingLabelIndices[expectedOutput.label]
			if !ok {
				index = len(buildSettings)
				buildSettings = append(buildSettings, initialConfigurationBuildSetting[TReference]{
					expectedOutput: expectedOutput,
				})
				visibleBuildSettingLabelIndices[expectedOutput.label] = index
			}
			originalBuildSettingLabelIndices[buildSettingOverride.GetLabel()] = index
		}
		buildSettings[index].values = append(buildSettings[index].values, buildSettingOverride.GetValue())
	}
	if missingDependencies {
		return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Sort all build settings by label, as that's the order in
	// which applyTransition expects them to be to insert them into
	// the resulting configuration.
	slices.SortFunc(buildSettings, func(a, b initialConfigurationBuildSetting[TReference]) int {
		return strings.Compare(a.expectedOutput.label, b.expectedOutput.label)
	})

	labelResolver := newLabelResolver(e)
	buildSettingValuesToApply := make([]buildSettingValueToApply[TReference], 0, len(buildSettings))
	for _, buildSetting := range buildSettings {
		expectedOutput := &buildSetting.expectedOutput
		canonicalizedValue, err := expectedOutput.canonicalizer.CanonicalizeStringList(buildSetting.values, labelResolver)
		if err != nil {
			return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("invalid values for build setting label %#v: %w", expectedOutput.label, err)
		}
		buildSettingValuesToApply = append(buildSettingValuesToApply, buildSettingValueToApply[TReference]{
			label:              expectedOutput.label,
			canonicalizedValue: canonicalizedValue,
			defaultValue:       expectedOutput.defaultValue,
		})
	}

	return c.applyTransition(
		ctx,
		thread,
		e,
		analysisEncoders,
		model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
		buildSettingValuesToApply,
		/* keepExistingOverride = */ nil,
		valueEncodingOptionsFactory.newValueEncodingOptions(ctx, nil),
	)
}

var (
	commandLineOptionDefineLabel                                         = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:define"))
	commandLineOptionExperimentalExcludeDefinesFromExecConfigLabel       = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:experimental_exclude_defines_from_exec_config"))
	commandLineOptionExperimentalExecConfigLabel                         = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:experimental_exec_config"))
	commandLineOptionExperimentalPropagateCustomFlagLabel                = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:experimental_propagate_custom_flag"))
	commandLineOptionIncompatibleExcludeStarlarkFlagsFromExecConfigLabel = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:incompatible_exclude_starlark_flags_from_exec_config"))
)

func (c *baseComputer[TReference, TMetadata]) ComputeExecTransitionValue(ctx context.Context, key model_core.Message[model_analysis_pb.ExecTransition_KeyView, TReference], e ExecTransitionEnvironment[TReference, TMetadata]) (PatchedExecTransitionValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)
	fileReader, gotFileReader := getFileReader(e)
	valueEncodingOptionsFactory, valueEncodingOptionsFactoryErr := c.newValueEncodingOptionsFactory(e)
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	rootModuleValue := e.GetRootModuleValue(&model_analysis_pb.RootModule_KeyBuilder{})
	if !allBuiltinsModulesNames.IsSet() || !rootModuleValue.IsSet() || !gotAnalysisEncoders || !gotStarlarkValueEncoders || !gotFileReader {
		return PatchedExecTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	if valueEncodingOptionsFactoryErr != nil {
		return PatchedExecTransitionValue[TMetadata]{}, valueEncodingOptionsFactoryErr
	}
	analysisReaders := &analysisEncoders.Readers
	valueReaders := &starlarkValueEncoders.Readers

	rootModuleName, err := label.NewModule(rootModuleValue.Message.GetRootModuleName())
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("invalid root module name: %w", err)
	}
	rootPackage := rootModuleName.ToModuleInstance(nil).GetBareCanonicalRepo().GetRootPackage()

	// Determine the new target platform.
	apparentTargetPlatform, err := label.NewApparentLabel(key.Message.GetPlatformLabel())
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("invalid target platform: %w", err)
	}
	canonicalTargetPlatform, err := label.Canonicalize(
		newLabelResolver(e),
		rootPackage.GetCanonicalRepo(),
		apparentTargetPlatform,
	)
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("failed to resolve target platform %#v: %w", apparentTargetPlatform.String(), err)
	}

	// Determine which build settings retain their value in the
	// exec configuration. Missing dependencies are reported after
	// invoking the exec transition, so that they are all discovered
	// at once.
	inputConfigurationReference := model_core.Nested(key, key.Message.GetInputConfigurationReference())
	missingDependencies := false
	propagatingBuildSettings, err := c.getExecPropagatingBuildSettings(ctx, e, analysisReaders, valueReaders, rootPackage, inputConfigurationReference)
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedExecTransitionValue[TMetadata]{}, err
		}
		missingDependencies = true
	}

	// Obtain the identifier of the Starlark transition that is used
	// for exec transitions.
	execConfigValue, err := c.getBuildSettingValue(
		ctx,
		e,
		analysisReaders,
		rootPackage,
		commandLineOptionExperimentalExecConfigLabel,
		inputConfigurationReference,
	)
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, err
	}
	execConfigStr, ok, err := getStringValue(ctx, fileReader, execConfigValue)
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("value of build setting %s: %w", commandLineOptionExperimentalExecConfigLabel.String(), err)
	}
	if !ok {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("value of build setting %s is not a string", commandLineOptionExperimentalExecConfigLabel.String())
	}

	// Invoke the exec transition.
	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, err
	}
	configurations, err := c.performUserDefinedTransition(
		ctx,
		e,
		analysisReaders,
		thread,
		model_core.NewSimpleMessage[TReference](protorecord.ToView((&model_starlark_pb.Transition_UserDefinedBuilder{}).SetIdentifier(execConfigStr).Build())),
		inputConfigurationReference,
		stubbedTransitionAttr{},
	)
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, err
	}
	if missingDependencies {
		return PatchedExecTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	if l := len(configurations); l != 1 {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("exec transition yielded %d configurations, while exactly 1 was expected", l)
	}

	// Inject --platforms into build setting values, as the exec
	// transition does not set it for us.
	buildSettingValuesToApply, ok := insertBuildSettingValueToApply(
		configurations[0].buildSettingValuesToApply,
		buildSettingValueToApply[TReference]{
			label: commandLineOptionPlatformsLabel.String(),
			canonicalizedValue: eval.NewList([]eval.Value{
				model_starlark.NewLabel[TReference, TMetadata](canonicalTargetPlatform.AsResolved()),
			}),
			// TODO: This is not correct, but likely not harmful.
			defaultValue: model_core.NewSimpleMessage[TReference](model_starlark_pb.ValueView{}),
		},
	)
	if !ok {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("exec transition is overriding build setting %#v, which is not expected", commandLineOptionPlatformsLabel.String())
	}

	// Inject any --define options that need to be retained. Also do
	// this if there are none, so that exec transitions that set
	// --define always fail.
	buildSettingValuesToApply, ok = insertBuildSettingValueToApply(
		buildSettingValuesToApply,
		buildSettingValueToApply[TReference]{
			label:              commandLineOptionDefineLabel.String(),
			canonicalizedValue: propagatingBuildSettings.defines,
			defaultValue: model_core.NewSimpleMessage[TReference](protorecord.ToView(
				(&model_starlark_pb.ValueBuilder{}).
					SetDict((&model_starlark_pb.DictBuilder{}).Build()).Build(),
			)),
		},
	)
	if !ok {
		return PatchedExecTransitionValue[TMetadata]{}, fmt.Errorf("exec transition is overriding build setting %#v, which is not expected", commandLineOptionDefineLabel.String())
	}

	// Create new configuration to include any build settings
	// yielded by the exec transition. All other build settings are
	// reset to their default values, except for ones that propagate
	// into the exec configuration.
	outputConfigurationReference, err := c.applyTransition(
		ctx,
		thread,
		e,
		analysisEncoders,
		inputConfigurationReference,
		buildSettingValuesToApply,
		func(label string) bool {
			_, ok := propagatingBuildSettings.labels[label]
			return ok
		},
		valueEncodingOptionsFactory.newValueEncodingOptions(ctx, nil),
	)
	if err != nil {
		return PatchedExecTransitionValue[TMetadata]{}, err
	}

	return model_core.NewPatchedMessage(
		(&model_analysis_pb.ExecTransition_ValueBuilder{}).SetOutputConfigurationReference(outputConfigurationReference.Message.Build()),
		outputConfigurationReference.Patcher,
	), nil
}

// execPropagationOptions contains the values of the command line options
// that control which build settings retain their value when
// transitioning to an exec configuration.
type execPropagationOptions struct {
	// Whether build settings that don't have a scope are reset,
	// unless they are matched by customFlags. This corresponds to
	// --incompatible_exclude_starlark_flags_from_exec_config.
	excludeStarlarkFlags bool

	// Whether --define options are removed, unless their name is
	// contained in customDefines. This corresponds to
	// --experimental_exclude_defines_from_exec_config.
	excludeDefines bool

	// The build settings listed in
	// --experimental_propagate_custom_flag, either by label or as a
	// recursive target pattern ("//pkg/...").
	customFlags []label.CanonicalTargetPattern

	// The names of the --define options listed in
	// --experimental_propagate_custom_flag.
	customDefines []string
}

// newExecPropagationOptions creates an execPropagationOptions from the
// values of the command line options. Labels are resolved relative to the
// root package of the root module, like for any other command line
// option.
func newExecPropagationOptions(excludeStarlarkFlags, excludeDefines bool, customFlags []string, rootPackage label.CanonicalPackage, labelResolver label.Resolver) (*execPropagationOptions, error) {
	options := execPropagationOptions{
		excludeStarlarkFlags: excludeStarlarkFlags,
		excludeDefines:       excludeDefines,
	}
	missingDependencies := false
	for _, customFlag := range customFlags {
		if !strings.HasPrefix(customFlag, "//") && !strings.HasPrefix(customFlag, "@") {
			options.customDefines = append(options.customDefines, customFlag)
			continue
		}
		apparentPattern, err := rootPackage.AppendTargetPattern(customFlag)
		if err != nil {
			return nil, fmt.Errorf("invalid custom flag %#v: %w", customFlag, err)
		}
		canonicalPattern, err := label.Canonicalize(labelResolver, rootPackage.GetCanonicalRepo(), apparentPattern)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("invalid custom flag %#v: %w", customFlag, err)
		}
		// Unlike Bazel, reject other target patterns, such as
		// "//pkg:all". Bazel treats these as labels, which
		// normally don't match any build setting.
		if _, ok := canonicalPattern.AsCanonicalLabel(); !ok {
			if _, _, ok := canonicalPattern.AsRecursiveTargetPattern(); !ok {
				return nil, fmt.Errorf("custom flag %#v is neither a label, nor a recursive target pattern", customFlag)
			}
		}
		options.customFlags = append(options.customFlags, canonicalPattern)
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return &options, nil
}

// getExecPropagationOptions obtains the command line options that
// control which build settings retain their value when transitioning to
// an exec configuration.
func (c *baseComputer[TReference, TMetadata]) getExecPropagationOptions(
	ctx context.Context,
	e ExecTransitionEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	valueReaders *model_starlark.ValueReaders[TReference],
	rootPackage label.CanonicalPackage,
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) (*execPropagationOptions, error) {
	excludeStarlarkFlagsValue, errExcludeStarlarkFlags := c.getBuildSettingValue(ctx, e, analysisReaders, rootPackage, commandLineOptionIncompatibleExcludeStarlarkFlagsFromExecConfigLabel, configurationReference)
	excludeDefinesValue, errExcludeDefines := c.getBuildSettingValue(ctx, e, analysisReaders, rootPackage, commandLineOptionExperimentalExcludeDefinesFromExecConfigLabel, configurationReference)
	customFlagsValue, errCustomFlags := c.getBuildSettingValue(ctx, e, analysisReaders, rootPackage, commandLineOptionExperimentalPropagateCustomFlagLabel, configurationReference)
	if err := errors.Join(errExcludeStarlarkFlags, errExcludeDefines, errCustomFlags); err != nil {
		return nil, err
	}

	if excludeStarlarkFlagsValue.Message.WhichKind() != model_starlark_pb.Value_Bool_case {
		return nil, fmt.Errorf("value of build setting %s is not a bool", commandLineOptionIncompatibleExcludeStarlarkFlagsFromExecConfigLabel.String())
	}
	if excludeDefinesValue.Message.WhichKind() != model_starlark_pb.Value_Bool_case {
		return nil, fmt.Errorf("value of build setting %s is not a bool", commandLineOptionExperimentalExcludeDefinesFromExecConfigLabel.String())
	}
	customFlags, err := getStringListValue(ctx, valueReaders, customFlagsValue)
	if err != nil {
		return nil, fmt.Errorf("value of build setting %s: %w", commandLineOptionExperimentalPropagateCustomFlagLabel.String(), err)
	}
	options, err := newExecPropagationOptions(excludeStarlarkFlagsValue.Message.GetBool(), excludeDefinesValue.Message.GetBool(), customFlags, rootPackage, newLabelResolver(e))
	if err != nil {
		return nil, fmt.Errorf("value of build setting %s: %w", commandLineOptionExperimentalPropagateCustomFlagLabel.String(), err)
	}
	return options, nil
}

// shouldPropagateBuildSetting returns whether a build setting retains
// its value when transitioning to an exec configuration.
//
// TODO: Build settings declared with scope = "target" should be set to
// the value of "on_leave_scope" if provided, as opposed to being reset
// to their default value.
//
// TODO: Add support for scope = "exec:--<label>". It also applies to
// build settings that are not set in the input configuration.
func (o *execPropagationOptions) shouldPropagateBuildSetting(buildSettingLabel label.CanonicalLabel, scope model_starlark_pb.BuildSettingScopeView) (bool, error) {
	if !scope.IsSet() {
		return !o.excludeStarlarkFlags || slices.ContainsFunc(
			o.customFlags,
			func(pattern label.CanonicalTargetPattern) bool {
				if l, ok := pattern.AsCanonicalLabel(); ok {
					return buildSettingLabel == l
				}
				// Unlike Bazel, "//foo/..." does not
				// match "//foobar". Bazel merely tests
				// whether the label starts with "//foo".
				basePackage, _, ok := pattern.AsRecursiveTargetPattern()
				return ok && buildSettingLabel.GetCanonicalPackage().IsAtOrBelow(basePackage)
			},
		), nil
	}
	switch scope.WhichKind() {
	case model_starlark_pb.BuildSettingScope_Universal_case, model_starlark_pb.BuildSettingScope_Project_case:
		return true, nil
	case model_starlark_pb.BuildSettingScope_Target_case, model_starlark_pb.BuildSettingScope_Exec_case:
		return false, nil
	default:
		return false, errors.New("unknown build setting scope")
	}
}

// shouldPropagateDefine returns whether the --define option with a given
// name is retained when transitioning to an exec configuration.
func (o *execPropagationOptions) shouldPropagateDefine(name string) bool {
	return !o.excludeDefines || slices.Contains(o.customDefines, name)
}

// getPropagatingDefines returns the entries in the value of --define that
// are retained when transitioning to an exec configuration.
func getPropagatingDefines[TReference object.BasicReference](ctx context.Context, options *execPropagationOptions, valueReaders *model_starlark.ValueReaders[TReference], value model_core.Message[model_starlark_pb.ValueView, TReference]) (eval.Dict, error) {
	dict := value.Message.GetDict()
	if !dict.IsSet() {
		return nil, errors.New("value is not a dict")
	}
	defines := eval.NewDict()
	var errIter error
	for nameValue, definitionValue := range model_starlark.AllDictLeafEntries(
		ctx,
		valueReaders.DictView,
		model_core.Nested(value, dict),
		&errIter,
	) {
		name, ok, err := model_starlark.GetString(ctx, valueReaders.FileReader, nameValue, maximumLargeStringSizeBytes)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("dict contains a key that is not a string")
		}
		if !options.shouldPropagateDefine(name) {
			continue
		}
		definition, ok, err := model_starlark.GetString(ctx, valueReaders.FileReader, definitionValue, maximumLargeStringSizeBytes)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("dict value for key %#v is not a string", name)
		}
		if err := defines.SetKey(nil, eval.String(name), eval.String(definition)); err != nil {
			return nil, err
		}
	}
	if errIter != nil {
		return nil, errIter
	}
	return defines, nil
}

// execPropagatingBuildSettings contains the build settings in a
// configuration whose values need to be retained when transitioning to
// an exec configuration.
type execPropagatingBuildSettings struct {
	// Labels of build settings whose value is retained as is.
	labels map[string]struct{}

	// Values of --define that are retained. These are stored
	// separately, as only some of them may need to be retained.
	defines eval.Dict
}

// getExecPropagatingBuildSettings determines which build settings in a
// configuration need to have their values retained when transitioning to
// an exec configuration.
func (c *baseComputer[TReference, TMetadata]) getExecPropagatingBuildSettings(
	ctx context.Context,
	e ExecTransitionEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	valueReaders *model_starlark.ValueReaders[TReference],
	rootPackage label.CanonicalPackage,
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) (*execPropagatingBuildSettings, error) {
	missingDependencies := false
	options, err := c.getExecPropagationOptions(ctx, e, analysisReaders, valueReaders, rootPackage, configurationReference)
	if err != nil {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return nil, err
		}
		missingDependencies = true
	}

	propagatingBuildSettings := execPropagatingBuildSettings{
		labels:  map[string]struct{}{},
		defines: eval.NewDict(),
	}
	var errIter error
	for override := range btree.AllLeaves(
		ctx,
		analysisReaders.BuildSettingOverride,
		getBuildSettingOverridesFromReference(configurationReference),
		&errIter,
	) {
		overrideLabel := override.Message.GetLabel()
		if overrideLabel == commandLineOptionDefineLabel.String() {
			if !missingDependencies {
				propagatingBuildSettings.defines, err = getPropagatingDefines(ctx, options, valueReaders, model_core.Nested(override, override.Message.GetValue()))
				if err != nil {
					return nil, fmt.Errorf("value of build setting %s: %w", overrideLabel, err)
				}
			}
			continue
		}

		targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).SetLabel(overrideLabel))
		if !targetValue.IsSet() {
			missingDependencies = true
			continue
		}
		var scope model_starlark_pb.BuildSettingScopeView
		switch definition := targetValue.Message.GetDefinition(); definition.WhichKind() {
		case model_starlark_pb.Target_Definition_LabelSetting_case:
			scope = definition.GetLabelSetting().GetScope()
		case model_starlark_pb.Target_Definition_RuleTarget_case:
			buildSetting := definition.GetRuleTarget().GetBuildSetting()
			if !buildSetting.IsSet() {
				return nil, fmt.Errorf("target %#v is not a build setting", overrideLabel)
			}
			scope = buildSetting.GetScope()
		default:
			return nil, fmt.Errorf("target %#v is not a build setting", overrideLabel)
		}
		if missingDependencies {
			continue
		}
		buildSettingLabel, err := label.NewCanonicalLabel(overrideLabel)
		if err != nil {
			return nil, fmt.Errorf("invalid build setting label %#v: %w", overrideLabel, err)
		}
		shouldPropagate, err := options.shouldPropagateBuildSetting(buildSettingLabel, scope)
		if err != nil {
			return nil, fmt.Errorf("build setting %#v: %w", overrideLabel, err)
		}
		if shouldPropagate {
			propagatingBuildSettings.labels[overrideLabel] = struct{}{}
		}
	}
	if errIter != nil {
		return nil, errIter
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return &propagatingBuildSettings, nil
}

// ExecTransitionEnvironmentForTesting is used to generate mocks
// for testing ComputeExecTransitionValue().
type ExecTransitionEnvironmentForTesting ExecTransitionEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
