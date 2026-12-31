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

// targetDependencySets contains the labels on which a target depends
// directly, while the value of PackageDependencies is being computed.
type targetDependencySets struct {
	explicit, implicit                     labelSet
	unresolvedExplicit, unresolvedImplicit map[string]struct{}
}

// add a label on which a target depends directly. It matches
// targetDirectDependencyVisitor, and never fails: labels that cannot
// be converted to canonical labels are recorded instead.
func (s *targetDependencySets) add(dependency label.ResolvedLabel, isExplicit bool) error {
	if canonicalLabel, err := dependency.AsCanonical(); err == nil {
		if isExplicit {
			s.explicit[canonicalLabel] = struct{}{}
		} else {
			s.implicit[canonicalLabel] = struct{}{}
		}
	} else if isExplicit {
		s.unresolvedExplicit[dependency.String()] = struct{}{}
	} else {
		s.unresolvedImplicit[dependency.String()] = struct{}{}
	}
	return nil
}

// buildTargetDependencies creates a TargetDependencies message
// containing the labels on which a target depends directly.
func (c *baseComputer[TReference, TMetadata]) buildTargetDependencies(ctx context.Context, analysisEncoders *Encoders[TReference, TMetadata], capturer model_core.CreatedObjectCapturer[TMetadata], targetName string, s *targetDependencySets) (model_core.PatchedMessage[protorecord.Built[model_analysis_pb.TargetDependenciesView], TMetadata], error) {
	for l := range s.explicit {
		delete(s.implicit, l)
	}
	for l := range s.unresolvedExplicit {
		delete(s.unresolvedImplicit, l)
	}
	explicitDependencies, err := c.buildTargetLabels(ctx, analysisEncoders, capturer, s.explicit)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.TargetDependenciesView], TMetadata]{}, err
	}
	implicitDependencies, err := c.buildTargetLabels(ctx, analysisEncoders, capturer, s.implicit)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.TargetDependenciesView], TMetadata]{}, err
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetDependenciesBuilder{}).
			SetTargetName(targetName).
			SetExplicitDependencies(btree.BuildAll(explicitDependencies.Merge(patcher))).
			SetImplicitDependencies(btree.BuildAll(implicitDependencies.Merge(patcher))).
			SetUnresolvedExplicitDependencies(protorecord.BuildRepeatedString(slices.Sorted(maps.Keys(s.unresolvedExplicit))...)).
			SetUnresolvedImplicitDependencies(protorecord.BuildRepeatedString(slices.Sorted(maps.Keys(s.unresolvedImplicit))...)).
			Build(),
		patcher,
	), nil
}

func (c *baseComputer[TReference, TMetadata]) ComputePackageDependenciesValue(ctx context.Context, key model_analysis_pb.PackageDependencies_KeyView, e PackageDependenciesEnvironment[TReference, TMetadata]) (PatchedPackageDependenciesValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)

	canonicalPackage, err := label.NewCanonicalPackage(key.GetPackage())
	if err != nil {
		return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("invalid package: %w", err)
	}
	packageValue := e.GetPackageValue((&model_analysis_pb.Package_KeyBuilder{}).
		SetLabel(canonicalPackage.String()).
		SetMacroInstanceName(protorecord.BuildRepeatedString(key.GetMacroInstanceName().ToSlice()...)))
	if !gotAnalysisEncoders || !gotValueReaders || !packageValue.IsSet() {
		return PatchedPackageDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers

	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.TargetDependencies,
		btree.Summarizer[model_analysis_pb.TargetDependenciesView, model_analysis_pb.TargetDependenciesListSummaryView, targetDependenciesListSummary](targetDependenciesListSummarizer{}),
	)
	defer treeBuilder.Discard()

	// The targets in the value of Package are sorted by name, which
	// is the order in which they need to be stored. Rule
	// definitions of all targets are requested before returning
	// ErrMissingDependency.
	missingDependencies := false
	var errIter error
	for target := range btree.AllLeaves(ctx, analysisReaders.PackageValueTarget, model_core.Nested(packageValue, packageValue.Message.GetTargets()), &errIter) {
		targetNameStr := target.Message.GetName()
		targetName, err := label.NewTargetName(targetNameStr)
		if err != nil {
			return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("invalid target name %#v: %w", targetNameStr, err)
		}
		targetLabel := canonicalPackage.AppendTargetName(targetName)
		definition := target.Message.GetDefinition()
		if !definition.IsSet() {
			return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("target %#v does not have a definition", targetLabel.String())
		}

		dependencies := targetDependencySets{
			explicit:           labelSet{},
			implicit:           labelSet{},
			unresolvedExplicit: map[string]struct{}{},
			unresolvedImplicit: map[string]struct{}{},
		}
		if err := visitTargetDirectDependencies(
			ctx,
			e,
			analysisReaders,
			valueReaders,
			targetLabel,
			model_core.Nested(target, definition),
			dependencies.add,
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

		targetDependencies, err := c.buildTargetDependencies(ctx, analysisEncoders, e, targetNameStr, &dependencies)
		if err != nil {
			return PatchedPackageDependenciesValue[TMetadata]{}, err
		}
		if err := treeBuilder.PushLeaf(targetDependencies, targetDependenciesListSummary{firstTargetName: targetNameStr}); err != nil {
			return PatchedPackageDependenciesValue[TMetadata]{}, err
		}
	}
	if errIter != nil {
		return PatchedPackageDependenciesValue[TMetadata]{}, fmt.Errorf("failed to iterate targets: %w", errIter)
	}
	if missingDependencies {
		return PatchedPackageDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	targets, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedPackageDependenciesValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(btree.BuildAll(targets.Message))
	return model_core.NewPatchedMessage(value, targets.Patcher), nil
}

// queryTargetDependenciesEnvironment is the environment needed to look
// up the direct dependencies of targets in the values of
// PackageDependencies.
type queryTargetDependenciesEnvironment[TReference any] interface {
	PackageDependenciesValueGetter[TReference]
	PackageValueGetter[TReference]
}

// queryTargetDependencies looks up the direct dependencies of targets
// in the values of PackageDependencies, as needed by queries. The
// values of PackageDependencies and Package are requested at most once
// per package and macro instance, as opposed to once per target.
type queryTargetDependencies[TReference any] struct {
	e               queryTargetDependenciesEnvironment[TReference]
	analysisReaders *Readers[TReference]
	packages        map[label.CanonicalPackage]*queryTargetDependenciesLevel[TReference]

	// Labels of dependencies that have been parsed. Most targets
	// are a dependency of more than one target, so this prevents
	// parsing their labels more than once.
	labels map[string]label.CanonicalLabel
}

func newQueryTargetDependencies[TReference any](e queryTargetDependenciesEnvironment[TReference], analysisReaders *Readers[TReference]) *queryTargetDependencies[TReference] {
	return &queryTargetDependencies[TReference]{
		e:               e,
		analysisReaders: analysisReaders,
		packages:        map[label.CanonicalPackage]*queryTargetDependenciesLevel[TReference]{},
		labels:          map[string]label.CanonicalLabel{},
	}
}

// appendLabels appends the labels contained in a B-tree of
// TargetLabel messages, as stored in TargetDependencies, to a list.
func (q *queryTargetDependencies[TReference]) appendLabels(ctx context.Context, labels []label.CanonicalLabel, targetLabels model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView], TReference]) ([]label.CanonicalLabel, error) {
	var errIter error
	for leaf := range btree.AllLeafValues(ctx, q.analysisReaders.TargetLabel, targetLabels, model_analysis_pb.GetTargetLabelListLeaf, &errIter) {
		labelStr := leaf.Message
		l, ok := q.labels[labelStr]
		if !ok {
			var err error
			l, err = label.NewCanonicalLabel(labelStr)
			if err != nil {
				return nil, fmt.Errorf("invalid target label %#v: %w", labelStr, err)
			}
			q.labels[labelStr] = l
		}
		labels = append(labels, l)
	}
	if errIter != nil {
		return nil, errIter
	}
	return labels, nil
}

// queryTargetDependenciesLevel contains the values of
// PackageDependencies and Package for the top level of a package, or
// for one of its macro instances.
type queryTargetDependenciesLevel[TReference any] struct {
	dependencies   model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference]
	packageValue   model_core.Message[model_analysis_pb.Package_ValueView, TReference]
	macroInstances map[string]*queryTargetDependenciesLevel[TReference]
}

// lookup the direct dependencies of a target, only requesting the
// values of PackageDependencies and Package for the macro instances
// along the path to the target. If the target does not exist, a
// message that is not set is returned.
//
// TODO: The name of a macro instance is only known once the value of
// Package of its caller is available, so each level of macro nesting
// costs the query a restart per depth of the search. A key per target
// declared by a macro instance that walks the macro instances in a
// computation of its own, like Target, would reduce this to one
// restart per depth, at the cost of a key for each such target.
func (q *queryTargetDependencies[TReference]) lookup(ctx context.Context, targetLabel label.CanonicalLabel) (model_core.Message[model_analysis_pb.TargetDependenciesView, TReference], error) {
	canonicalPackage := targetLabel.GetCanonicalPackage()
	level, ok := q.packages[canonicalPackage]
	if !ok {
		level = &queryTargetDependenciesLevel[TReference]{}
		q.packages[canonicalPackage] = level
	}
	targetName := targetLabel.GetTargetName()
	targetNameStr := targetName.String()
	var targetDependencies model_core.Message[model_analysis_pb.TargetDependenciesView, TReference]
	err := walkMacroInstancesToTarget(ctx, q.analysisReaders, targetName, func(macroInstanceName []string) (model_core.Message[model_analysis_pb.Package_ValueView, TReference], bool, error) {
		if len(macroInstanceName) > 0 {
			nameSuffix := macroInstanceName[len(macroInstanceName)-1]
			child, ok := level.macroInstances[nameSuffix]
			if !ok {
				child = &queryTargetDependenciesLevel[TReference]{}
				if level.macroInstances == nil {
					level.macroInstances = map[string]*queryTargetDependenciesLevel[TReference]{}
				}
				level.macroInstances[nameSuffix] = child
			}
			level = child
		}

		if !level.dependencies.IsSet() {
			level.dependencies = q.e.GetPackageDependenciesValue((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
				SetPackage(canonicalPackage.String()).
				SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...)))
			if !level.dependencies.IsSet() {
				return model_core.Message[model_analysis_pb.Package_ValueView, TReference]{}, false, evaluation.ErrMissingDependency
			}
		}
		var err error
		targetDependencies, err = btree.Find(
			ctx,
			q.analysisReaders.TargetDependencies,
			model_core.Nested(level.dependencies, level.dependencies.Message.GetTargets()),
			targetDependenciesListSummarizer{},
			func(targetDependencies model_analysis_pb.TargetDependenciesView) int {
				return strings.Compare(targetNameStr, targetDependencies.GetTargetName())
			},
			func(summary targetDependenciesListSummary) int {
				return strings.Compare(targetNameStr, summary.firstTargetName)
			},
		)
		if err != nil || targetDependencies.IsSet() {
			return model_core.Message[model_analysis_pb.Package_ValueView, TReference]{}, true, err
		}

		if !level.packageValue.IsSet() {
			level.packageValue = q.e.GetPackageValue((&model_analysis_pb.Package_KeyBuilder{}).
				SetLabel(canonicalPackage.String()).
				SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...)))
			if !level.packageValue.IsSet() {
				return model_core.Message[model_analysis_pb.Package_ValueView, TReference]{}, false, evaluation.ErrMissingDependency
			}
		}
		return level.packageValue, false, nil
	})
	return targetDependencies, err
}

// PackageDependenciesEnvironmentForTesting is used to generate mocks
// for testing ComputePackageDependenciesValue().
type PackageDependenciesEnvironmentForTesting PackageDependenciesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
