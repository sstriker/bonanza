package btree

import (
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
)

// Options contains the properties of a B-tree under construction that
// can't be derived from its schema, as they depend on where the B-tree
// is stored.
type Options[TMetadata model_core.ReferenceMetadata] struct {
	Capturer           model_core.CreatedObjectCapturer[TMetadata]
	ChunkingParameters chunking.Parameters
}
