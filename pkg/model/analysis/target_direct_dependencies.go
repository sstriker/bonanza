package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"
)

// targetDirectDependencyVisitor is called by
// visitTargetDirectDependencies() for each label on which a target
// depends directly. isExplicit is set if the dependency is declared
// explicitly in the BUILD file, as opposed to being introduced by a
// private attribute, an attribute's default value or package
// metadata.
type targetDirectDependencyVisitor func(dependency label.CanonicalLabel, isExplicit bool)

// unresolvedTargetDirectDependencyVisitor is called by
// visitTargetDirectDependencies() for each label on which a target
// depends directly that cannot be converted to a canonical label
// (e.g., because it refers to a repo that does not exist). err
// describes why. If it returns an error, the visit is aborted with that
// error.
type unresolvedTargetDirectDependencyVisitor func(labelText string, isExplicit bool, err error) error

// visitTargetDirectDependencies calls a function for each label on
// which a target depends directly, without applying any configuration.
// For rule targets with attributes using select(), the dependencies of
// all branches are visited, including the labels of the conditions.
// Dependencies that are not declared explicitly are only visited if
// includeImplicitDeps is set.
func visitTargetDirectDependencies[TReference object.BasicReference](
	ctx context.Context,
	e CompiledBzlFileGlobalValueGetter[TReference],
	analysisReaders *Readers[TReference],
	valueReaders *model_starlark.ValueReaders[TReference],
	targetLabel label.CanonicalLabel,
	definition model_core.Message[model_starlark_pb.Target_DefinitionView, TReference],
	includeImplicitDeps bool,
	visitDependency targetDirectDependencyVisitor,
	visitUnresolvedDependency unresolvedTargetDirectDependencyVisitor,
) error {
	addDependencyString := func(s string) error {
		canonicalLabel, err := canonicalizeQueryLabel(s)
		if err != nil {
			return visitUnresolvedDependency(s, true, err)
		}
		visitDependency(canonicalLabel, true)
		return nil
	}
	// visitAttr visits the labels contained in the possible values
	// of an attribute. Errors returned by visitUnresolvedDependency
	// are returned as is. Other errors are prefixed with attrName.
	visitAttr := func(attr *queryAttr[TReference], attrName string, isExplicit bool) error {
		var errUnresolved error
		if err := visitQueryAttrLabels(ctx, valueReaders, attr, true, func(l label.ResolvedLabel) error {
			canonicalLabel, err := canonicalizeResolvedQueryLabel(l)
			if err != nil {
				if attrName != "" {
					err = fmt.Errorf("attr %#v: %w", attrName, err)
				}
				errUnresolved = visitUnresolvedDependency(l.String(), isExplicit, err)
				return errUnresolved
			}
			visitDependency(canonicalLabel, isExplicit)
			return nil
		}); err != nil {
			if errUnresolved != nil || attrName == "" {
				return err
			}
			return fmt.Errorf("attr %#v: %w", attrName, err)
		}
		return nil
	}

	switch definition.Message.WhichKind() {
	case model_starlark_pb.Target_Definition_Alias_case:
		alias := definition.Message.GetAlias()
		var actual queryAttr[TReference]
		actual.appendSelectGroup(model_core.Nested(definition, alias.GetActual()))
		if err := visitAttr(&actual, "", true); err != nil {
			return err
		}
		var targetCompatibleWith queryAttr[TReference]
		for selectGroup := range alias.GetTargetCompatibleWith().Values() {
			targetCompatibleWith.appendSelectGroup(model_core.Nested(definition, selectGroup))
		}
		return visitAttr(&targetCompatibleWith, "target_compatible_with", true)
	case model_starlark_pb.Target_Definition_LabelSetting_case:
		if l := definition.Message.GetLabelSetting().GetBuildSettingDefault(); l != "" {
			return addDependencyString(l)
		}
		return nil
	case model_starlark_pb.Target_Definition_PackageGroup_case:
		for l := range definition.Message.GetPackageGroup().GetIncludePackageGroups().Values() {
			if err := addDependencyString(l); err != nil {
				return err
			}
		}
		return nil
	case model_starlark_pb.Target_Definition_PredeclaredOutputFileTarget_case:
		// Output files depend on the rule target that
		// generates them.
		ownerTargetName, err := label.NewTargetName(definition.Message.GetPredeclaredOutputFileTarget().GetOwnerTargetName())
		if err != nil {
			return fmt.Errorf("invalid owner target name %#v: %w", definition.Message.GetPredeclaredOutputFileTarget().GetOwnerTargetName(), err)
		}
		visitDependency(targetLabel.GetCanonicalPackage().AppendTargetName(ownerTargetName), true)
		return nil
	case model_starlark_pb.Target_Definition_RuleTarget_case:
		t, err := getQueryRuleTarget(e, targetLabel, model_core.Nested(definition, definition.Message.GetRuleTarget()))
		if err != nil {
			return err
		}
		for i := range t.attrs {
			attr := &t.attrs[i]
			if attr.isOutput || (!attr.isExplicit && !includeImplicitDeps) {
				continue
			}
			if err := visitAttr(attr, attr.name, attr.isExplicit); err != nil {
				return err
			}
		}
		return nil
	case model_starlark_pb.Target_Definition_SourceFileTarget_case:
		// Source files have no dependencies.
		return nil
	case model_starlark_pb.Target_Definition_TestSuite_case:
		var errIter error
		for l := range allTestSuiteTests(ctx, analysisReaders, model_core.Nested(definition, definition.Message.GetTestSuite().GetTests()), &errIter) {
			if err := addDependencyString(l); err != nil {
				return err
			}
		}
		if errIter != nil {
			return fmt.Errorf("failed to read tests: %w", errIter)
		}
		return nil
	default:
		return errors.New("unknown target kind")
	}
}

func (c *baseComputer[TReference, TMetadata]) ComputeTargetDirectDependenciesValue(ctx context.Context, key model_analysis_pb.TargetDirectDependencies_KeyView, e TargetDirectDependenciesEnvironment[TReference, TMetadata]) (PatchedTargetDirectDependenciesValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)

	targetLabel, err := label.NewCanonicalLabel(key.GetLabel())
	if err != nil {
		return PatchedTargetDirectDependenciesValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}
	target := e.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(key.GetLabel()))
	if !target.IsSet() || !gotValueReaders || !gotAnalysisEncoders {
		return PatchedTargetDirectDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	definition := target.Message.GetDefinition()
	if !definition.IsSet() {
		return PatchedTargetDirectDependenciesValue[TMetadata]{}, errors.New("target does not exist")
	}

	dependencies := labelSet{}
	if err := visitTargetDirectDependencies(
		ctx,
		e,
		&analysisEncoders.Readers,
		valueReaders,
		targetLabel,
		model_core.Nested(target, definition),
		key.GetIncludeImplicitDeps(),
		func(dependency label.CanonicalLabel, isExplicit bool) {
			dependencies[dependency] = struct{}{}
		},
		func(labelText string, isExplicit bool, err error) error {
			return err
		},
	); err != nil {
		return PatchedTargetDirectDependenciesValue[TMetadata]{}, err
	}

	targetLabels, err := c.buildTargetLabels(ctx, analysisEncoders, e, dependencies)
	if err != nil {
		return PatchedTargetDirectDependenciesValue[TMetadata]{}, err
	}
	value := &model_analysis_pb.TargetDirectDependencies_ValueBuilder{}
	value.SetTargetLabels(btree.BuildAll(targetLabels.Message))
	return model_core.NewPatchedMessage(value, targetLabels.Patcher), nil
}

// TargetDirectDependenciesEnvironmentForTesting is used to generate
// mocks for testing ComputeTargetDirectDependenciesValue().
type TargetDirectDependenciesEnvironmentForTesting TargetDirectDependenciesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
