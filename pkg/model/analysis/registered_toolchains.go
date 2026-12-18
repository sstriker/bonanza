package analysis

import (
	"context"
	"maps"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRegisteredToolchainsValue(ctx context.Context, key model_analysis_pb.RegisteredToolchains_KeyView, e RegisteredToolchainsEnvironment[TReference, TMetadata]) (PatchedRegisteredToolchainsValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	registeredToolchainPatterns := e.GetRegisteredToolchainPatternsValue(&model_analysis_pb.RegisteredToolchainPatterns_KeyBuilder{})
	if !gotAnalysisEncoders || !registeredToolchainPatterns.IsSet() {
		return PatchedRegisteredToolchainsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	toolchains := toolchainsByType[TReference]{}
	missingDependencies := false
	for targetPattern := range registeredToolchainPatterns.Message.GetTargetPatterns().Values() {
		declaredToolchains := e.GetDeclaredToolchainsForPatternValue(
			(&model_analysis_pb.DeclaredToolchainsForPattern_KeyBuilder{}).SetTargetPattern(targetPattern),
		)
		if !declaredToolchains.IsSet() {
			missingDependencies = true
			continue
		}
		if err := toolchains.appendToolchainTypes(
			ctx,
			&analysisEncoders.Readers,
			model_core.Nested(declaredToolchains, declaredToolchains.Message.GetToolchainTypes()),
		); err != nil {
			return PatchedRegisteredToolchainsValue[TMetadata]{}, err
		}
	}
	if missingDependencies {
		return PatchedRegisteredToolchainsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	toolchainTypes, err := c.buildToolchainTypes(ctx, e, analysisEncoders, toolchains)
	if err != nil {
		return PatchedRegisteredToolchainsValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredToolchains_ValueBuilder{}).SetToolchainTypes(btree.BuildAll(toolchainTypes.Message)),
		toolchainTypes.Patcher,
	), nil
}

// RegisteredToolchainsEnvironmentForTesting is used to generate mocks
// for testing ComputeRegisteredToolchainsValue().
type RegisteredToolchainsEnvironmentForTesting RegisteredToolchainsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// toolchainsSource contains one or more toolchains of the same type.
// Exactly one of its fields is set.
type toolchainsSource[TReference any] struct {
	// The properties of a single toolchain.
	toolchain model_core.Message[model_analysis_pb.RegisteredToolchainView, TReference]
	// The nodes of a B-tree of toolchains.
	nodes model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.RegisteredToolchainNodeView], TReference]
}

// toolchainsByType is used to merge toolchains obtained from multiple
// keys. The toolchains are grouped by type, while preserving the order
// in which they were added.
type toolchainsByType[TReference any] map[string][]toolchainsSource[TReference]

// appendDeclaredToolchain adds a single toolchain. Values that don't
// refer to a toolchain are ignored.
func (m toolchainsByType[TReference]) appendDeclaredToolchain(declaredToolchain model_core.Message[model_analysis_pb.DeclaredToolchain_ValueView, TReference]) {
	if toolchain := declaredToolchain.Message.GetToolchain(); toolchain.IsSet() {
		toolchainType := declaredToolchain.Message.GetToolchainType()
		m[toolchainType] = append(m[toolchainType], toolchainsSource[TReference]{
			toolchain: model_core.Nested(declaredToolchain, toolchain),
		})
	}
}

// appendToolchainTypes adds all toolchains contained in a B-tree of
// toolchain types. The B-trees holding the toolchains of each of the
// types are not traversed.
func (m toolchainsByType[TReference]) appendToolchainTypes(ctx context.Context, analysisReaders *Readers[TReference], toolchainTypes model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.RegisteredToolchainTypeNodeView], TReference]) error {
	var errIter error
	for leaf := range btree.AllLeaves(ctx, analysisReaders.RegisteredToolchainType, toolchainTypes, &errIter) {
		toolchainType := leaf.Message.GetToolchainType()
		m[toolchainType] = append(m[toolchainType], toolchainsSource[TReference]{
			nodes: model_core.Nested(leaf, leaf.Message.GetToolchains()),
		})
	}
	return errIter
}

// registeredToolchainTypeNode is a node of a B-tree of toolchain types
// that is under construction.
type registeredToolchainTypeNode = btree.Node[model_analysis_pb.RegisteredToolchainTypeView, model_analysis_pb.RegisteredToolchainTypeListSummaryView, string]

// buildToolchainTypes converts toolchains that are grouped by type to a
// B-tree of toolchain types, as stored in RegisteredToolchains values.
//
// Projects may register too many toolchains to fit in a single object.
// Toolchain types are therefore stored in a B-tree, with the toolchains
// of each type stored in a B-tree of their own. This allows
// RegisteredToolchainsForType to look up a type and return its
// toolchains without copying them.
//
// The top-level nodes of existing B-trees of toolchains are inserted as
// is. Though this means that the resulting B-trees are not perfectly
// balanced, it prevents having to load all toolchains into memory.
func (c *baseComputer[TReference, TMetadata]) buildToolchainTypes(
	ctx context.Context,
	e model_core.ObjectCapturer[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	toolchains toolchainsByType[TReference],
) (model_core.PatchedMessage[[]registeredToolchainTypeNode, TMetadata], error) {
	toolchainTypesBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.RegisteredToolchainType,
		btree.Summarizer[model_analysis_pb.RegisteredToolchainTypeView, model_analysis_pb.RegisteredToolchainTypeListSummaryView, string](registeredToolchainTypeListSummarizer),
	)
	defer toolchainTypesBuilder.Discard()

	for _, toolchainType := range slices.Sorted(maps.Keys(toolchains)) {
		leaf, err := c.buildToolchainType(ctx, e, analysisEncoders, toolchainType, toolchains[toolchainType])
		if err != nil {
			return model_core.PatchedMessage[[]registeredToolchainTypeNode, TMetadata]{}, err
		}
		if err := toolchainTypesBuilder.PushLeaf(leaf, toolchainType); err != nil {
			return model_core.PatchedMessage[[]registeredToolchainTypeNode, TMetadata]{}, err
		}
	}
	return toolchainTypesBuilder.FinalizeList()
}

// buildToolchainType creates the leaf of a B-tree of toolchain types,
// containing all toolchains of a single type.
func (c *baseComputer[TReference, TMetadata]) buildToolchainType(
	ctx context.Context,
	e model_core.ObjectCapturer[TReference, TMetadata],
	analysisEncoders *Encoders[TReference, TMetadata],
	toolchainType string,
	sources []toolchainsSource[TReference],
) (model_core.PatchedMessage[protorecord.Built[model_analysis_pb.RegisteredToolchainTypeView], TMetadata], error) {
	summarizer := btree.NoSummarizer[model_analysis_pb.RegisteredToolchainView]{}
	toolchainsBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.RegisteredToolchain,
		btree.Summarizer[model_analysis_pb.RegisteredToolchainView, wellknown.EmptyView, struct{}](summarizer),
	)
	defer toolchainsBuilder.Discard()

	for _, source := range sources {
		if source.toolchain.IsSet() {
			if err := toolchainsBuilder.PushLeaf(model_core.Patch(e, source.toolchain), struct{}{}); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.RegisteredToolchainTypeView], TMetadata]{}, err
			}
			continue
		}
		for node := range source.nodes.Message.Values() {
			patchedNode, err := btree.NewNodeFromView(summarizer, model_core.Nested(source.nodes, node), e)
			if err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.RegisteredToolchainTypeView], TMetadata]{}, err
			}
			if err := toolchainsBuilder.PushChild(patchedNode); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.RegisteredToolchainTypeView], TMetadata]{}, err
			}
		}
	}
	toolchainsList, err := toolchainsBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_analysis_pb.RegisteredToolchainTypeView], TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredToolchainTypeBuilder{}).
			SetToolchainType(toolchainType).
			SetToolchains(btree.BuildAll(toolchainsList.Message)).
			Build(),
		toolchainsList.Patcher,
	), nil
}

// registeredToolchainTypeListSummarizer is the summarizer of B-trees of
// type RegisteredToolchainTypeNode, whose parent nodes
// hold the label of the first toolchain type contained in them.
var registeredToolchainTypeListSummarizer = btree.FirstKeySummarizer[model_analysis_pb.RegisteredToolchainTypeView, model_analysis_pb.RegisteredToolchainTypeListSummaryView, string]{
	LeafKey:   model_analysis_pb.RegisteredToolchainTypeView.GetToolchainType,
	ParentKey: model_analysis_pb.RegisteredToolchainTypeListSummaryView.GetFirstToolchainType,
	BuildKey: func(firstToolchainType string) protorecord.Built[model_analysis_pb.RegisteredToolchainTypeListSummaryView] {
		return (&model_analysis_pb.RegisteredToolchainTypeListSummaryBuilder{}).SetFirstToolchainType(firstToolchainType).Build()
	},
}
