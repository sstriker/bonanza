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
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"
)

func (c *baseComputer[TReference, TMetadata]) ComputeQueryResultValue(ctx context.Context, key model_analysis_pb.QueryResult_KeyView, e QueryResultEnvironment[TReference, TMetadata]) (PatchedQueryResultValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)

	canonicalQuery, err := parseRootModuleQuery(e, key.GetQuery())
	if err != nil {
		return PatchedQueryResultValue[TMetadata]{}, err
	}

	queryExpansion := e.GetQueryExpansionValue(newQueryExpansionKey(canonicalQuery, key.GetIncludeImplicitDeps()))
	if !queryExpansion.IsSet() || !gotAnalysisEncoders {
		return PatchedQueryResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	targetLabels := model_core.Nested(queryExpansion, queryExpansion.Message.GetTargetLabels())
	packagesExist := map[label.CanonicalPackage]bool{}
	var errOrder error
	switch key.GetOrder() {
	case model_analysis_pb.QueryResult_LABEL:
	case model_analysis_pb.QueryResult_DEPENDENCIES:
		// The labels in the value of QueryExpansion are
		// sorted. Load all of them, so that they can be put in
		// dependency order. The labels are then provided to
		// buildQueryTargets() as leaves, meaning that their
		// definitions are not obtained through QueryTargets.
		var errIter error
		labels := slices.Collect(c.allTargetLabels(ctx, &analysisEncoders.Readers, targetLabels, &errIter))
		if errIter != nil {
			return PatchedQueryResultValue[TMetadata]{}, errIter
		}
		rootModule, errRootModule := newLabelResolver(e).GetRootModule()
		dependencies, errDependencies := getQueryDependenciesWithinSet(ctx, e, &analysisEncoders.Readers, packagesExist, labels, key.GetIncludeImplicitDeps())
		if errRootModule != nil {
			errOrder = errRootModule
		} else if errDependencies != nil {
			errOrder = errDependencies
		}
		if errOrder == nil {
			labels = orderQueryLabelsByDependencies(
				labels,
				dependencies,
				newBazelLabelComparator(rootModule.ToModuleInstance(nil).GetBareCanonicalRepo()),
			)
		} else if !errors.Is(errOrder, evaluation.ErrMissingDependency) {
			return PatchedQueryResultValue[TMetadata]{}, errOrder
		}
		// If the labels can't be ordered yet, still request
		// their definitions, so that ErrMissingDependency is
		// returned once.
		targetLabels = newTargetLabelLeafViews[TReference](labels)
	default:
		return PatchedQueryResultValue[TMetadata]{}, errors.New("unknown order")
	}

	targets, err := c.buildQueryTargets(
		ctx,
		e,
		analysisEncoders,
		targetLabels,
		key.GetDefinitionDetail(),
		packagesExist,
	)
	if errOrder != nil {
		if err == nil {
			targets.Discard()
		}
		return PatchedQueryResultValue[TMetadata]{}, errOrder
	}
	if err != nil {
		return PatchedQueryResultValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.QueryResult_ValueBuilder{}).SetTargets(btree.BuildAll(targets.Message))
	return model_core.NewPatchedMessage(value, targets.Patcher), nil
}

type getQueryDependenciesWithinSetEnvironment[TReference any] interface {
	getSourceFilePropertiesEnvironment[TReference]
	queryTargetDependenciesEnvironment[TReference]
}

// getQueryDependenciesWithinSet returns the direct dependencies of
// each target in a set that are also part of the set. Unlike
// getQueryDirectDependencies(), it does not fail if dependencies cannot
// be resolved or if the set contains labels of targets that don't
// exist in their package, as these don't affect the order of the set.
// Labels in directories that are not packages, such as .bzl files
// yielded by loadfiles(), are skipped for the same reason.
// packagesExist is used by queryPackageExists(). All values needed are
// requested before returning ErrMissingDependency.
func getQueryDependenciesWithinSet[TReference object.BasicReference](ctx context.Context, e getQueryDependenciesWithinSetEnvironment[TReference], analysisReaders *Readers[TReference], packagesExist map[label.CanonicalPackage]bool, labels []label.CanonicalLabel, includeImplicitDeps bool) (map[label.CanonicalLabel][]label.CanonicalLabel, error) {
	targetDependencies := newQueryTargetDependencies(e, analysisReaders)
	allTargetDependencies := make([]model_core.Message[model_analysis_pb.TargetDependenciesView, TReference], len(labels))
	missingDependencies := false
	for i, l := range labels {
		packageExists, err := queryPackageExists(ctx, e, packagesExist, l.GetCanonicalPackage())
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, err
		}
		if !packageExists {
			continue
		}
		dependencies, err := targetDependencies.lookup(ctx, l)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return nil, fmt.Errorf("failed to obtain direct dependencies of target %#v: %w", l.String(), err)
		}
		allTargetDependencies[i] = dependencies
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}

	set := newLabelSet(labels)
	dependencies := make(map[label.CanonicalLabel][]label.CanonicalLabel, len(labels))
	for i, l := range labels {
		entry := allTargetDependencies[i]
		if !entry.IsSet() {
			continue
		}
		lists := []protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView]{entry.Message.GetExplicitDependencies()}
		if includeImplicitDeps {
			lists = append(lists, entry.Message.GetImplicitDependencies())
		}
		var targetLabels []label.CanonicalLabel
		for _, list := range lists {
			var err error
			targetLabels, err = targetDependencies.appendLabels(ctx, targetLabels, model_core.Nested(entry, list))
			if err != nil {
				return nil, fmt.Errorf("failed to obtain direct dependencies of target %#v: %w", l.String(), err)
			}
		}
		dependencies[l] = slices.DeleteFunc(targetLabels, func(dependency label.CanonicalLabel) bool {
			_, ok := set[dependency]
			return !ok
		})
	}
	return dependencies, nil
}

// newBazelLabelComparator returns a function for comparing labels in
// the same way as Bazel's Label.compareTo(). Bazel orders labels by
// canonical repo name, package path and target name, comparing each of
// them as strings. As the canonical name of the root module's repo is
// the empty string in Bazel, its targets come first.
//
// This differs from label.CanonicalLabel.Compare(), which compares
// package paths by component, and does not treat the root module's
// repo differently.
func newBazelLabelComparator(rootRepo label.CanonicalRepo) func(a, b label.CanonicalLabel) int {
	getRepoName := func(l label.CanonicalLabel) string {
		if repo := l.GetCanonicalRepo(); repo != rootRepo {
			return repo.String()
		}
		return ""
	}
	return func(a, b label.CanonicalLabel) int {
		if cmp := strings.Compare(getRepoName(a), getRepoName(b)); cmp != 0 {
			return cmp
		}
		if cmp := strings.Compare(a.GetCanonicalPackage().GetPackageName(), b.GetCanonicalPackage().GetPackageName()); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.GetTargetName().String(), b.GetTargetName().String())
	}
}

// orderQueryLabelsByDependencies puts a set of labels in dependency
// order, using the procedure of Bazel's --order_output=full. From each
// label in the order of the comparator, a depth-first search is
// performed that follows dependencies on unvisited labels in the order
// of the comparator. The labels are returned in the reverse of the
// order in which the search finishes visiting them. This yields a
// topological order if the dependencies contain no cycles, and an
// order that is a function of the dependencies if they do.
func orderQueryLabelsByDependencies(labels []label.CanonicalLabel, dependencies map[label.CanonicalLabel][]label.CanonicalLabel, compare func(a, b label.CanonicalLabel) int) []label.CanonicalLabel {
	roots := slices.SortedFunc(slices.Values(labels), compare)
	for _, l := range roots {
		slices.SortFunc(dependencies[l], compare)
	}

	// Perform the depth-first search iteratively, as chains of
	// dependencies may be long.
	type stackEntry struct {
		label        label.CanonicalLabel
		dependencies []label.CanonicalLabel
	}
	visited := make(labelSet, len(roots))
	order := make([]label.CanonicalLabel, 0, len(roots))
	var stack []stackEntry
	for _, root := range roots {
		if _, ok := visited[root]; ok {
			continue
		}
		visited[root] = struct{}{}
		stack = append(stack, stackEntry{label: root, dependencies: dependencies[root]})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if len(top.dependencies) == 0 {
				order = append(order, top.label)
				stack = stack[:len(stack)-1]
				continue
			}
			dependency := top.dependencies[0]
			top.dependencies = top.dependencies[1:]
			if _, ok := visited[dependency]; !ok {
				visited[dependency] = struct{}{}
				stack = append(stack, stackEntry{label: dependency, dependencies: dependencies[dependency]})
			}
		}
	}
	slices.Reverse(order)
	return order
}

// QueryResultEnvironmentForTesting is used to generate mocks for
// testing ComputeQueryResultValue().
type QueryResultEnvironmentForTesting QueryResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
