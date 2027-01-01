package analysis

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var commandLineOptionRepoRootPackage = util.Must(label.NewCanonicalPackage("@@bazel_tools+"))

// expectedTransitionOutput contains information about a declared output
// of a transition for which the implementation function of the
// transition is expected to yield a value.
type expectedTransitionOutput[TReference any] struct {
	label         string
	canonicalizer model_starlark.BuildSettingCanonicalizer
	defaultValue  model_core.Message[model_starlark_pb.ValueView, TReference]
	isFlag        bool
}

type getExpectedTransitionOutputEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	getVisibleBuildSettingLabelEnvironment[TReference, TMetadata]
	labelResolverEnvironment[TReference]

	CompiledBzlFileGlobalValueGetter[TReference]
	TargetValueGetter[TReference]
}

// stringToStarlarkLabelOrNone converts a string containing a resolved
// label value to a Protobuf message of a Starlark Label object. If the
// string is empty, it is converted to None.
//
// This function can, for example, be used to convert a label setting's
// build_setting_default to a Starlark value.
func stringToStarlarkLabelOrNone(v string) *model_starlark_pb.ValueBuilder {
	builder := &model_starlark_pb.ValueBuilder{}
	if v == "" {
		return builder.SetNone((&wellknown.EmptyBuilder{}).Build())
	}
	return builder.SetLabel(v)
}

type getVisibleBuildSettingLabelEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]
	VisibleTargetValueGetter[TReference, TMetadata]
}

// getVisibleBuildSettingLabel expands any aliases in the label of a
// build setting, returning the label under which the value of the build
// setting is stored in configurations.
func getVisibleBuildSettingLabel[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e getVisibleBuildSettingLabelEnvironment[TReference, TMetadata],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	fromPackage label.CanonicalPackage,
	buildSettingLabel label.CanonicalLabel,
) (string, error) {
	patchedConfigurationReference := model_core.Patch(e, configurationReference)
	visibleTargetValue := e.GetVisibleTargetValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.VisibleTarget_KeyBuilder{}).
				SetConfigurationReference(patchedConfigurationReference.Message).
				SetFromPackage(fromPackage.String()).
				SetToLabel(buildSettingLabel.String()).
				SetStopAtLabelSetting(true),
			patchedConfigurationReference.Patcher,
		),
	)
	if !visibleTargetValue.IsSet() {
		return "", evaluation.ErrMissingDependency
	}
	return visibleTargetValue.Message.GetLabel(), nil
}

func getExpectedTransitionOutput[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](e getExpectedTransitionOutputEnvironment[TReference, TMetadata], transitionPackage label.CanonicalPackage, canonicalBuildSettingLabel label.CanonicalLabel) (expectedTransitionOutput[TReference], error) {
	visibleBuildSettingLabel, err := getVisibleBuildSettingLabel(
		e,
		model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
		canonicalBuildSettingLabel.GetCanonicalPackage(),
		canonicalBuildSettingLabel,
	)
	if err != nil {
		return expectedTransitionOutput[TReference]{}, err
	}

	// Determine how values associated with this build
	// setting need to be canonicalized.
	targetValue := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(visibleBuildSettingLabel))
	if !targetValue.IsSet() {
		return expectedTransitionOutput[TReference]{}, evaluation.ErrMissingDependency
	}
	definition := targetValue.Message.GetDefinition()
	if !definition.IsSet() {
		return expectedTransitionOutput[TReference]{}, fmt.Errorf("build setting %#v does not exist", visibleBuildSettingLabel)
	}
	targetKind := targetValue.Message.GetDefinition()
	switch targetKind.WhichKind() {
	case model_starlark_pb.Target_Definition_LabelSetting_case:
		// Build setting is a label_setting() or label_flag().
		return expectedTransitionOutput[TReference]{
			label: visibleBuildSettingLabel,
			canonicalizer: model_starlark.NewLabelBuildSettingCanonicalizer[TReference, TMetadata](
				transitionPackage,
				targetKind.GetLabelSetting().GetSingletonList(),
			),
			defaultValue: model_core.NewSimpleMessage[TReference](
				protorecord.ToView(stringToStarlarkLabelOrNone(targetKind.GetLabelSetting().GetBuildSettingDefault()).Build()),
			),
			isFlag: targetKind.GetLabelSetting().GetFlag(),
		}, nil
	case model_starlark_pb.Target_Definition_RuleTarget_case:
		// Build setting is written in Starlark.
		if !definition.GetRuleTarget().GetBuildSetting().IsSet() {
			return expectedTransitionOutput[TReference]{}, fmt.Errorf("rule %#v used by label setting %#v does not have \"build_setting\" set", definition.GetRuleTarget().GetRuleIdentifier(), visibleBuildSettingLabel)
		}
		ruleValue := e.GetCompiledBzlFileGlobalValue((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).
			SetIdentifier(targetKind.GetRuleTarget().GetRuleIdentifier()))
		if !ruleValue.IsSet() {
			return expectedTransitionOutput[TReference]{}, evaluation.ErrMissingDependency
		}
		rule := ruleValue.Message.GetGlobal().GetRule()
		if !rule.IsSet() {
			return expectedTransitionOutput[TReference]{}, fmt.Errorf("identifier %#v used by build setting %#v is not a rule", definition.GetRuleTarget().GetRuleIdentifier(), visibleBuildSettingLabel)
		}
		ruleDefinition := rule.GetDefinition()
		if !ruleDefinition.IsSet() {
			return expectedTransitionOutput[TReference]{}, fmt.Errorf("rule %#v used by build setting %#v does not have a definition", definition.GetRuleTarget().GetRuleIdentifier(), visibleBuildSettingLabel)
		}
		buildSetting := rule.GetDefinition().GetBuildSetting()
		if !buildSetting.IsSet() {
			return expectedTransitionOutput[TReference]{}, fmt.Errorf("rule %#v used by build setting %#v does not have \"build_setting\" set", targetKind.GetRuleTarget().GetRuleIdentifier(), visibleBuildSettingLabel)
		}
		buildSettingType, err := model_starlark.DecodeBuildSettingType[TReference, TMetadata](buildSetting)
		if err != nil {
			return expectedTransitionOutput[TReference]{}, fmt.Errorf("failed to decode build setting type for rule %#v used by build setting %#v: %w", targetKind.GetRuleTarget().GetRuleIdentifier(), visibleBuildSettingLabel, err)
		}
		return expectedTransitionOutput[TReference]{
			label:         visibleBuildSettingLabel,
			canonicalizer: buildSettingType.GetCanonicalizer(transitionPackage),
			defaultValue:  model_core.Nested(targetValue, targetKind.GetRuleTarget().GetBuildSetting().GetDefault()),
			isFlag:        buildSetting.GetFlag(),
		}, nil
	default:
		return expectedTransitionOutput[TReference]{}, fmt.Errorf("target %#v is not a label setting or rule target", visibleBuildSettingLabel)
	}
}

// getApparentBuildSettingLabel converts a string containing a build
// setting label to an apparent label. Bazel provides a fictive
// //command_line_option package to refer to refer to integrated command
// line options. We map it to a package under @bazel_tools containing
// regular user defined build settings.
func getApparentBuildSettingLabel(transitionPackage label.CanonicalPackage, buildSettingLabel string) (label.ApparentLabel, error) {
	pkg := transitionPackage
	if strings.HasPrefix(buildSettingLabel, "//command_line_option:") {
		pkg = commandLineOptionRepoRootPackage
	}
	return pkg.AppendLabel(buildSettingLabel)
}

func getBuildSettingOverridesFromReference[TReference any](configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference]) model_core.Message[protorecord.RepeatedMessage[model_starlark_pb.BuildSettingOverrideListView], TReference] {
	if !configurationReference.Message.IsSet() {
		return model_core.Nested(configurationReference, protorecord.RepeatedMessage[model_starlark_pb.BuildSettingOverrideListView]{})
	}
	// Construct a list containing a single parent node, referring
	// to the root of the configuration. Indices of references are
	// retained, so that the list can share the outgoing references
	// of the configuration reference.
	reference := configurationReference.Message
	override := protorecord.ToView(
		(&model_starlark_pb.BuildSettingOverrideListBuilder{}).SetParent(
			(&model_starlark_pb.BuildSettingOverrideList_ParentBuilder{}).SetReference(
				protorecord.NewEmbedded(reference, func(oldIndex int) *int { return &oldIndex }),
			).Build(),
		).Build(),
	)
	return model_core.Nested(configurationReference, protorecord.NewRepeatedMessageFromSingle(override))
}

// declaredTransitionOutput is a build setting that a transition
// declares to write, as provided in its definition.
type declaredTransitionOutput struct {
	name  string
	label label.ResolvedLabel
}

// matchTransitionOutputs looks up the values of the declared outputs of
// a transition in one of the dicts returned by its implementation
// function, whose keys must be equal to the declared outputs.
func matchTransitionOutputs(declaredOutputs []declaredTransitionOutput, outputs map[string]eval.Value) ([]model_starlark.TransitionOutput, error) {
	if len(outputs) != len(declaredOutputs) {
		return nil, fmt.Errorf("output dictionary contains %d keys, while the transition's definition only has %d outputs", len(outputs), len(declaredOutputs))
	}
	matchedOutputs := make([]model_starlark.TransitionOutput, 0, len(declaredOutputs))
	for _, declaredOutput := range declaredOutputs {
		value, ok := outputs[declaredOutput.name]
		if !ok {
			return nil, fmt.Errorf("no value for output %#v has been provided", declaredOutput.name)
		}
		matchedOutputs = append(matchedOutputs, model_starlark.TransitionOutput{
			BuildSettingLabel: declaredOutput.label,
			Value:             value,
		})
	}
	return matchedOutputs, nil
}

// transitionOutputConfiguration is a configuration yielded by a
// transition, containing the canonicalized values of the build settings
// to apply, sorted by label.
type transitionOutputConfiguration[TReference any] struct {
	key                       string
	buildSettingValuesToApply []buildSettingValueToApply[TReference]
}

// canonicalizeTransitionOutputs converts the values that a transition
// assigns to build settings to the types of these build settings. The
// resulting values are sorted by the label of the build setting.
func canonicalizeTransitionOutputs[TReference any](thread *eval.Thread, outputs []model_starlark.TransitionOutput, expectedOutputs map[label.ResolvedLabel]expectedTransitionOutput[TReference]) ([]buildSettingValueToApply[TReference], error) {
	values := make([]buildSettingValueToApply[TReference], 0, len(outputs))
	for _, output := range outputs {
		expectedOutput, ok := expectedOutputs[output.BuildSettingLabel]
		if !ok {
			return nil, fmt.Errorf("build setting %#v has not been looked up", output.BuildSettingLabel.String())
		}
		canonicalizedValue, err := expectedOutput.canonicalizer.Canonicalize(thread, output.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to canonicalize output %#v: %w", expectedOutput.label, err)
		}
		values = append(values, buildSettingValueToApply[TReference]{
			label:              expectedOutput.label,
			canonicalizedValue: canonicalizedValue,
			defaultValue:       expectedOutput.defaultValue,
		})
	}

	// Outputs may refer to the same build setting through
	// aliases, causing their order to differ from that of the
	// build settings themselves.
	slices.SortFunc(values, func(a, b buildSettingValueToApply[TReference]) int {
		return strings.Compare(a.label, b.label)
	})
	for i := 1; i < len(values); i++ {
		if values[i-1].label == values[i].label {
			return nil, fmt.Errorf("multiple outputs refer to build setting %#v", values[i].label)
		}
	}
	return values, nil
}

// buildSettingValueToApply contains the value of a build setting that
// has to be inserted into the configuration. The default value of the
// build setting is also included, so that the override can be
// suppressed in case the desired value is equal to the default.
type buildSettingValueToApply[TReference any] struct {
	label              string
	canonicalizedValue eval.Value
	defaultValue       model_core.Message[model_starlark_pb.ValueView, TReference]
}

// insertBuildSettingValueToApply inserts the value of a build setting
// into a list that is sorted by label. If the list already contains a
// value for the build setting, the list is returned in unmodified form
// and ok is false.
func insertBuildSettingValueToApply[TReference any](values []buildSettingValueToApply[TReference], value buildSettingValueToApply[TReference]) (newValues []buildSettingValueToApply[TReference], ok bool) {
	index, found := slices.BinarySearchFunc(
		values,
		value.label,
		func(v buildSettingValueToApply[TReference], label string) int {
			return strings.Compare(v.label, label)
		},
	)
	if found {
		return values, false
	}
	return slices.Insert(values, index, value), true
}

// buildSettingOverrideListSummarizer is the summarizer of B-trees of
// type BuildSettingOverrideList, whose parent nodes hold the label of
// the first build setting override contained in them.
var buildSettingOverrideListSummarizer = btree.FirstKeySummarizer[model_starlark_pb.BuildSettingOverrideView, model_starlark_pb.BuildSettingOverrideListSummaryView, string]{
	LeafKey:   model_starlark_pb.BuildSettingOverrideView.GetLabel,
	ParentKey: model_starlark_pb.BuildSettingOverrideListSummaryView.GetFirstLabel,
	BuildKey: func(firstLabel string) protorecord.Built[model_starlark_pb.BuildSettingOverrideListSummaryView] {
		return (&model_starlark_pb.BuildSettingOverrideListSummaryBuilder{}).SetFirstLabel(firstLabel).Build()
	},
}

// buildSettingOverrideNode is a node of a B-tree of type
// BuildSettingOverrideList under construction.
type buildSettingOverrideNode = btree.Node[model_starlark_pb.BuildSettingOverrideView, model_starlark_pb.BuildSettingOverrideListSummaryView, string]

func (c *baseComputer[TReference, TMetadata]) applyTransition(
	ctx context.Context,
	thread *eval.Thread,
	e model_core.ObjectCapturer[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	buildSettingValuesToApply []buildSettingValueToApply[TReference],
	keepExistingOverride func(label string) bool,
	valueEncodingOptions *model_starlark.ValueEncodingOptions[TReference, TMetadata],
) (model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata], error) {
	analysisReaders := &analysisEncoders.Readers
	var errIter error
	existingIter, existingIterStop := iter.Pull(btree.AllLeaves(
		ctx,
		analysisReaders.BuildSettingOverride,
		getBuildSettingOverridesFromReference(configurationReference),
		&errIter,
	))
	defer existingIterStop()

	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.BuildSettingOverride,
		btree.Summarizer[model_starlark_pb.BuildSettingOverrideView, model_starlark_pb.BuildSettingOverrideListSummaryView, string](buildSettingOverrideListSummarizer),
	)
	defer treeBuilder.Discard()

	existingOverride, existingOverrideOK := existingIter()
	for existingOverrideOK || len(buildSettingValuesToApply) > 0 {
		var cmp int
		if !existingOverrideOK {
			cmp = 1
		} else if len(buildSettingValuesToApply) == 0 {
			cmp = -1
		} else {
			cmp = strings.Compare(existingOverride.Message.GetLabel(), buildSettingValuesToApply[0].label)
		}
		if cmp < 0 {
			// Preserve existing build setting, unless the
			// caller wants it to be reset to its default value.
			if keepExistingOverride == nil || keepExistingOverride(existingOverride.Message.GetLabel()) {
				if err := treeBuilder.PushLeaf(
					model_core.Patch(e, existingOverride),
					existingOverride.Message.GetLabel(),
				); err != nil {
					return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, err
				}
			}
		} else {
			// Either replace or remove an existing build
			// setting override, or inject a new one.
			buildSettingValueToApply := buildSettingValuesToApply[0]
			buildSettingValuesToApply = buildSettingValuesToApply[1:]
			encodedValue, err := model_starlark.EncodeValue(
				thread,
				buildSettingValueToApply.canonicalizedValue,
				/* identifier = */ nil,
				model_starlark.NewValueEncodingContext(valueEncodingOptions),
			)
			if err != nil {
				return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("failed to encode \"build_setting_default\": %w", err)
			}

			// Only store the build setting override if its
			// value differs from the default value. This
			// ensures that the configuration remains
			// canonical.
			sortedEncodedValue, _ := model_core.SortAndSetReferences(encodedValue)
			encodedView := sortedEncodedValue.Decay()
			if !model_core.ViewsEqual(encodedView, buildSettingValueToApply.defaultValue) {
				if err := treeBuilder.PushLeaf(
					model_core.NewPatchedMessage(
						(&model_starlark_pb.BuildSettingOverrideBuilder{}).
							SetLabel(buildSettingValueToApply.label).
							SetValue(encodedValue.Message).
							Build(),
						encodedValue.Patcher,
					),
					buildSettingValueToApply.label,
				); err != nil {
					return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, err
				}
			} else {
				encodedValue.Discard()
			}
		}
		if cmp <= 0 {
			existingOverride, existingOverrideOK = existingIter()
		}
	}
	if errIter != nil {
		return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, errIter
	}
	buildSettingOverrides, err := treeBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("failed to finalize build setting overrides: %w", err)
	}
	if len(buildSettingOverrides.Message) == 0 {
		return model_core.NewSimplePatchedMessage[TMetadata, *model_core_pb.DecodableReferenceBuilder](nil), nil
	}

	createdConfiguration, err := analysisEncoders.Creators.BuildSettingOverride.CreateObject(
		model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).
				SetElements(btree.BuildAll(buildSettingOverrides.Message)).
				Build(),
			buildSettingOverrides.Patcher,
		),
	)
	if err != nil {
		return model_core.PatchedMessage[*model_core_pb.DecodableReferenceBuilder, TMetadata]{}, fmt.Errorf("failed to marshal configuration: %w", err)
	}
	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_core_pb.DecodableReferenceBuilder, error) {
		capturedConfiguration, err := createdConfiguration.Value.Capture(ctx, e)
		if err != nil {
			return nil, err
		}
		return patcher.AddDecodableReference(model_core.CopyDecodable(createdConfiguration, capturedConfiguration)), nil
	})
}

type performUserDefinedTransitionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectManager[TReference, TMetadata]
	FileCreationParametersObjectGetter
	getBuildSettingValueEnvironment[TReference, TMetadata]
	getExpectedTransitionOutputEnvironment[TReference, TMetadata]
	loadBzlGlobalsEnvironment[TReference]
}

// getUserDefinedTransitionDefinition obtains the definition of a
// user-defined transition, and the package in which it was declared. If
// the transition is referenced by identifier, the .bzl file declaring
// it is loaded.
func getUserDefinedTransitionDefinition[TReference object.BasicReference](
	e CompiledBzlFileGlobalValueGetter[TReference],
	transition model_core.Message[model_starlark_pb.Transition_UserDefinedView, TReference],
) (transitionDefinition model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference], transitionPackage label.CanonicalPackage, err error) {
	switch transition.Message.WhichKind() {
	case model_starlark_pb.Transition_UserDefined_Identifier_case:
		transitionIdentifier, err := label.NewCanonicalStarlarkIdentifier(transition.Message.GetIdentifier())
		if err != nil {
			return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, fmt.Errorf("invalid transition identifier: %w", err)
		}

		transitionValue := e.GetCompiledBzlFileGlobalValue((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).
			SetIdentifier(transitionIdentifier.String()))
		if !transitionValue.IsSet() {
			return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, evaluation.ErrMissingDependency
		}
		global := transitionValue.Message.GetGlobal()
		if global.WhichKind() != model_starlark_pb.Value_Transition_case {
			return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, fmt.Errorf("%#v is not a transition", transitionIdentifier.String())
		}
		globalTransition := global.GetTransition()
		if globalTransition.WhichKind() != model_starlark_pb.Transition_UserDefined_case {
			return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, fmt.Errorf("%#v is not a user-defined transition", transitionIdentifier.String())
		}
		userDefined := globalTransition.GetUserDefined()
		if userDefined.WhichKind() != model_starlark_pb.Transition_UserDefined_Definition_case {
			return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, fmt.Errorf("%#v is not a user-defined transition definition", transitionIdentifier.String())
		}
		transitionDefinition = model_core.Nested(transitionValue, userDefined.GetDefinition())
	case model_starlark_pb.Transition_UserDefined_Definition_case:
		transitionDefinition = model_core.Nested(transition, transition.Message.GetDefinition())
	default:
		return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, errors.New("user-defined transition has an unknown type")
	}

	transitionPackageStr := transitionDefinition.Message.GetCanonicalPackage()
	transitionPackage, err = label.NewCanonicalPackage(transitionPackageStr)
	if err != nil {
		return model_core.Message[model_starlark_pb.Transition_UserDefined_DefinitionView, TReference]{}, label.CanonicalPackage{}, fmt.Errorf("invalid canonical package %#v: %w", transitionPackageStr, err)
	}
	return transitionDefinition, transitionPackage, nil
}

// getUserDefinedTransitionOutputLabels returns the labels of the build
// settings that a user-defined transition may change, with aliases
// expanded.
func getUserDefinedTransitionOutputLabels[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e getExpectedTransitionOutputEnvironment[TReference, TMetadata],
	transition model_core.Message[model_starlark_pb.Transition_UserDefinedView, TReference],
) (map[string]struct{}, error) {
	transitionDefinition, transitionPackage, err := getUserDefinedTransitionDefinition(e, transition)
	if err != nil {
		return nil, err
	}

	outputs := transitionDefinition.Message.GetDynamic().GetOutputs()
	outputLabels := make(map[string]struct{}, outputs.Len())
	missingDependencies := false
	for output := range outputs.Values() {
		apparentBuildSettingLabel, err := getApparentBuildSettingLabel(transitionPackage, output)
		if err != nil {
			return nil, fmt.Errorf("invalid build setting label %#v: %w", output, err)
		}
		canonicalBuildSettingLabel, err := label.Canonicalize(newLabelResolver(e), transitionPackage.GetCanonicalRepo(), apparentBuildSettingLabel)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("output %#v: %w", output, err)
		}
		visibleBuildSettingLabel, err := getVisibleBuildSettingLabel(
			e,
			model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
			canonicalBuildSettingLabel.GetCanonicalPackage(),
			canonicalBuildSettingLabel,
		)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("output %#v: %w", output, err)
		}
		outputLabels[visibleBuildSettingLabel] = struct{}{}
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return outputLabels, nil
}

func (c *baseComputer[TReference, TMetadata]) performUserDefinedTransition(
	ctx context.Context,
	e performUserDefinedTransitionEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	thread *eval.Thread,
	transition model_core.Message[model_starlark_pb.Transition_UserDefinedView, TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	attrParameter eval.Value,
) ([]transitionOutputConfiguration[TReference], error) {
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	if !allBuiltinsModulesNames.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	transitionDefinition, transitionPackage, err := getUserDefinedTransitionDefinition(e, transition)
	if err != nil {
		return nil, err
	}

	switch transitionDefinition.Message.WhichType() {
	case model_starlark_pb.Transition_UserDefined_Definition_Dynamic_case:
		return c.performDynamicTransition(
			ctx,
			e,
			analysisReaders,
			thread,
			model_core.Nested(transitionDefinition, transitionDefinition.Message.GetDynamic()),
			transitionPackage,
			configurationReference,
			attrParameter,
		)
	case model_starlark_pb.Transition_UserDefined_Definition_Static_case:
		return performStaticTransition[TReference, TMetadata](
			e,
			thread,
			model_core.Nested(transitionDefinition, transitionDefinition.Message.GetStatic()),
			transitionPackage,
		)
	default:
		return nil, errors.New("user-defined transition definition has an unknown type")
	}
}

// performStaticTransition performs a transition that sets build
// settings to fixed values.
func performStaticTransition[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e getExpectedTransitionOutputEnvironment[TReference, TMetadata],
	thread *eval.Thread,
	transitionDefinition model_core.Message[model_starlark_pb.Transition_UserDefined_Definition_StaticView, TReference],
	transitionPackage label.CanonicalPackage,
) ([]transitionOutputConfiguration[TReference], error) {
	// Decode the values of the build settings, and look up the
	// build settings to which they are assigned.
	type staticOutputConfiguration struct {
		key     string
		outputs []model_starlark.TransitionOutput
	}
	staticConfigurations := make([]staticOutputConfiguration, 0, transitionDefinition.Message.GetOutputConfigurations().Len())
	expectedOutputs := map[label.ResolvedLabel]expectedTransitionOutput[TReference]{}
	missingDependencies := false
	for outputConfiguration := range transitionDefinition.Message.GetOutputConfigurations().Values() {
		outputs := make([]model_starlark.TransitionOutput, 0, outputConfiguration.GetOutputs().Len())
		for output := range outputConfiguration.GetOutputs().Values() {
			buildSettingLabel, err := label.NewResolvedLabel(output.GetBuildSettingLabel())
			if err != nil {
				return nil, fmt.Errorf("invalid build setting label %#v: %w", output.GetBuildSettingLabel(), err)
			}
			if _, ok := expectedOutputs[buildSettingLabel]; !ok {
				canonicalBuildSettingLabel, err := buildSettingLabel.AsCanonical()
				if err != nil {
					return nil, fmt.Errorf("output %#v: %w", buildSettingLabel.String(), err)
				}
				expectedOutput, err := getExpectedTransitionOutput[TReference, TMetadata](e, transitionPackage, canonicalBuildSettingLabel)
				if err != nil {
					if errors.Is(err, evaluation.ErrMissingDependency) {
						missingDependencies = true
						continue
					}
					return nil, fmt.Errorf("output %#v: %w", buildSettingLabel.String(), err)
				}
				expectedOutputs[buildSettingLabel] = expectedOutput
			}

			value, err := model_starlark.DecodeValue[TReference, TMetadata](
				thread,
				model_core.Nested(transitionDefinition, output.GetValue()),
				/* currentIdentifier = */ nil,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to decode value of build setting %#v: %w", buildSettingLabel.String(), err)
			}
			outputs = append(outputs, model_starlark.TransitionOutput{
				BuildSettingLabel: buildSettingLabel,
				Value:             value,
			})
		}
		staticConfigurations = append(staticConfigurations, staticOutputConfiguration{
			key:     outputConfiguration.GetKey(),
			outputs: outputs,
		})
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}

	configurations := make([]transitionOutputConfiguration[TReference], 0, len(staticConfigurations))
	for _, staticConfiguration := range staticConfigurations {
		buildSettingValuesToApply, err := canonicalizeTransitionOutputs(thread, staticConfiguration.outputs, expectedOutputs)
		if err != nil {
			return nil, fmt.Errorf("key %#v: %w", staticConfiguration.key, err)
		}
		configurations = append(configurations, transitionOutputConfiguration[TReference]{
			key:                       staticConfiguration.key,
			buildSettingValuesToApply: buildSettingValuesToApply,
		})
	}
	return configurations, nil
}

// performDynamicTransition performs a transition by invoking its
// implementation function.
func (c *baseComputer[TReference, TMetadata]) performDynamicTransition(
	ctx context.Context,
	e performUserDefinedTransitionEnvironment[TReference, TMetadata],
	analysisReaders *Readers[TReference],
	thread *eval.Thread,
	transitionDefinition model_core.Message[model_starlark_pb.Transition_UserDefined_Definition_DynamicView, TReference],
	transitionPackage label.CanonicalPackage,
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	attrParameter eval.Value,
) ([]transitionOutputConfiguration[TReference], error) {
	transitionRepo := transitionPackage.GetCanonicalRepo()

	// Collect inputs to provide to the implementation function.
	missingDependencies := false
	inputs := eval.NewDict()
	for input := range transitionDefinition.Message.GetInputs().Values() {
		// Resolve the actual build setting target corresponding
		// to the string value provided as part of the
		// transition definition.
		apparentBuildSettingLabel, err := getApparentBuildSettingLabel(transitionPackage, input)
		if err != nil {
			return nil, fmt.Errorf("invalid build setting label %#v: %w", input, err)
		}
		canonicalBuildSettingLabel, err := label.Canonicalize(newLabelResolver(e), transitionRepo, apparentBuildSettingLabel)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, err
		}

		encodedValue, err := c.getBuildSettingValue(
			ctx,
			e,
			analysisReaders,
			// TODO: Is this the right package? Shouldn't we
			// use the package in which the transition is
			// declared?
			canonicalBuildSettingLabel.GetCanonicalPackage(),
			canonicalBuildSettingLabel,
			configurationReference,
		)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, err
		}

		v, err := model_starlark.DecodeValue[TReference, TMetadata](
			thread, encodedValue,
			/* currentIdentifier = */ nil,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to decode value for input %#v: %w", input, err)
		}
		if err := inputs.SetKey(thread, eval.String(input), v); err != nil {
			return nil, err
		}
	}

	// Preprocess the outputs that we expect to see.
	declaredOutputs := make([]declaredTransitionOutput, 0, transitionDefinition.Message.GetOutputs().Len())
	expectedOutputs := make(map[label.ResolvedLabel]expectedTransitionOutput[TReference], transitionDefinition.Message.GetOutputs().Len())
	expectedOutputLabels := make(map[string]string, transitionDefinition.Message.GetOutputs().Len())
	for output := range transitionDefinition.Message.GetOutputs().Values() {
		apparentBuildSettingLabel, err := getApparentBuildSettingLabel(transitionPackage, output)
		if err != nil {
			return nil, fmt.Errorf("invalid build setting label %#v: %w", output, err)
		}
		canonicalBuildSettingLabel, err := label.Canonicalize(newLabelResolver(e), transitionRepo, apparentBuildSettingLabel)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("output %#v: %w", output, err)
		}
		expectedOutput, err := getExpectedTransitionOutput[TReference, TMetadata](e, transitionPackage, canonicalBuildSettingLabel)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("output %#v: %w", output, err)
		}
		if existing, ok := expectedOutputLabels[expectedOutput.label]; ok {
			return nil, fmt.Errorf("outputs %#v and %#v both refer to build setting %#v", existing, output, expectedOutput.label)
		}
		expectedOutputLabels[expectedOutput.label] = output
		resolvedBuildSettingLabel := canonicalBuildSettingLabel.AsResolved()
		declaredOutputs = append(declaredOutputs, declaredTransitionOutput{
			name:  output,
			label: resolvedBuildSettingLabel,
		})
		expectedOutputs[resolvedBuildSettingLabel] = expectedOutput
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}

	// Invoke transition implementation function.
	outputs, err := eval.Call(thread, model_starlark.DecodeFunction[TReference, TMetadata](model_core.Nested(transitionDefinition, transitionDefinition.Message.GetImplementation())), eval.Args{Positional: /* args = */ []eval.Value{
		inputs,
		attrParameter,
	}, Named:/* kwargs = */ nil})
	if err != nil {
		if errors.Is(err, errTransitionDependsOnAttrs) {
			return nil, err
		}
		return nil, formatStarlarkError(err)
	}

	// Process return value of transition implementation function.
	var returnedConfigurations []model_starlark.TransitionOutputConfiguration[string]
	if err := model_starlark.NewTransitionOutputConfigurationsUnpackerInto(unpack.String).UnpackInto(thread, outputs, &returnedConfigurations); err != nil {
		return nil, err
	}
	configurations := make([]transitionOutputConfiguration[TReference], 0, len(returnedConfigurations))
	for _, returnedConfiguration := range returnedConfigurations {
		matchedOutputs, err := matchTransitionOutputs(declaredOutputs, returnedConfiguration.Outputs)
		if err != nil {
			return nil, fmt.Errorf("key %#v: %w", returnedConfiguration.Key, err)
		}
		buildSettingValuesToApply, err := canonicalizeTransitionOutputs(thread, matchedOutputs, expectedOutputs)
		if err != nil {
			return nil, fmt.Errorf("key %#v: %w", returnedConfiguration.Key, err)
		}
		configurations = append(configurations, transitionOutputConfiguration[TReference]{
			key:                       returnedConfiguration.Key,
			buildSettingValuesToApply: buildSettingValuesToApply,
		})
	}
	return configurations, nil
}

type performAndApplyUserDefinedTransitionResult[TMetadata model_core.ReferenceMetadata] = model_core.PatchedMessage[*model_analysis_pb.UserDefinedTransition_Value_SuccessBuilder, TMetadata]

func (c *baseComputer[TReference, TMetadata]) performAndApplyUserDefinedTransition(ctx context.Context, e performUserDefinedTransitionEnvironment[TReference, TMetadata], analysisEncoders *Encoders[TReference, TMetadata], starlarkValueEncoders *StarlarkValueEncoders[TReference, TMetadata], transition model_core.Message[model_starlark_pb.Transition_UserDefinedView, TReference], configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference], attrParameter eval.Value) (performAndApplyUserDefinedTransitionResult[TMetadata], error) {
	analysisReaders := &analysisEncoders.Readers
	valueEncodingOptionsFactory, err := c.newValueEncodingOptionsFactory(e, starlarkValueEncoders)
	if err != nil {
		return performAndApplyUserDefinedTransitionResult[TMetadata]{}, err
	}

	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	if !allBuiltinsModulesNames.IsSet() {
		return performAndApplyUserDefinedTransitionResult[TMetadata]{}, evaluation.ErrMissingDependency
	}
	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return performAndApplyUserDefinedTransitionResult[TMetadata]{}, err
	}

	configurations, err := c.performUserDefinedTransition(ctx, e, analysisReaders, thread, transition, configurationReference, attrParameter)
	if err != nil {
		return performAndApplyUserDefinedTransitionResult[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	entries := make([]protorecord.Built[model_analysis_pb.UserDefinedTransition_Value_Success_EntryView], 0, len(configurations))
	for _, configuration := range configurations {
		outputConfigurationReference, err := c.applyTransition(
			ctx,
			thread,
			e,
			analysisEncoders,
			configurationReference,
			configuration.buildSettingValuesToApply,
			/* keepExistingOverride = */ nil,
			valueEncodingOptionsFactory.newValueEncodingOptions(ctx, nil),
		)
		if err != nil {
			return performAndApplyUserDefinedTransitionResult[TMetadata]{}, fmt.Errorf("key %#v: %w", configuration.key, err)
		}
		entries = append(entries, (&model_analysis_pb.UserDefinedTransition_Value_Success_EntryBuilder{}).
			SetKey(configuration.key).
			SetOutputConfigurationReference(outputConfigurationReference.Merge(patcher).Build()).Build())
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.UserDefinedTransition_Value_SuccessBuilder{}).
			SetEntries(protorecord.BuildRepeatedMessage(entries...)),
		patcher,
	), nil
}

type performUserDefinedTransitionCachedEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	performUserDefinedTransitionEnvironment[TReference, TMetadata]

	UserDefinedTransitionValueGetter[TReference, TMetadata]
}

type transitionResult[TReference any] = model_core.Message[model_analysis_pb.UserDefinedTransition_Value_SuccessView, TReference]

func singleTransitionResult[TReference any](reference model_core.Message[model_core_pb.DecodableReferenceView, TReference]) transitionResult[TReference] {
	// The outgoing reference table is shared with the input, so the
	// embedded configuration reference keeps its indices.
	success := (&model_analysis_pb.UserDefinedTransition_Value_SuccessBuilder{}).
		SetEntries(protorecord.BuildRepeatedMessage(
			(&model_analysis_pb.UserDefinedTransition_Value_Success_EntryBuilder{}).
				SetOutputConfigurationReference(protorecord.NewEmbedded(reference.Message, func(oldIndex int) *int { return &oldIndex })).Build(),
		))
	return model_core.Nested(reference, protorecord.ToView(success.Build()))
}

func (c *baseComputer[TReference, TMetadata]) performUserDefinedTransitionCached(
	ctx context.Context,
	e performUserDefinedTransitionCachedEnvironment[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	starlarkValueEncoders *StarlarkValueEncoders[TReference, TMetadata],
	transition model_core.Message[model_starlark_pb.Transition_UserDefinedView, TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	attrParameter eval.Value,
) (transitionResult[TReference], error) {
	switch transition.Message.WhichKind() {
	case model_starlark_pb.Transition_UserDefined_Identifier_case:
		// First attempt to call into the UserDefinedTransition
		// function. This function is capable of computing transitions
		// that don't depend on the "attr" parameter.
		patchedConfigurationReference := model_core.Patch(e, configurationReference)
		transitionValue := e.GetUserDefinedTransitionValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.UserDefinedTransition_KeyBuilder{}).
					SetTransitionIdentifier(transition.Message.GetIdentifier()).
					SetInputConfigurationReference(patchedConfigurationReference.Message),
				patchedConfigurationReference.Patcher,
			),
		)
		if !transitionValue.IsSet() {
			return transitionResult[TReference]{}, evaluation.ErrMissingDependency
		}

		result := transitionValue.Message
		switch result.WhichResult() {
		case model_analysis_pb.UserDefinedTransition_Value_TransitionDependsOnAttrs_case:
			// It turns out this user defined transition
			// accesses the "attr" parameter. This prevents
			// it from getting cached.
		case model_analysis_pb.UserDefinedTransition_Value_Success_case:
			return model_core.Nested(transitionValue, result.GetSuccess()), nil
		default:
			return transitionResult[TReference]{}, errors.New("unexpected user defined transition result type")
		}
	case model_starlark_pb.Transition_UserDefined_Definition_case:
		// User defined transition was declared inline, meaning
		// it does not have an identifier. This prevents us from
		// calling the UserDefinedTransition function, as it
		// expects an identifier.
	default:
		return transitionResult[TReference]{}, errors.New("user-defined transition has an unknown type")
	}

	success, err := c.performAndApplyUserDefinedTransition(
		ctx,
		e,
		analysisEncoders,
		starlarkValueEncoders,
		transition,
		configurationReference,
		attrParameter,
	)
	if err != nil {
		return transitionResult[TReference]{}, err
	}
	return model_core.Unpatch(e, model_core.BuildPatched(success)).Decay(), nil
}

type performTransitionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	performUserDefinedTransitionCachedEnvironment[TReference, TMetadata]

	ExecTransitionValueGetter[TReference, TMetadata]
}

func (c *baseComputer[TReference, TMetadata]) performTransition(
	ctx context.Context,
	e performTransitionEnvironment[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	starlarkValueEncoders *StarlarkValueEncoders[TReference, TMetadata],
	transition model_core.Message[model_starlark_pb.TransitionView, TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	attrParameter eval.Value,
	execGroupPlatformLabels map[string]string,
) (transitionResult[TReference], bool, error) {
	if transition.Message.WhichKind() == model_starlark_pb.Transition_UserDefined_case {
		configurationReferences, err := c.performUserDefinedTransitionCached(
			ctx,
			e,
			analysisEncoders,
			starlarkValueEncoders,
			model_core.Nested(transition, transition.Message.GetUserDefined()),
			configurationReference,
			attrParameter,
		)
		return configurationReferences, true, err
	}
	configurationReferences, err := performBuiltinTransition(e, transition, configurationReference, execGroupPlatformLabels)
	return configurationReferences, false, err
}

type performBuiltinTransitionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectManager[TReference, TMetadata]
	ExecTransitionValueGetter[TReference, TMetadata]
}

// performBuiltinTransition applies a transition that is not user
// defined (e.g., "exec", "target", config.none()). These transitions
// never yield more than one configuration, and don't depend on the
// values of any attrs.
func performBuiltinTransition[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e performBuiltinTransitionEnvironment[TReference, TMetadata],
	transition model_core.Message[model_starlark_pb.TransitionView, TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
	execGroupPlatformLabels map[string]string,
) (transitionResult[TReference], error) {
	switch transition.Message.WhichKind() {
	case model_starlark_pb.Transition_ExecGroup_case:
		execGroup := transition.Message.GetExecGroup()
		platformLabel, ok := execGroupPlatformLabels[execGroup]
		if !ok {
			return transitionResult[TReference]{}, fmt.Errorf("unknown exec group %#v", execGroup)
		}

		inputConfigurationReference := model_core.Patch(e, configurationReference)
		execTransition := e.GetExecTransitionValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.ExecTransition_KeyBuilder{}).
					SetPlatformLabel(platformLabel).
					SetInputConfigurationReference(inputConfigurationReference.Message),
				inputConfigurationReference.Patcher,
			),
		)
		if !execTransition.IsSet() {
			return transitionResult[TReference]{}, evaluation.ErrMissingDependency
		}

		return singleTransitionResult(model_core.Nested(execTransition, execTransition.Message.GetOutputConfigurationReference())), nil
	case model_starlark_pb.Transition_None_case:
		// Use the empty configuration.
		return singleTransitionResult(model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{})), nil
	case model_starlark_pb.Transition_Target_case:
		// Don't transition. Use the current target.
		return singleTransitionResult(configurationReference), nil
	case model_starlark_pb.Transition_Unconfigured_case:
		// Leave targets unconfigured.
		return model_core.NewSimpleMessage[TReference](model_analysis_pb.UserDefinedTransition_Value_SuccessView{}), nil
	case model_starlark_pb.Transition_UserDefined_case:
		return transitionResult[TReference]{}, errors.New("user-defined transitions cannot be used in this context")
	default:
		return transitionResult[TReference]{}, errors.New("unknown transition type")
	}
}

func (c *baseComputer[TReference, TMetadata]) ComputeUserDefinedTransitionValue(ctx context.Context, key model_core.Message[model_analysis_pb.UserDefinedTransition_KeyView, TReference], e UserDefinedTransitionEnvironment[TReference, TMetadata]) (PatchedUserDefinedTransitionValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)

	if !gotAnalysisEncoders || !gotStarlarkValueEncoders {
		return PatchedUserDefinedTransitionValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	entries, err := c.performAndApplyUserDefinedTransition(
		ctx,
		e,
		analysisEncoders,
		starlarkValueEncoders,
		model_core.NewSimpleMessage[TReference](protorecord.ToView((&model_starlark_pb.Transition_UserDefinedBuilder{}).
			SetIdentifier(key.Message.GetTransitionIdentifier()).Build())),
		model_core.Nested(key, key.Message.GetInputConfigurationReference()),
		stubbedTransitionAttr{},
	)
	if err != nil {
		if errors.Is(err, errTransitionDependsOnAttrs) {
			// Can't compute the transition indepently of
			// the rule in which it is referenced. Return
			// this to the caller, so that it can apply the
			// transition directly.
			return model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.UserDefinedTransition_ValueBuilder{}).SetTransitionDependsOnAttrs((&wellknown.EmptyBuilder{}).Build()),
			), nil
		}
		return PatchedUserDefinedTransitionValue[TMetadata]{}, err
	}

	return model_core.NewPatchedMessage(
		(&model_analysis_pb.UserDefinedTransition_ValueBuilder{}).SetSuccess(entries.Message.Build()),
		entries.Patcher,
	), nil
}

type stubbedTransitionAttr struct{}

var _ eval.HasAttrs = stubbedTransitionAttr{}

// Repr writes the representation of the value.
func (stubbedTransitionAttr) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<transition_attr>")
	return nil
}

func (stubbedTransitionAttr) Type() string {
	return "transition_attr"
}

func (stubbedTransitionAttr) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

var errTransitionDependsOnAttrs = errors.New("transition depends on rule attrs, which are not available in this context")

func (stubbedTransitionAttr) Attr(*eval.Thread, string) (eval.Value, error) {
	return nil, errTransitionDependsOnAttrs
}

func (stubbedTransitionAttr) AttrNames(*eval.Thread) ([]string, error) {
	return nil, errTransitionDependsOnAttrs
}
