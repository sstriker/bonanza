package btree

import (
	"context"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
)

// Builder of B-trees whose nodes are instances of the
// bonanza.model.core.btree.Node template. Summaries of parent nodes are
// computed using a Summarizer.
type Builder[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
	TMetadata model_core.ReferenceMetadata,
] struct {
	TreeBuilder[Node[TLeafView, TSummaryView, TSummary], TMetadata]

	leaves *leafMarshaler[TMetadata]
}

// leafMarshaler contains the state of a Builder that is used to prevent
// memory from being allocated for every leaf that is pushed.
type leafMarshaler[TMetadata model_core.ReferenceMetadata] struct {
	// Arena in which the nodes of leaves are stored, if they are
	// small and don't contain any references.
	arena protorecord.Arena
	// Whether leaves may be stored in the arena, which is the case
	// for all but the first one. Many B-trees only contain a single
	// leaf, for which creating an arena is not worthwhile.
	useArena bool
	// Reference patcher that is shared by all nodes of leaves that
	// are stored in the arena. It never contains any references.
	noReferences model_core.ReferencePatcher[TMetadata]
	// Storage for the leaf that is being pushed, being a pointer to
	// an instance of leafStorage. It is reused if the previous leaf
	// was stored in the arena. As its type depends on the type of
	// the builder that is provided to PushLeaf(), it is untyped.
	storage any
}

// leafStorage holds everything that a node containing a leaf refers to
// if it is not stored in the arena.
type leafStorage[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TLeafBuilder any,
	TMetadata model_core.ReferenceMetadata,
] struct {
	leaf    TLeafBuilder
	node    model_core_btree_pb.NodeBuilder[TLeafView, TSummaryView]
	patcher model_core.ReferencePatcher[TMetadata]
}

// NewBuilder creates a Builder that is in the initial state (i.e., does
// not contain any nodes). The provided context is used to capture the
// objects that are created, until the Builder is finalized or
// discarded. Objects containing the nodes are created using the
// provided creator.
func NewBuilder[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
	TMetadata model_core.ReferenceMetadata,
](
	ctx context.Context,
	options Options[TMetadata],
	creator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	summarizer Summarizer[TLeafView, TSummaryView, TSummary],
) Builder[TLeafView, TSummaryView, TSummary, TMetadata] {
	// Allocate all state at once, as many B-trees are small.
	state := &struct {
		treeBuilder heightAwareBuilder[Node[TLeafView, TSummaryView, TSummary], TMetadata]
		leaves      leafMarshaler[TMetadata]
	}{
		treeBuilder: newHeightAwareBuilder(
			NewProllyChunkerFactory[Node[TLeafView, TSummaryView, TSummary], TMetadata](options.ChunkingParameters),
			newObjectCreatingNodeMerger(
				creator,
				newParentNodeComputer(ctx, options.Capturer, summarizer),
			),
		),
	}
	return Builder[TLeafView, TSummaryView, TSummary, TMetadata]{
		TreeBuilder: &state.treeBuilder,
		leaves:      &state.leaves,
	}
}

// PushLeaf inserts a leaf at the very end of the B-tree.
//
// The leaf is either a builder of a message (e.g., FooBuilder), or a
// message that has already been built. Builders are provided by value, so
// that callers don't need to allocate them on the heap. Leaves that are
// small and don't contain any references are marshaled immediately, so
// that no memory needs to be allocated for each of them. Other leaves,
// and the first one, are kept in the form in which they are provided.
//
// The references of the leaf are moved out of its reference patcher.
// Callers should therefore use the same reference patcher for all
// leaves, as opposed to allocating one for each of them.
func (b Builder[TLeafView, TSummaryView, TSummary, TMetadata]) PushLeaf[
	TLeafBuilder any,
	TLeafBuilderPtr interface {
		*TLeafBuilder
		Build() protorecord.Built[TLeafView]
	},
](leaf model_core.PatchedMessage[TLeafBuilder, TMetadata], summary TSummary) error {
	type storageType = leafStorage[TLeafView, TSummaryView, TLeafBuilder, TMetadata]
	l := b.leaves
	storage, ok := l.storage.(*storageType)
	if !ok {
		storage = &storageType{}
		l.storage = storage
	}

	// Copy the builder and move the references, so that nothing
	// provided by the caller is retained.
	storage.leaf = leaf.Message
	storage.patcher.Merge(leaf.Patcher)
	node := Node[TLeafView, TSummaryView, TSummary]{
		Built:   storage.node.SetLeaf(TLeafBuilderPtr(&storage.leaf).Build()).Build(),
		Summary: summary,
	}
	patcher := &storage.patcher
	if l.useArena && patcher.GetHeight() == 0 {
		if marshaledNode, ok := l.arena.Marshal(node.Built); ok {
			// The node no longer refers to the storage.
			// Reuse it for the next leaf.
			storage.node = model_core_btree_pb.NodeBuilder[TLeafView, TSummaryView]{}
			node.Built = marshaledNode
			return b.PushChild(model_core.NewPatchedMessage(node, &l.noReferences))
		}
	}
	l.useArena = true
	l.storage = nil
	return b.PushChild(model_core.NewPatchedMessage(node, patcher))
}
