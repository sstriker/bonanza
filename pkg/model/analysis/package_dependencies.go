package analysis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

// targetDependenciesListSummary is the native representation of the
// summary of a B-tree of type TargetDependenciesList: the name of the
// first target contained in it.
type targetDependenciesListSummary struct {
	firstTargetName string
}

// targetDependenciesListSummarizer is the summarizer of B-trees of
// type TargetDependenciesList.
type targetDependenciesListSummarizer struct{}

var _ btree.Summarizer[model_analysis_pb.TargetDependenciesView, model_analysis_pb.TargetDependenciesListSummaryView, targetDependenciesListSummary] = targetDependenciesListSummarizer{}

func (targetDependenciesListSummarizer) Combine(children []targetDependenciesListSummary) (targetDependenciesListSummary, error) {
	return children[0], nil
}

func (targetDependenciesListSummarizer) Build(summary targetDependenciesListSummary) protorecord.Built[model_analysis_pb.TargetDependenciesListSummaryView] {
	return (&model_analysis_pb.TargetDependenciesListSummaryBuilder{}).
		SetFirstTargetName(summary.firstTargetName).
		Build()
}

func (targetDependenciesListSummarizer) LeafFromView(leaf model_analysis_pb.TargetDependenciesView) (targetDependenciesListSummary, error) {
	return targetDependenciesListSummary{firstTargetName: leaf.GetTargetName()}, nil
}

func (targetDependenciesListSummarizer) ParentFromView(summary model_analysis_pb.TargetDependenciesListSummaryView) (targetDependenciesListSummary, error) {
	return targetDependenciesListSummary{firstTargetName: summary.GetFirstTargetName()}, nil
}

// unresolvedTargetDependency is a label on which a target depends that
// cannot be made canonical, as stored in TargetDependencies.
type unresolvedTargetDependency struct {
	message    string
	isImplicit bool
}

// sortedLabelStrings returns the labels contained in a set as strings,
// in the order defined by label.CanonicalLabel.Compare().
func sortedLabelStrings(s labelSet) []string {
	labels := s.sorted()
	labelStrings := make([]string, 0, len(labels))
	for _, l := range labels {
		labelStrings = append(labelStrings, l.String())
	}
	return labelStrings
}

func (c *baseComputer[TReference, TMetadata]) ComputePackageDependenciesValue(ctx context.Context, key model_analysis_pb.PackageDependencies_KeyView, e PackageDependenciesEnvironment[TReference, TMetadata]) (PatchedPackageDependenciesValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)

	canonicalPackage, err := label.NewCanonicalPackage(key.GetPackage())
	if err != nil {
		return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}
	if !gotAnalysisEncoders || !gotValueReaders {
		return PatchedPackageDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers

	// Obtain the definitions of all targets in the package, by
	// requesting the values of Package of the package and of all
	// of its macro instances. The macro instances declared at the
	// same level are requested before returning
	// ErrMissingDependency.
	var targets []model_core.Message[model_starlark_pb.TargetView, TReference]
	macroInstanceNames := [][]string{nil}
	for len(macroInstanceNames) > 0 {
		var nestedMacroInstanceNames [][]string
		missingPackages := false
		for _, macroInstanceName := range macroInstanceNames {
			packageValue := e.GetPackageValue((&model_analysis_pb.Package_KeyBuilder{}).
				SetLabel(canonicalPackage.String()).
				SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...)))
			if !packageValue.IsSet() {
				missingPackages = true
				continue
			}
			var errIter error
			for target := range btree.AllLeaves(ctx, analysisReaders.PackageValueTarget, model_core.Nested(packageValue, packageValue.Message.GetTargets()), &errIter) {
				targets = append(targets, target)
			}
			if errIter != nil {
				return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("failed to iterate targets: %w", errIter)
			}
			for entry := range btree.AllLeaves(ctx, analysisReaders.MacroExpansionContextEntry, model_core.Nested(packageValue, packageValue.Message.GetMacroExpansionContexts()), &errIter) {
				nestedMacroInstanceNames = append(nestedMacroInstanceNames, append(slices.Clone(macroInstanceName), entry.Message.GetNameSuffix()))
			}
			if errIter != nil {
				return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("failed to iterate macro expansion contexts: %w", errIter)
			}
		}
		if missingPackages {
			return PatchedPackageDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		macroInstanceNames = nestedMacroInstanceNames
	}
	slices.SortFunc(targets, func(a, b model_core.Message[model_starlark_pb.TargetView, TReference]) int {
		return strings.Compare(a.Message.GetName(), b.Message.GetName())
	})

	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e, analysisEncoders),
		btree.Summarizer[model_analysis_pb.TargetDependenciesView, model_analysis_pb.TargetDependenciesListSummaryView, targetDependenciesListSummary](targetDependenciesListSummarizer{}),
	)
	defer treeBuilder.Discard()

	// Compute the dependencies of all targets in the package.
	// Rule definitions of all targets are requested before
	// returning ErrMissingDependency.
	missingDependencies := false
	for _, target := range targets {
		targetName, err := label.NewTargetName(target.Message.GetName())
		if err != nil {
			return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("invalid target name %#v: %w", target.Message.GetName(), err)
		}
		targetLabel := canonicalPackage.AppendTargetName(targetName)
		definition := target.Message.GetDefinition()
		if !definition.IsSet() {
			return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("target %#v does not have a definition", targetLabel.String())
		}

		explicitDependencies, implicitDependencies := labelSet{}, labelSet{}
		unresolvedDependencies := map[string]unresolvedTargetDependency{}
		if err := visitTargetDirectDependencies(
			ctx,
			e,
			analysisReaders,
			valueReaders,
			targetLabel,
			model_core.Nested(target, definition),
			/* includeImplicitDeps = */ true,
			func(dependency label.CanonicalLabel, isExplicit bool) {
				if isExplicit {
					explicitDependencies[dependency] = struct{}{}
				} else {
					implicitDependencies[dependency] = struct{}{}
				}
			},
			func(labelText string, isExplicit bool, err error) error {
				// Record labels that cannot be made
				// canonical, so that they only cause
				// queries that follow them to fail.
				if existing, ok := unresolvedDependencies[labelText]; !ok || (isExplicit && existing.isImplicit) {
					unresolvedDependencies[labelText] = unresolvedTargetDependency{
						message:    err.Error(),
						isImplicit: !isExplicit,
					}
				}
				return nil
			},
		); err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("target %#v: %w", targetLabel.String(), err)
		}
		if missingDependencies {
			// No need to construct a B-tree.
			continue
		}

		for dependency := range explicitDependencies {
			delete(implicitDependencies, dependency)
		}
		unresolvedDependencyLeaves := make([]protorecord.Built[model_analysis_pb.TargetDependencies_UnresolvedDependencyView], 0, len(unresolvedDependencies))
		for _, labelText := range slices.Sorted(maps.Keys(unresolvedDependencies)) {
			unresolvedDependency := unresolvedDependencies[labelText]
			unresolvedDependencyLeaves = append(unresolvedDependencyLeaves, (&model_analysis_pb.TargetDependencies_UnresolvedDependencyBuilder{}).
				SetLabel(labelText).
				SetMessage(unresolvedDependency.message).
				SetIsImplicit(unresolvedDependency.isImplicit).
				Build())
		}
		if err := treeBuilder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.TargetDependenciesBuilder{}).
					SetTargetName(targetName.String()).
					SetExplicitDependencies(protorecord.BuildRepeatedString(sortedLabelStrings(explicitDependencies)...)).
					SetImplicitDependencies(protorecord.BuildRepeatedString(sortedLabelStrings(implicitDependencies)...)).
					SetUnresolvedDependencies(protorecord.BuildRepeatedMessage(unresolvedDependencyLeaves...)).
					Build(),
			),
			targetDependenciesListSummary{firstTargetName: targetName.String()},
		); err != nil {
			return PatchedPackageDependenciesValue[TMetadata]{}, err
		}
	}
	if missingDependencies {
		return PatchedPackageDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	targetDependencies, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedPackageDependenciesValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(btree.BuildAll(targetDependencies.Message))
	return model_core.NewPatchedMessage(value, targetDependencies.Patcher), nil
}

// lookupTargetDependencies looks up the direct dependencies of a
// target in the value of PackageDependencies of its package. If the
// package does not contain the target, a message that is not set is
// returned.
func lookupTargetDependencies[TReference any](
	ctx context.Context,
	analysisReaders *Readers[TReference],
	packageDependencies model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference],
	targetName label.TargetName,
) (model_core.Message[model_analysis_pb.TargetDependenciesView, TReference], error) {
	targetNameStr := targetName.String()
	return btree.Find(
		ctx,
		analysisReaders.TargetDependencies,
		model_core.Nested(packageDependencies, packageDependencies.Message.GetTargets()),
		targetDependenciesListSummarizer{},
		func(targetDependencies model_analysis_pb.TargetDependenciesView) int {
			return strings.Compare(targetNameStr, targetDependencies.GetTargetName())
		},
		func(summary targetDependenciesListSummary) int {
			return strings.Compare(targetNameStr, summary.firstTargetName)
		},
	)
}

// PackageDependenciesEnvironmentForTesting is used to generate mocks
// for testing ComputePackageDependenciesValue().
type PackageDependenciesEnvironmentForTesting PackageDependenciesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
