package btree

import (
	"context"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"

	"golang.org/x/sync/errgroup"
)

// AllLeavesByLevel returns all leaves contained in a B-tree, in order.
// As opposed to AllLeaves(), it reads the B-tree one level at a time,
// reading the objects of each level in parallel. The number of round
// trips to storage is therefore equal to the height of the B-tree, as
// opposed to the number of parent nodes. This makes it suitable for
// small B-trees that need to be read in their entirety, before any of
// their leaves can be used.
func AllLeavesByLevel[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TReference any,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
) ([]model_core.Message[TLeafView, TReference], error) {
	level := make([]model_core.Message[model_core_btree_pb.NodeView[TLeafView, TSummaryView], TReference], 0, root.Message.Len())
	for node := range root.Message.Values() {
		level = append(level, model_core.Nested(root, node))
	}
	for {
		var parents []int
		for i, node := range level {
			switch node.Message.WhichLevel() {
			case model_core_btree_pb.Node_Leaf_case:
			case model_core_btree_pb.Node_Parent_case:
				parents = append(parents, i)
			default:
				return nil, errInvalidNode
			}
		}
		if len(parents) == 0 {
			break
		}

		children := make([]model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference], len(level))
		group, groupCtx := errgroup.WithContext(ctx)
		for _, i := range parents {
			node := level[i]
			group.Go(func() error {
				var err error
				children[i], err = model_parser.DereferenceList(
					groupCtx,
					reader,
					model_core.Nested(node, node.Message.GetParent().GetReference()),
					/* requireNonEmpty = */ true,
				)
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}

		var nextLevel []model_core.Message[model_core_btree_pb.NodeView[TLeafView, TSummaryView], TReference]
		for i, node := range level {
			if node.Message.WhichLevel() == model_core_btree_pb.Node_Leaf_case {
				nextLevel = append(nextLevel, node)
			} else {
				for child := range children[i].Message.Values() {
					nextLevel = append(nextLevel, model_core.Nested(children[i], child))
				}
			}
		}
		level = nextLevel
	}

	leaves := make([]model_core.Message[TLeafView, TReference], 0, len(level))
	for _, node := range level {
		leaves = append(leaves, model_core.Nested(node, node.Message.GetLeaf()))
	}
	return leaves, nil
}
