package analysis

import (
	"context"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

// pathNode is a node of a B-tree of type PathNode that is under
// construction.
type pathNode = btree.Node[wellknown.StringValueView, wellknown.EmptyView, struct{}]

// buildPathNodes stores a list of paths as a B-tree of type PathNode,
// so that the list may exceed the maximum object size. The paths are
// stored in the order in which they are provided.
func (c *baseComputer[TReference, TMetadata]) buildPathNodes(ctx context.Context, analysisEncoders *Encoders[TReference, TMetadata], capturer model_core.CreatedObjectCapturer[TMetadata], paths []string) (model_core.PatchedMessage[[]pathNode, TMetadata], error) {
	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(capturer),
		analysisEncoders.Creators.Path,
		btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}),
	)
	defer treeBuilder.Discard()
	for _, path := range paths {
		if err := treeBuilder.PushLeaf(model_core.NewSimplePatchedMessage[TMetadata](wellknown.NewStringValue(path)), struct{}{}); err != nil {
			return model_core.PatchedMessage[[]pathNode, TMetadata]{}, err
		}
	}
	return treeBuilder.FinalizeList()
}

// readPathNodes returns all paths contained in a B-tree of type
// PathNode, in the order in which they are stored.
func readPathNodes[TReference any](ctx context.Context, analysisReaders *Readers[TReference], pathNodes model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.PathNodeView], TReference]) ([]string, error) {
	var paths []string
	var errIter error
	for path := range btree.AllLeaves(ctx, analysisReaders.Path, pathNodes, &errIter) {
		paths = append(paths, path.Message.GetValue())
	}
	if errIter != nil {
		return nil, errIter
	}
	return paths, nil
}
