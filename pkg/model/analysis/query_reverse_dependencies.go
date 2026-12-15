package analysis

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

// reverseDependenciesListSummary is the native representation of the
// summary of a B-tree of type ReverseDependenciesList: the label of the
// first target contained in it.
type reverseDependenciesListSummary struct {
	firstLabel string
}

// reverseDependenciesListSummarizer is the summarizer of B-trees of
// type ReverseDependenciesList.
type reverseDependenciesListSummarizer struct{}

var _ btree.Summarizer[model_analysis_pb.ReverseDependenciesView, model_analysis_pb.ReverseDependenciesListSummaryView, reverseDependenciesListSummary] = reverseDependenciesListSummarizer{}

func (reverseDependenciesListSummarizer) Combine(children []reverseDependenciesListSummary) (reverseDependenciesListSummary, error) {
	return children[0], nil
}

func (reverseDependenciesListSummarizer) Build(summary reverseDependenciesListSummary) protorecord.Built[model_analysis_pb.ReverseDependenciesListSummaryView] {
	return (&model_analysis_pb.ReverseDependenciesListSummaryBuilder{}).
		SetFirstLabel(summary.firstLabel).
		Build()
}

func (reverseDependenciesListSummarizer) LeafFromView(leaf model_analysis_pb.ReverseDependenciesView) (reverseDependenciesListSummary, error) {
	return reverseDependenciesListSummary{firstLabel: leaf.GetLabel()}, nil
}

func (reverseDependenciesListSummarizer) ParentFromView(summary model_analysis_pb.ReverseDependenciesListSummaryView) (reverseDependenciesListSummary, error) {
	return reverseDependenciesListSummary{firstLabel: summary.GetFirstLabel()}, nil
}

// newQueryReverseDependenciesKey returns the QueryReverseDependencies
// key that needs to be requested to obtain the reverse dependencies
// within a universe.
func newQueryReverseDependenciesKey(universe label.Query[label.CanonicalTargetPattern], includeImplicitDeps bool) *model_analysis_pb.QueryReverseDependencies_KeyBuilder {
	return (&model_analysis_pb.QueryReverseDependencies_KeyBuilder{}).
		SetUniverse(label.QueryToString(universe)).
		SetIncludeImplicitDeps(includeImplicitDeps)
}

func (c *baseComputer[TReference, TMetadata]) ComputeQueryReverseDependenciesValue(ctx context.Context, key model_analysis_pb.QueryReverseDependencies_KeyView, e QueryReverseDependenciesEnvironment[TReference, TMetadata]) (PatchedQueryReverseDependenciesValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)

	universe, err := label.NewQuery(key.GetUniverse(), label.NewCanonicalTargetPattern)
	if err != nil {
		return PatchedQueryReverseDependenciesValue[TMetadata]{}, fmt.Errorf("invalid universe: %w", err)
	}
	if !gotAnalysisEncoders {
		return PatchedQueryReverseDependenciesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers
	includeImplicitDeps := key.GetIncludeImplicitDeps()
	universeLabels, err := c.getQueryLabels(ctx, e, analysisReaders, universe, includeImplicitDeps)
	if err != nil {
		return PatchedQueryReverseDependenciesValue[TMetadata]{}, err
	}

	// The search visits every target in the closure of the
	// universe once, meaning that the reverse dependencies can be
	// collected while searching.
	reverseDependencies := map[label.CanonicalLabel][]string{}
	closure, err := c.queryDeps(ctx, e, analysisReaders, universeLabels, nil, includeImplicitDeps, func(l label.CanonicalLabel, dependencies []label.CanonicalLabel) {
		for _, dependency := range dependencies {
			reverseDependencies[dependency] = append(reverseDependencies[dependency], l.String())
		}
	})
	if err != nil {
		return PatchedQueryReverseDependenciesValue[TMetadata]{}, err
	}

	labels := make([]string, 0, len(closure))
	labelsByString := make(map[string]label.CanonicalLabel, len(closure))
	for l := range closure {
		labelStr := l.String()
		labels = append(labels, labelStr)
		labelsByString[labelStr] = l
	}
	slices.Sort(labels)

	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e, analysisEncoders),
		btree.Summarizer[model_analysis_pb.ReverseDependenciesView, model_analysis_pb.ReverseDependenciesListSummaryView, reverseDependenciesListSummary](reverseDependenciesListSummarizer{}),
	)
	defer treeBuilder.Discard()
	for _, labelStr := range labels {
		targetReverseDependencies := reverseDependencies[labelsByString[labelStr]]
		slices.Sort(targetReverseDependencies)
		if err := treeBuilder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.ReverseDependenciesBuilder{}).
					SetLabel(labelStr).
					SetReverseDependencies(protorecord.BuildRepeatedString(targetReverseDependencies...)).
					Build(),
			),
			reverseDependenciesListSummary{firstLabel: labelStr},
		); err != nil {
			return PatchedQueryReverseDependenciesValue[TMetadata]{}, err
		}
	}
	targets, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedQueryReverseDependenciesValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.QueryReverseDependencies_ValueBuilder{}).SetTargets(btree.BuildAll(targets.Message))
	return model_core.NewPatchedMessage(value, targets.Patcher), nil
}

// lookupReverseDependencies looks up the targets that depend on a
// target directly in the value of QueryReverseDependencies of a
// universe. If the target is not part of the closure of the universe,
// a message that is not set is returned.
func lookupReverseDependencies[TReference any](
	ctx context.Context,
	analysisReaders *Readers[TReference],
	reverseDependencies model_core.Message[model_analysis_pb.QueryReverseDependencies_ValueView, TReference],
	l label.CanonicalLabel,
) (model_core.Message[model_analysis_pb.ReverseDependenciesView, TReference], error) {
	labelStr := l.String()
	return btree.Find(
		ctx,
		analysisReaders.ReverseDependencies,
		model_core.Nested(reverseDependencies, reverseDependencies.Message.GetTargets()),
		reverseDependenciesListSummarizer{},
		func(entry model_analysis_pb.ReverseDependenciesView) int {
			return strings.Compare(labelStr, entry.GetLabel())
		},
		func(summary reverseDependenciesListSummary) int {
			return strings.Compare(labelStr, summary.firstLabel)
		},
	)
}

// QueryReverseDependenciesEnvironmentForTesting is used to generate
// mocks for testing ComputeQueryReverseDependenciesValue().
type QueryReverseDependenciesEnvironmentForTesting QueryReverseDependenciesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
