package analysis

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	"bonanza.build/pkg/storage/object"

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

// targetClosureEdgesEnvironment contains the functions that
// getTargetClosureEdges() needs to obtain the nodes of targets.
type targetClosureEdgesEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]
	PackageDependenciesValueGetter[TReference]
	TargetClosureValueGetter[TReference]
}

// getPackageDependenciesOfTargets requests the PackageDependencies
// values of the packages of a list of targets. All values are requested
// before returning ErrMissingDependency.
func getPackageDependenciesOfTargets[TReference any](e PackageDependenciesValueGetter[TReference], labels []label.CanonicalLabel) (map[label.CanonicalPackage]model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference], error) {
	packageDependencies := map[label.CanonicalPackage]model_core.Message[model_analysis_pb.PackageDependencies_ValueView, TReference]{}
	missingDependencies := false
	for _, l := range labels {
		canonicalPackage := l.GetCanonicalPackage()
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
		return nil, evaluation.ErrMissingDependency
	}
	return packageDependencies, nil
}

// getTargetClosureEdges returns the edges of a node to a list of
// targets. The tables of the packages of all targets are requested to
// determine which of them have dependencies. Then the closures of
// those are requested. All requests are made before returning
// ErrMissingDependency.
//
// Targets whose dependencies cannot be obtained are cut, so that the
// error is only reported if the closure of the target is actually
// needed.
func getTargetClosureEdges[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, e targetClosureEdgesEnvironment[TReference, TMetadata], analysisReaders *Readers[TReference], labels []label.CanonicalLabel, includeImplicitDeps bool) ([]model_core.PatchedMessage[targetClosureEdgeNode, TMetadata], error) {
	packageDependencies, err := getPackageDependenciesOfTargets(e, labels)
	if err != nil {
		return nil, err
	}
	missingDependencies := false

	edges := make([]model_core.PatchedMessage[targetClosureEdgeNode, TMetadata], 0, len(labels))
	for _, l := range labels {
		edge := (&model_analysis_pb.TargetClosureEdgeBuilder{}).SetLabel(l.String())
		patcher := model_core.NewReferencePatcher[TMetadata]()
		if hasDependencies, err := hasQueryDirectDependencies(ctx, analysisReaders, packageDependencies[l.GetCanonicalPackage()], l, includeImplicitDeps); err != nil {
			edge.SetCut((&wellknown.EmptyBuilder{}).Build())
		} else if !hasDependencies {
			edge.SetLeaf((&wellknown.EmptyBuilder{}).Build())
		} else if closure := e.GetTargetClosureValue(newTargetClosureKey(l, includeImplicitDeps)); !closure.IsSet() {
			missingDependencies = true
			continue
		} else if !closure.Message.GetNodeReference().IsSet() {
			edge.SetLeaf((&wellknown.EmptyBuilder{}).Build())
		} else {
			closureNode := model_core.Nested(closure, closure.Message.GetNodeReference())
			reference, err := model_core.FlattenDecodableReference(closureNode)
			if err != nil {
				return nil, fmt.Errorf("invalid node reference of target %#v: %w", l.String(), err)
			}
			if reference.Value.GetHeight() > maximumTargetClosureNodeHeight {
				edge.SetCut((&wellknown.EmptyBuilder{}).Build())
			} else {
				edge.SetNodeReference(model_core.Patch(e, closureNode).Merge(patcher))
			}
		}
		edges = append(edges, model_core.NewPatchedMessage(
			btree.NewLeaf[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView](edge.Build(), struct{}{}),
			patcher,
		))
	}
	if missingDependencies {
		for _, edge := range edges {
			edge.Discard()
		}
		return nil, evaluation.ErrMissingDependency
	}
	return edges, nil
}

// newTargetClosureNode creates an object of type TargetClosureNode
// containing a list of edges, and returns a reference to it.
func (c *baseComputer[TReference, TMetadata]) newTargetClosureNode(ctx context.Context, e model_core.CreatedObjectCapturer[TMetadata], analysisEncoders *Encoders[TReference], edges []model_core.PatchedMessage[targetClosureEdgeNode, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata], error) {
	treeBuilder := c.newTargetClosureEdgeTreeBuilder(ctx, analysisEncoders, e)
	defer treeBuilder.Discard()
	for i, edge := range edges {
		if err := treeBuilder.PushChild(edge); err != nil {
			for _, remaining := range edges[i+1:] {
				remaining.Discard()
			}
			return model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata]{}, err
		}
	}
	list, err := treeBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata]{}, err
	}
	createdNode, err := model_core.MarshalAndEncodeDeterministic(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.TargetClosureNodeBuilder{}).SetEdges(btree.BuildAll(list.Message)),
			list.Patcher,
		),
		c.referenceFormat,
		analysisEncoders.Encoder,
	)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata]{}, err
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	nodeReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdNode, e)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(nodeReference.Build(), patcher), nil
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

	edges, err := getTargetClosureEdges(ctx, e, analysisReaders, sortedUniqueLabels(dependencies), includeImplicitDeps)
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}
	nodeReference, err := c.newTargetClosureNode(ctx, e, analysisEncoders, edges)
	if err != nil {
		return PatchedTargetClosureValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetClosure_ValueBuilder{}).SetNodeReference(nodeReference.Message),
		nodeReference.Patcher,
	), nil
}

// newTargetSetClosureKey returns the TargetSetClosure key of an object
// containing labels of targets.
func newTargetSetClosureKey[TMetadata model_core.ReferenceMetadata](targetLabelsReference model_core.PatchedMessage[protorecord.Built[model_core_pb.DecodableReferenceView], TMetadata], includeImplicitDeps bool) model_core.PatchedMessage[*model_analysis_pb.TargetSetClosure_KeyBuilder, TMetadata] {
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetSetClosure_KeyBuilder{}).
			SetTargetLabelsReference(targetLabelsReference.Message).
			SetIncludeImplicitDeps(includeImplicitDeps),
		targetLabelsReference.Patcher,
	)
}

func (c *baseComputer[TReference, TMetadata]) ComputeTargetSetClosureValue(ctx context.Context, key model_core.Message[model_analysis_pb.TargetSetClosure_KeyView, TReference], e TargetSetClosureEnvironment[TReference, TMetadata]) (PatchedTargetSetClosureValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	if !gotAnalysisEncoders {
		return PatchedTargetSetClosureValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers
	includeImplicitDeps := key.Message.GetIncludeImplicitDeps()
	targetLabels, err := model_parser.DereferenceList(
		ctx,
		analysisReaders.TargetLabel,
		model_core.Nested(key, key.Message.GetTargetLabelsReference()),
		/* requireNonEmpty = */ true,
	)
	if err != nil {
		return PatchedTargetSetClosureValue[TMetadata]{}, err
	}

	// Labels stored in the list itself become edges to the nodes of
	// the targets. Child objects become edges to the nodes of the
	// subsets of targets they contain.
	var labels []label.CanonicalLabel
	var subsets []model_core.PatchedMessage[targetClosureEdgeNode, TMetadata]
	missingDependencies := false
	for i, targetLabel := range targetLabels.Message.All() {
		switch targetLabel.WhichLevel() {
		case model_core_btree_pb.Node_Leaf_case:
			l, err := label.NewCanonicalLabel(targetLabel.GetLeaf().GetValue())
			if err != nil {
				return PatchedTargetSetClosureValue[TMetadata]{}, fmt.Errorf("invalid target label %#v: %w", targetLabel.GetLeaf().GetValue(), err)
			}
			labels = append(labels, l)
		case model_core_btree_pb.Node_Parent_case:
			subset := e.GetTargetSetClosureValue(newTargetSetClosureKey(
				model_core.Patch(e, model_core.Nested(targetLabels, targetLabel.GetParent().GetReference())),
				includeImplicitDeps,
			))
			if !subset.IsSet() {
				missingDependencies = true
				continue
			}
			patchedNodeReference := model_core.Patch(e, model_core.Nested(subset, subset.Message.GetNodeReference()))
			subsets = append(subsets, model_core.NewPatchedMessage(
				btree.NewLeaf[model_analysis_pb.TargetClosureEdgeView, wellknown.EmptyView](
					(&model_analysis_pb.TargetClosureEdgeBuilder{}).
						SetSetNodeReference(patchedNodeReference.Message).
						Build(),
					struct{}{},
				),
				patchedNodeReference.Patcher,
			))
		default:
			return PatchedTargetSetClosureValue[TMetadata]{}, fmt.Errorf("invalid level type for target label at index %d", i)
		}
	}
	edges, err := getTargetClosureEdges(ctx, e, analysisReaders, labels, includeImplicitDeps)
	if err != nil || missingDependencies {
		for _, subset := range subsets {
			subset.Discard()
		}
		if err == nil {
			for _, edge := range edges {
				edge.Discard()
			}
			err = evaluation.ErrMissingDependency
		}
		return PatchedTargetSetClosureValue[TMetadata]{}, err
	}
	nodeReference, err := c.newTargetClosureNode(ctx, e, analysisEncoders, append(edges, subsets...))
	if err != nil {
		return PatchedTargetSetClosureValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TargetSetClosure_ValueBuilder{}).SetNodeReference(nodeReference.Message),
		nodeReference.Patcher,
	), nil
}

// targetClosureWalkEnvironment contains the functions that
// walkTargetClosure() needs to obtain nodes of targets, and the direct
// dependencies of targets whose closures can't be computed.
type targetClosureWalkEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]
	evaluation.CyclicDependencyTolerator
	PackageDependenciesValueGetter[TReference]
	TargetClosureValueGetter[TReference]
	TargetSetClosureValueGetter[TReference, TMetadata]
}

// targetClosureWalkItem is a node that the walk has reached: either the
// node of a target, or a node of a set of targets. The node of a target
// is not set if the target has no dependencies.
type targetClosureWalkItem[TReference any] struct {
	label  label.CanonicalLabel
	isLeaf bool
	isSet  bool
	node   model_core.Message[model_core_pb.DecodableReferenceView, TReference]
}

// targetClosureWalkConcurrency is the maximum number of nodes that
// walkTargetClosure() reads concurrently.
const targetClosureWalkConcurrency = 32

// walkTargetClosure computes the transitive closure of the
// dependencies of a set of targets by reading the nodes yielded by
// TargetSetClosure and TargetClosure, level by level. The set of
// targets is provided as a B-tree of labels, as stored in the value of
// QueryExpansion. If visitDependencies is not nil, it is called for
// every target that is reached, with the labels of its direct
// dependencies.
//
// Nodes are objects, meaning that reading them does not cause the walk
// to restart. TargetSetClosure is requested for the objects of the
// B-tree of labels, and TargetClosure for the labels stored in the
// B-tree itself and for dependencies that are cut. If a closure can't
// be computed because it takes part in or depends on a cycle, the walk
// continues from the labels in the object of the set, or the direct
// dependencies of the target in its table, requesting the closures of
// those that have dependencies of their own. As the walk keeps track of
// the labels it has seen, it ends on any graph.
func (c *baseComputer[TReference, TMetadata]) walkTargetClosure(ctx context.Context, e targetClosureWalkEnvironment[TReference, TMetadata], analysisReaders *Readers[TReference], targetLabels model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView], TReference], includeImplicitDeps bool, visitDependencies func(l label.CanonicalLabel, dependencies []label.CanonicalLabel)) (labelSet, error) {
	seen := labelSet{}
	var unresolved []label.CanonicalLabel
	var unresolvedSets []model_core.Message[model_core_pb.DecodableReferenceView, TReference]
	addTargetLabels := func(targetLabels model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView], TReference]) error {
		for i, targetLabel := range targetLabels.Message.All() {
			switch targetLabel.WhichLevel() {
			case model_core_btree_pb.Node_Leaf_case:
				l, err := label.NewCanonicalLabel(targetLabel.GetLeaf().GetValue())
				if err != nil {
					return fmt.Errorf("invalid target label %#v: %w", targetLabel.GetLeaf().GetValue(), err)
				}
				if _, ok := seen[l]; !ok {
					seen[l] = struct{}{}
					unresolved = append(unresolved, l)
				}
			case model_core_btree_pb.Node_Parent_case:
				unresolvedSets = append(unresolvedSets, model_core.Nested(targetLabels, targetLabel.GetParent().GetReference()))
			default:
				return fmt.Errorf("invalid level type for target label at index %d", i)
			}
		}
		return nil
	}
	if err := addTargetLabels(targetLabels); err != nil {
		return nil, err
	}

	var frontier []targetClosureWalkItem[TReference]
	missingDependencies := false
	requestedClosures, requestedSets, cyclicClosures, nodesRead, levels := 0, 0, 0, 0, 0 // MEASUREMENT ONLY.
	for len(unresolved) > 0 || len(unresolvedSets) > 0 || len(frontier) > 0 {
		levels++                                                                                                // MEASUREMENT ONLY.
		requestedClosures, requestedSets = requestedClosures+len(unresolved), requestedSets+len(unresolvedSets) // MEASUREMENT ONLY.
		// Request the closures of sets of targets. If a set
		// takes part in or depends on a cycle, continue from
		// the labels it contains.
		sets := unresolvedSets
		unresolvedSets = nil
		for _, set := range sets {
			var closure model_core.Message[model_analysis_pb.TargetSetClosure_ValueView, TReference]
			if e.ToleratingCyclicDependencies(func() {
				closure = e.GetTargetSetClosureValue(newTargetSetClosureKey(model_core.Patch(e, set), includeImplicitDeps))
			}) {
				targetLabels, err := model_parser.DereferenceList(ctx, analysisReaders.TargetLabel, set /* requireNonEmpty = */, true)
				if err != nil {
					return nil, err
				}
				if err := addTargetLabels(targetLabels); err != nil {
					return nil, err
				}
			} else if !closure.IsSet() {
				missingDependencies = true
			} else {
				frontier = append(frontier, targetClosureWalkItem[TReference]{
					isSet: true,
					node:  model_core.Nested(closure, closure.Message.GetNodeReference()),
				})
			}
		}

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
		cyclicClosures += len(cyclic) // MEASUREMENT ONLY.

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
				var newDependencies []label.CanonicalLabel
				for _, l := range cyclic {
					if visitDependencies != nil {
						visitDependencies(l, dependencies[l])
					}
					for _, dependency := range dependencies[l] {
						if _, ok := seen[dependency]; !ok {
							seen[dependency] = struct{}{}
							newDependencies = append(newDependencies, dependency)
						}
					}
				}

				// Only request the closures of dependencies
				// that have dependencies of their own, as is
				// done when computing nodes.
				packageDependencies, err := getPackageDependenciesOfTargets(e, newDependencies)
				if err != nil {
					if !errors.Is(err, evaluation.ErrMissingDependency) {
						return nil, err
					}
					missingDependencies = true
				} else {
					for _, dependency := range newDependencies {
						if hasDependencies, err := hasQueryDirectDependencies(ctx, analysisReaders, packageDependencies[dependency.GetCanonicalPackage()], dependency, includeImplicitDeps); err == nil && !hasDependencies {
							frontier = append(frontier, targetClosureWalkItem[TReference]{label: dependency, isLeaf: true})
						} else {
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
			nodesRead++ // MEASUREMENT ONLY.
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
				if edge.Message.WhichChild() == model_analysis_pb.TargetClosureEdge_SetNodeReference_case {
					newFrontier = append(newFrontier, targetClosureWalkItem[TReference]{
						isSet: true,
						node:  model_core.Nested(edge, edge.Message.GetSetNodeReference()),
					})
					continue
				}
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
			if visitDependencies != nil && !item.isSet {
				visitDependencies(item.label, dependencies)
			}
		}
		frontier = newFrontier
	}
	if missingDependencies {
		log.Printf("MEASUREMENT ONLY: deps walk restarts: %d labels, %d closures and %d sets requested, %d cyclic, %d nodes read, %d levels", len(seen), requestedClosures, requestedSets, cyclicClosures, nodesRead, levels)
		return nil, evaluation.ErrMissingDependency
	}
	log.Printf("MEASUREMENT ONLY: deps walk: %d labels, %d closures and %d sets requested, %d cyclic, %d nodes read, %d levels", len(seen), requestedClosures, requestedSets, cyclicClosures, nodesRead, levels)
	return seen, nil
}

// TargetClosureEnvironmentForTesting is used to generate mocks for
// testing ComputeTargetClosureValue().
type TargetClosureEnvironmentForTesting TargetClosureEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// TargetSetClosureEnvironmentForTesting is used to generate mocks for
// testing ComputeTargetSetClosureValue().
type TargetSetClosureEnvironmentForTesting TargetSetClosureEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
