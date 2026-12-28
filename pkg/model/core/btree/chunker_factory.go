package btree

import (
	model_core "bonanza.build/pkg/model/core"
)

// ChunkerFactory is a factory type for creating chunkers of individual
// levels of a B-tree.
type ChunkerFactory[TNode builderNode, TMetadata model_core.ReferenceMetadata] interface {
	NewChunker() Chunker[TNode, TMetadata]
}

// PopThreshold can be provided to Chunker.PopMultiple() to control how
// up to which node that was pushed chunks may be returned.
type PopThreshold int

const (
	// PopDefinitive only pops chunks of nodes if it is certain that
	// no future pushes will affect the chunking process up to that
	// point. This can be used to flush definitive parts of a B-tree
	// to storage, so that memory usage remains bounded.
	PopDefinitive PopThreshold = iota
	// PopLargeEnough only pops chunks of nodes if they are at least as
	// large as the desired minimum size.
	PopLargeEnough
	// PopAll pop chunks containing all nodes that were pushed, even
	// if it leads to chunks that are smaller than the desired
	// minimum size. This can be used to finalize a B-tree.
	PopAll
)

// Chunker is responsible for determining how nodes at a given level in
// the B-tree are chunked and spread out across sibling objects at the
// same level.
type Chunker[TNode builderNode, TMetadata model_core.ReferenceMetadata] interface {
	PushSingle(node model_core.PatchedMessage[TNode, TMetadata]) error
	PopMultiple(threshold PopThreshold) PoppedNodes[TNode, TMetadata]
	Discard()
}

// PoppedNodes is a run of consecutive nodes returned by
// Chunker.PopMultiple(), together with their reference patchers. The
// nodes and their reference patchers are stored in separate lists, so
// that the nodes can be merged into a single PatchedMessage without
// copying them.
//
// The caller of Chunker.PopMultiple() takes ownership of the reference
// patchers. It must either call Merge(), or discard each of them.
type PoppedNodes[TNode any, TMetadata model_core.ReferenceMetadata] struct {
	Nodes    []TNode
	Patchers []*model_core.ReferencePatcher[TMetadata]
}

// Merge the nodes, so that the references contained in all of them are
// managed by a single ReferencePatcher.
func (l PoppedNodes[TNode, TMetadata]) Merge() model_core.PatchedMessage[[]TNode, TMetadata] {
	patcher := model_core.NewReferencePatcher[TMetadata]()
	for _, nodePatcher := range l.Patchers {
		patcher.Merge(nodePatcher)
	}
	return model_core.NewPatchedMessage(l.Nodes, patcher)
}

type (
	// ChunkerFactoryForTesting is an instantiation of
	// ChunkerFactory for generating mocks to be used by tests.
	ChunkerFactoryForTesting ChunkerFactory[NodeForTesting, model_core.ReferenceMetadata]
	// ChunkerForTesting is an instantiation of Chunker for
	// generating mocks to be used by tests.
	ChunkerForTesting Chunker[NodeForTesting, model_core.ReferenceMetadata]
)
