package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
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
		rootRepo, err := getRootModuleRepo(e)
		if err != nil {
			return PatchedQueryResultValue[TMetadata]{}, err
		}
		dependencies, err := getQueryDependenciesWithinSet(ctx, e, &analysisEncoders.Readers, labels, key.GetIncludeImplicitDeps())
		if err != nil {
			return PatchedQueryResultValue[TMetadata]{}, err
		}
		targetLabels = newTargetLabelLeafViews[TReference](
			orderQueryLabelsByDependencies(labels, dependencies, newBazelLabelComparator(rootRepo)),
		)
	default:
		return PatchedQueryResultValue[TMetadata]{}, errors.New("unknown order")
	}

	targets, err := c.buildQueryTargets(
		ctx,
		e,
		analysisEncoders,
		targetLabels,
		key.GetDefinitionDetail(),
	)
	if err != nil {
		return PatchedQueryResultValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.QueryResult_ValueBuilder{}).SetTargets(btree.BuildAll(targets.Message))
	if errs := queryExpansion.Message.GetErrors(); errs.Len() > 0 {
		// Errors are sorted and free of duplicates already.
		queryErrors := queryErrors{}
		queryErrors.addAll(errs)
		value.SetErrors(queryErrors.build())
	}
	return model_core.NewPatchedMessage(value, targets.Patcher), nil
}

// getRootModuleRepo returns the canonical name of the repo of the root
// module.
func getRootModuleRepo[TReference any](e labelResolverEnvironment[TReference]) (label.CanonicalRepo, error) {
	rootModule, err := newLabelResolver(e).GetRootModule()
	if err != nil {
		return label.CanonicalRepo{}, err
	}
	return rootModule.ToModuleInstance(nil).GetBareCanonicalRepo(), nil
}

// getQueryDependenciesWithinSet returns the direct dependencies of
// each target in a set that are also part of the set. Unlike
// getQueryDirectDependencies(), it does not fail if dependencies cannot
// be resolved or if the set contains labels of targets that don't
// exist, as these don't affect the order of the set.
func getQueryDependenciesWithinSet[TReference any](ctx context.Context, e PackageDependenciesValueGetter[TReference], analysisReaders *Readers[TReference], labels []label.CanonicalLabel, includeImplicitDeps bool) (map[label.CanonicalLabel][]label.CanonicalLabel, error) {
	packageDependencies, err := getQueryPackageDependencies(strictQueryDependenciesEnvironment[TReference]{e}, labels)
	if err != nil {
		return nil, err
	}

	set := newLabelSet(labels)
	dependencies := make(map[label.CanonicalLabel][]label.CanonicalLabel, len(labels))
	for _, l := range labels {
		targetDependencies, err := lookupTargetDependencies(ctx, analysisReaders, packageDependencies[l.GetCanonicalPackage()], l.GetTargetName())
		if err != nil {
			return nil, fmt.Errorf("failed to obtain direct dependencies of target %#v: %w", l.String(), err)
		}
		if !targetDependencies.IsSet() {
			continue
		}
		targetLabels, err := appendQueryLabels(nil, targetDependencies.Message.GetExplicitDependencies())
		if err != nil {
			return nil, fmt.Errorf("failed to obtain direct dependencies of target %#v: %w", l.String(), err)
		}
		if includeImplicitDeps {
			targetLabels, err = appendQueryLabels(targetLabels, targetDependencies.Message.GetImplicitDependencies())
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
		if cmp := strings.Compare(a.GetCanonicalPackage().GetPackagePath(), b.GetCanonicalPackage().GetPackagePath()); cmp != 0 {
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

// strictQueryDependenciesEnvironment provides the environment that is
// needed by getQueryPackageDependencies() on top of an environment
// that does not tolerate failures of keys. Failures are never
// tolerated, and are returned as is.
type strictQueryDependenciesEnvironment[TReference any] struct {
	PackageDependenciesValueGetter[TReference]
}

func (e strictQueryDependenciesEnvironment[TReference]) GetPackageDependenciesValueTolerantly(key *model_analysis_pb.PackageDependencies_KeyBuilder) (model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference], error) {
	return e.GetPackageDependenciesValue(key), nil
}

func (strictQueryDependenciesEnvironment[TReference]) reportQueryFailure(subject string, err error) {
	panic("failures of keys are never tolerated")
}

func (strictQueryDependenciesEnvironment[TReference]) tolerateQueryError(subject string, err error) error {
	return err
}
