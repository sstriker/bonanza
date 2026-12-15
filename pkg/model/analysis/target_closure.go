package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"

	"golang.org/x/sync/errgroup"
)

// maximumTargetClosureNodeHeight is the maximum height of the node of
// a target that the node of a target depending on it may reference.
// Dependencies whose nodes are higher are cut, meaning that their nodes
// need to be obtained by requesting TargetClosure. This bounds the
// height of nodes, regardless of the depth of the graph.
//
// This value determines the shape of stored values, and is therefore
// part of the format of TargetClosure.
const maximumTargetClosureNodeHeight = 64

// targetClosureEdgeNode is a node of a B-tree of type
// TargetClosureEdgeList that is under construction.
type targetClosureEdgeNode = btree.Node[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView, struct{}]

// newTargetClosureEdgeTreeBuilder creates a B-tree builder for storing
// the edges of a node of type TargetClosureNode.
func (c *baseComputer[TReference, TMetadata]) newTargetClosureEdgeTreeBuilder(ctx context.Context, analysisEncoders *Encoders[TReference], capturer model_core.CreatedObjectCapturer[TMetadata]) btree.Builder[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView, struct{}, TMetadata] {
	return btree.NewBuilder(
		ctx,
		c.btreeOptions(capturer, analysisEncoders),
		btree.Summarizer[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_analysis_pb.TargetClosureEdgeView]{}),
	)
}

// newTargetClosureKey returns the TargetClosure key of a target.
func newTargetClosureKey(l label.CanonicalLabel, includeImplicitDeps bool) *model_analysis_pb.TargetClosure_KeyBuilder {
	return (&model_analysis_pb.TargetClosure_KeyBuilder{}).
		SetLabel(l.String()).
		SetIncludeImplicitDeps(includeImplicitDeps)
}

// sortedUniqueLabels sorts a list of labels in the order defined by
// label.CanonicalLabel.Compare(), and removes duplicates.
func sortedUniqueLabels(labels []label.CanonicalLabel) []label.CanonicalLabel {
	slices.SortFunc(labels, func(a, b label.CanonicalLabel) int { return a.Compare(b) })
	return slices.CompactFunc(labels, func(a, b label.CanonicalLabel) bool { return a.Compare(b) == 0 })
}

// hasQueryDirectDependencies returns whether a target has direct
// dependencies, as stored in the PackageDependencies value of its
// package. It fails in the same cases as
// lookupQueryDirectDependencies(), except that it does not parse the
// labels of the dependencies.
func hasQueryDirectDependencies[TReference any](ctx context.Context, analysisReaders *Readers[TReference], packageDependencies model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference], l label.CanonicalLabel, includeImplicitDeps bool) (bool, error) {
	targetDependencies, err := lookupTargetDependencies(ctx, analysisReaders, packageDependencies, l.GetTargetName())
	if err != nil {
		return false, fmt.Errorf("failed to obtain direct dependencies of target %#v: %w", l.String(), err)
	}
	if !targetDependencies.IsSet() {
		return false, fmt.Errorf("target %#v does not exist", l.String())
	}
	for unresolvedDependency := range targetDependencies.Message.GetUnresolvedDependencies().Values() {
		if includeImplicitDeps || !unresolvedDependency.GetIsImplicit() {
			return false, fmt.Errorf("failed to obtain direct dependencies of target %#v: %s", l.String(), unresolvedDependency.GetMessage())
		}
	}
	return targetDependencies.Message.GetExplicitDependencies().Len() > 0 ||
		(includeImplicitDeps && targetDependencies.Message.GetImplicitDependencies().Len() > 0), nil
}

func (c *baseComputer[TReference, TMetadata]) ComputeTargetClosureValue(ctx context.Context, key model_analysis_pb.TargetClosure_KeyView, e TargetClosureEnvironment[TReference, TMetadata]) (PatchedTargetClosureValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	targetLabel, err := label.NewCanonicalLabel(key.GetLabel())
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}
	includeImplicitDeps := key.GetIncludeImplicitDeps()
	targetPackageDependencies := e.GetPackageDependenciesValue((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
		SetPackage(targetLabel.GetCanonicalPackage().String()))
	if !gotAnalysisEncoders || !targetPackageDependencies.IsSet() {
		return PatchedTargetClosureValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers
	dependencies, err := lookupQueryDirectDependencies(ctx, analysisReaders, targetPackageDependencies, targetLabel, includeImplicitDeps)
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}
	if len(dependencies) == 0 {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.TargetClosure_ValueBuilder{}), nil
	}
	dependencies = sortedUniqueLabels(dependencies)

	// Request the tables of the packages of all dependencies, to
	// determine which of them have dependencies of their own.
	packageDependencies := map[label.CanonicalPackage]model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference]{}
	missingDependencies := false
	for _, dependency := range dependencies {
		canonicalPackage := dependency.GetCanonicalPackage()
		if _, ok := packageDependencies[canonicalPackage]; ok {
			continue
		}
		value := e.GetPackageDependenciesValue((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
			SetPackage(canonicalPackage.String()))
		if !value.IsSet() {
			missingDependencies = true
		}
		packageDependencies[canonicalPackage] = value
	}
	if missingDependencies {
		return PatchedTargetClosureValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Request the closures of dependencies that have dependencies.
	// Dependencies whose dependencies cannot be obtained are cut,
	// so that the error is only reported if the closure of the
	// dependency is actually needed.
	type child struct {
		label       label.CanonicalLabel
		isLeaf      bool
		isCut       bool
		closureNode model_core.Message[model_core_pb.DecodableReferenceView, TReference]
	}
	children := make([]child, 0, len(dependencies))
	for _, dependency := range dependencies {
		hasDependencies, err := hasQueryDirectDependencies(ctx, analysisReaders, packageDependencies[dependency.GetCanonicalPackage()], dependency, includeImplicitDeps)
		if err != nil {
			children = append(children, child{label: dependency, isCut: true})
			continue
		}
		if !hasDependencies {
			children = append(children, child{label: dependency, isLeaf: true})
			continue
		}
		closure := e.GetTargetClosureValue(newTargetClosureKey(dependency, includeImplicitDeps))
		if !closure.IsSet() {
			missingDependencies = true
			continue
		}
		children = append(children, child{
			label:       dependency,
			isLeaf:      !closure.Message.GetNodeReference().IsSet(),
			closureNode: model_core.Nested(closure, closure.Message.GetNodeReference()),
		})
	}
	if missingDependencies {
		return PatchedTargetClosureValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	treeBuilder := c.newTargetClosureEdgeTreeBuilder(ctx, analysisEncoders, e)
	defer treeBuilder.Discard()
	for _, child := range children {
		edge := (&model_analysis_pb.TargetClosureEdgeBuilder{}).SetLabel(child.label.String())
		patcher := model_core.NewReferencePatcher[TMetadata]()
		switch {
		case child.isLeaf:
			edge.SetLeaf((&wellknown.EmptyBuilder{}).Build())
		case child.isCut:
			edge.SetCut((&wellknown.EmptyBuilder{}).Build())
		default:
			reference, err := model_core.FlattenDecodableReference(child.closureNode)
			if err != nil {
				return PatchedTargetClosureValue[TMetadata]{}, fmt.Errorf("invalid node reference of target %#v: %w", child.label.String(), err)
			}
			if reference.Value.GetHeight() > maximumTargetClosureNodeHeight {
				edge.SetCut((&wellknown.EmptyBuilder{}).Build())
			} else {
				edge.SetNodeReference(model_core.Patch(e, child.closureNode).Merge(patcher))
			}
		}
		if err := treeBuilder.PushChild(
			model_core.NewPatchedMessage(
				btree.NewLeaf[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView](edge.Build(), struct{}{}),
				patcher,
			),
		); err != nil {
			return PatchedTargetClosureValue[TMetadata]{}, err
		}
	}
	edges, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}

	createdNode, err := model_core.MarshalAndEncodeDeterministic(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetClosureNodeBuilder{}).SetEdges(btree.BuildAll(edges.Message)),
			edges.Patcher,
		),
		c.referenceFormat,
		analysisEncoders.Encoder,
	)
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	nodeReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdNode, e)
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetClosure_ValueBuilder{}).SetNodeReference(nodeReference.Build()),
		patcher,
	), nil
}

// targetClosureWalkEnvironment contains the functions that
// walkTargetClosure() needs to obtain nodes of targets, and the direct
// dependencies of targets whose closures can't be computed.
type targetClosureWalkEnvironment[TReference any] interface {
	evaluation.CyclicDependencyTolerator
	PackageDependenciesValueGetter[TReference]
	TargetClosureValueGetter[TReference]
}

// targetClosureWalkItem is a target that the walk has reached. Its
// dependencies are obtained from the node of the target if available.
// Otherwise its closure needs to be requested.
type targetClosureWalkItem[TReference any] struct {
	label  label.CanonicalLabel
	isLeaf bool
	node   model_core.Message[model_core_pb.DecodableReferenceView, TReference]
}

// targetClosureWalkConcurrency is the maximum number of nodes that
// walkTargetClosure() reads concurrently.
const targetClosureWalkConcurrency = 32

// walkTargetClosure computes the transitive closure of the
// dependencies of a set of targets by reading the nodes yielded by
// TargetClosure, level by level. If visitDependencies is not nil, it
// is called for every target that is reached, with the labels of its
// direct dependencies.
//
// Nodes are objects, meaning that reading them does not cause the walk
// to restart. TargetClosure is only requested for the targets the walk
// starts with, and for dependencies that are cut. If the closure of a
// target can't be computed because it takes part in or depends on a
// cycle, the direct dependencies of the target are obtained from its
// table instead, and the walk continues from there. As the walk keeps
// track of the labels it has seen, it ends on any graph.
func (c *baseComputer[TReference, TMetadata]) walkTargetClosure(ctx context.Context, e targetClosureWalkEnvironment[TReference], analysisReaders *Readers[TReference], labels []label.CanonicalLabel, includeImplicitDeps bool, visitDependencies func(l label.CanonicalLabel, dependencies []label.CanonicalLabel)) (labelSet, error) {
	seen := newLabelSet(labels)
	var unresolved []label.CanonicalLabel
	for l := range seen {
		unresolved = append(unresolved, l)
	}
	var frontier []targetClosureWalkItem[TReference]
	missingDependencies := false
	for len(unresolved) > 0 || len(frontier) > 0 {
		// Request the closures of targets whose nodes are not
		// referenced by the nodes that led to them.
		var cyclic []label.CanonicalLabel
		for _, l := range unresolved {
			var closure model_core.Message[model_analysis_pb.TargetClosure_ValueView, TReference]
			if e.ToleratingCyclicDependencies(func() {
				closure = e.GetTargetClosureValue(newTargetClosureKey(l, includeImplicitDeps))
			}) {
				cyclic = append(cyclic, l)
			} else if !closure.IsSet() {
				missingDependencies = true
			} else {
				frontier = append(frontier, targetClosureWalkItem[TReference]{
					label:  l,
					isLeaf: !closure.Message.GetNodeReference().IsSet(),
					node:   model_core.Nested(closure, closure.Message.GetNodeReference()),
				})
			}
		}
		unresolved = unresolved[:0]

		// Continue from the direct dependencies of targets whose
		// closures take part in or depend on a cycle.
		if len(cyclic) > 0 {
			dependencies, err := c.getQueryDirectDependencies(ctx, e, analysisReaders, cyclic, includeImplicitDeps)
			if err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return nil, err
				}
				missingDependencies = true
			} else {
				for _, l := range cyclic {
					if visitDependencies != nil {
						visitDependencies(l, dependencies[l])
					}
					for _, dependency := range dependencies[l] {
						if _, ok := seen[dependency]; !ok {
							seen[dependency] = struct{}{}
							unresolved = append(unresolved, dependency)
						}
					}
				}
			}
		}

		// Read the nodes of the current level concurrently.
		edges := make([][]model_core.Message[model_analysis_pb.TargetClosureEdgeView, TReference], len(frontier))
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(targetClosureWalkConcurrency)
		for i, item := range frontier {
			if item.isLeaf {
				continue
			}
			group.Go(func() error {
				node, err := model_parser.Dereference(groupCtx, analysisReaders.TargetClosureNode, item.node)
				if err != nil {
					return fmt.Errorf("failed to read node of target %#v: %w", item.label.String(), err)
				}
				var errIter error
				for edge := range btree.AllLeaves(
					groupCtx,
					analysisReaders.TargetClosureEdge,
					model_core.Nested(node, node.Message.GetEdges()),
					&errIter,
				) {
					edges[i] = append(edges[i], edge)
				}
				if errIter != nil {
					return fmt.Errorf("failed to read edges of node of target %#v: %w", item.label.String(), errIter)
				}
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}

		var newFrontier []targetClosureWalkItem[TReference]
		for i, item := range frontier {
			var dependencies []label.CanonicalLabel
			for _, edge := range edges[i] {
				dependency, err := label.NewCanonicalLabel(edge.Message.GetLabel())
				if err != nil {
					return nil, fmt.Errorf("invalid label %#v in node of target %#v: %w", edge.Message.GetLabel(), item.label.String(), err)
				}
				if visitDependencies != nil {
					dependencies = append(dependencies, dependency)
				}
				if _, ok := seen[dependency]; ok {
					continue
				}
				seen[dependency] = struct{}{}
				switch edge.Message.WhichChild() {
				case model_analysis_pb.TargetClosureEdge_Leaf_case:
					newFrontier = append(newFrontier, targetClosureWalkItem[TReference]{label: dependency, isLeaf: true})
				case model_analysis_pb.TargetClosureEdge_NodeReference_case:
					newFrontier = append(newFrontier, targetClosureWalkItem[TReference]{
						label: dependency,
						node:  model_core.Nested(edge, edge.Message.GetNodeReference()),
					})
				case model_analysis_pb.TargetClosureEdge_Cut_case:
					unresolved = append(unresolved, dependency)
				default:
					return nil, fmt.Errorf("invalid edge for %#v in node of target %#v", edge.Message.GetLabel(), item.label.String())
				}
			}
			if visitDependencies != nil {
				visitDependencies(item.label, dependencies)
			}
		}
		frontier = newFrontier
	}
	if missingDependencies {
		return nil, evaluation.ErrMissingDependency
	}
	return seen, nil
}

// TargetClosureEnvironmentForTesting is used to generate mocks for
// testing ComputeTargetClosureValue().
type TargetClosureEnvironmentForTesting TargetClosureEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
