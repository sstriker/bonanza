package btree

import (
	"context"
	"errors"
	"iter"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	"bonanza.build/pkg/storage/object"
)

var errInvalidNode = errors.New("node is neither a leaf nor a parent")

// newNodeLeafGetter creates a function that returns the leaf stored in a
// node of a B-tree, and whether the node is a leaf. It works for any type
// of leaves.
//
// This is a function returning a closure, as using a generic function as
// a value would cause every call to go through an additional function.
func newNodeLeafGetter[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
]() func(model_core_btree_pb.NodeView[TLeafView, TSummaryView]) (TLeafView, bool) {
	return func(node model_core_btree_pb.NodeView[TLeafView, TSummaryView]) (TLeafView, bool) {
		// Nearly all nodes only hold a leaf. Obtain it directly,
		// so that the header of the node only needs to be
		// inspected once.
		var leaf TLeafView
		if region, ok := protorecord.GetOnlyRecordMessage(node.Region(), protorecord.FieldNumber(model_core_btree_pb.Node_Leaf_case)); ok {
			return leaf.FromValidatedRegion(region), true
		}
		leaf = node.GetLeaf()
		return leaf, leaf.IsSet()
	}
}

// allLeaves walks over a B-tree and yields the values of all leaves
// contained in it. getLeaf is called to obtain the value of every node
// that is a leaf. getChildren is called to obtain the children of every
// parent node. It may return an empty list to skip them.
//
// The function that is returned is kept small enough for the compiler to
// inline it into the loops of callers, as iterating short lists would
// otherwise be measurably slower.
func allLeaves[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TValue, TReference any,
](
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
	getLeaf func(model_core_btree_pb.NodeView[TLeafView, TSummaryView]) (TValue, bool),
	getChildren func(model_core.Message[model_core_btree_pb.Node_ParentView[TLeafView, TSummaryView], TReference]) (model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference], error),
	errOut *error,
) iter.Seq[model_core.Message[TValue, TReference]] {
	type position struct {
		nodes              protorecord.ListCursor
		outgoingReferences object.OutgoingReferences[TReference]
	}
	return func(yield func(model_core.Message[TValue, TReference]) bool) {
		stack := []position{{nodes: root.Message.Cursor(), outgoingReferences: root.OutgoingReferences}}
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			region, ok := top.nodes.Next()
			if !ok {
				stack = stack[:len(stack)-1]
				continue
			}

			node := model_core_btree_pb.NodeView[TLeafView, TSummaryView]{}.FromValidatedRegion(region)
			if leaf, ok := getLeaf(node); ok {
				if !yield(model_core.NewMessage(leaf, top.outgoingReferences)) {
					return
				}
				continue
			}

			parent := node.GetParent()
			if !parent.IsSet() {
				*errOut = errInvalidNode
				return
			}
			children, err := getChildren(model_core.NewMessage(parent, top.outgoingReferences))
			if err != nil {
				*errOut = err
				return
			}
			if !children.Message.IsEmpty() {
				stack = append(stack, position{nodes: children.Message.Cursor(), outgoingReferences: children.OutgoingReferences})
			}
		}
	}
}

// AllLeaves can be used to iterate all leaves contained in a B-tree.
//
// If an error occurs during iteration, it is stored in errOut. errOut is
// not modified otherwise, not even when iteration is stopped early. This
// allows callers to wrap the resulting iterator, and store errors in
// errOut that are raised while processing leaves. Callers should
// therefore initialize errOut to nil prior to iteration.
func AllLeaves[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TReference any,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
	errOut *error,
) iter.Seq[model_core.Message[TLeafView, TReference]] {
	return AllLeafValues(ctx, reader, root, newNodeLeafGetter[TLeafView, TSummaryView](), errOut)
}

// AllLeafValues is identical to AllLeaves(), except that it calls
// getLeaf to obtain the values of the leaves. getLeaf must return false
// if the node is not a leaf. The functions that are generated for every
// alias of Node, such as model_analysis_pb.GetTargetLabelListLeaf(), can
// be used for this purpose. If leaves consist of a single scalar, this is
// faster than obtaining it from the views returned by AllLeaves().
func AllLeafValues[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TValue, TReference any,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
	getLeaf func(model_core_btree_pb.NodeView[TLeafView, TSummaryView]) (TValue, bool),
	errOut *error,
) iter.Seq[model_core.Message[TValue, TReference]] {
	return allLeaves(
		root,
		getLeaf,
		func(parent model_core.Message[model_core_btree_pb.Node_ParentView[TLeafView, TSummaryView], TReference]) (model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference], error) {
			return model_parser.DereferenceList(
				ctx,
				reader,
				model_core.Nested(parent, parent.Message.GetReference()),
				/* requireNonEmpty = */ true,
			)
		},
		errOut,
	)
}

// CollectLeafValues returns the values of all leaves contained in a
// B-tree as a slice, using getLeaf to obtain them (see AllLeafValues()).
// The values should not refer to other objects, as the outgoing
// references needed to resolve these are not returned.
func CollectLeafValues[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TValue, TReference any,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
	getLeaf func(model_core_btree_pb.NodeView[TLeafView, TSummaryView]) (TValue, bool),
) ([]TValue, error) {
	var values []TValue
	if !root.Message.IsEmpty() {
		// Small B-trees consist of a root that only holds leaves,
		// meaning that the number of leaves is known up front. If
		// the root holds parents, it is not.
		if _, ok := getLeaf(root.Message.At(0)); ok {
			values = make([]TValue, 0, root.Message.Len())
		}
	}
	var errIter error
	for value := range AllLeafValues(ctx, reader, root, getLeaf, &errIter) {
		values = append(values, value.Message)
	}
	if errIter != nil {
		return nil, errIter
	}
	return values, nil
}

// AllLeavesSkippingDuplicateParents is identical to AllLeaves(), except
// that it only traverses the first occurrence of a parent object. This
// can be used to traverse structures that contain a large amount of
// redundancy, such as depsets.
//
// Note that this function does not perform deduplication of leaves.
// Only parents are deduplicated.
func AllLeavesSkippingDuplicateParents[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TReference object.BasicReference,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference],
	parentsSeen map[model_core.Decodable[object.LocalReference]]struct{},
	errOut *error,
) iter.Seq[model_core.Message[TLeafView, TReference]] {
	return allLeaves(
		root,
		newNodeLeafGetter[TLeafView, TSummaryView](),
		func(parent model_core.Message[model_core_btree_pb.Node_ParentView[TLeafView, TSummaryView], TReference]) (model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference], error) {
			reference := model_core.Nested(parent, parent.Message.GetReference())
			parentReference, err := model_core.FlattenDecodableReference(reference)
			if err != nil {
				return model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference]{}, err
			}
			key := model_core.CopyDecodable(parentReference, parentReference.Value.GetLocalReference())
			if _, ok := parentsSeen[key]; ok {
				return model_core.Message[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]], TReference]{}, nil
			}
			parentsSeen[key] = struct{}{}
			return model_parser.DereferenceList(
				ctx,
				reader,
				reference,
				/* requireNonEmpty = */ true,
			)
		},
		errOut,
	)
}
