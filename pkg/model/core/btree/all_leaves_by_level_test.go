package btree_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// createdObjectReader reads objects that are created in memory, calling
// onRead before each read.
type createdObjectReader struct {
	onRead func(reference object.LocalReference) error
}

func (r createdObjectReader) ReadObject(ctx context.Context, reference model_core.CreatedObjectTree) (model_core.Message[[]byte, model_core.CreatedObjectTree], error) {
	if err := r.onRead(reference.GetLocalReference()); err != nil {
		return model_core.Message[[]byte, model_core.CreatedObjectTree]{}, err
	}
	return model_core.NewMessage(reference.GetPayload(), object.OutgoingReferencesList[model_core.CreatedObjectTree](reference.Metadata)), nil
}

// getLeafValues returns the strings contained in leaves.
func getLeafValues[TReference any](leaves []model_core.Message[wellknown.StringValueView, TReference]) []string {
	values := make([]string, 0, len(leaves))
	for _, leaf := range leaves {
		values = append(values, leaf.Message.GetValue())
	}
	return values
}

func TestAllLeavesByLevel(t *testing.T) {
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	creator := model_core.NewDeterministicMessageObjectCreator[model_core.CreatedObjectTree, list_pb.ListView[stringNodeView]](
		util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		encoder,
	)
	newReader := func(onRead func(reference object.LocalReference) error) model_parser.MessageObjectReader[model_core.CreatedObjectTree, list_pb.ListView[stringNodeView]] {
		return model_parser.NewParsedObjectReader(
			createdObjectReader{onRead: onRead},
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[model_core.CreatedObjectTree](encoder),
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[stringNodeView]](),
			),
		)
	}

	// Nodes are either a string, which is stored in a leaf, or an
	// object, which is referenced by a parent node.
	type childObject = model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]
	buildNodes := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], nodes []any) []protorecord.Built[stringNodeView] {
		built := make([]protorecord.Built[stringNodeView], 0, len(nodes))
		for _, node := range nodes {
			builder := &model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}
			switch n := node.(type) {
			case string:
				builder.SetLeaf(wellknown.NewStringValue(n))
			case childObject:
				builder.SetParent((&model_core_btree_pb.Node_ParentBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).
					SetReference((&model_core_pb.DecodableReferenceBuilder{}).
						SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.CreatedObjectTree]{
							LocalReference: n.Value.GetLocalReference(),
							Metadata:       model_core.CreatedObjectTree(n.Value),
						})).
						SetDecodingParameters(n.GetDecodingParameters()).
						Build()).
					Build())
			}
			built = append(built, builder.Build())
		}
		return built
	}
	newObject := func(nodes ...any) childObject {
		return util.Must(creator.CreateObject(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[stringNodeView]] {
			return (&list_pb.ListBuilder[stringNodeView]{}).
				SetElements(protorecord.BuildRepeatedMessage(buildNodes(patcher, nodes)...)).
				Build()
		})))
	}
	newRoot := func(nodes ...any) model_core.Message[protorecord.RepeatedMessage[stringNodeView], model_core.CreatedObjectTree] {
		list, metadata := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[stringNodeView]] {
			return (&list_pb.ListBuilder[stringNodeView]{}).
				SetElements(protorecord.BuildRepeatedMessage(buildNodes(patcher, nodes)...)).
				Build()
		}))
		return model_core.NewMessage(list.Message.GetElements(), object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata))
	}
	t.Run("LeavesOnly", func(t *testing.T) {
		leaves, err := btree.AllLeavesByLevel(t.Context(), nil, newStringNodes("a", "b", "c"))
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b", "c"}, getLeafValues(leaves))
	})

	t.Run("Parents", func(t *testing.T) {
		// The objects referenced by the root are read in
		// parallel, followed by the one they reference. Leaves
		// are returned in order.
		p2 := newObject("c", "d")
		p1 := newObject("b", p2)
		p3 := newObject("e")
		var lock sync.Mutex
		var reads []object.LocalReference
		bothRead := make(chan struct{})
		reader := newReader(func(reference object.LocalReference) error {
			lock.Lock()
			reads = append(reads, reference)
			if len(reads) == 2 {
				close(bothRead)
			}
			lock.Unlock()
			if reference != p2.Value.GetLocalReference() {
				select {
				case <-bothRead:
				case <-time.After(10 * time.Second):
					return status.Error(codes.DeadlineExceeded, "Objects of the first level were not read in parallel")
				}
			}
			return nil
		})
		leaves, err := btree.AllLeavesByLevel(t.Context(), reader, newRoot("a", p1, p3, "f"))
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b", "c", "d", "e", "f"}, getLeafValues(leaves))
		require.ElementsMatch(t, []object.LocalReference{p1.Value.GetLocalReference(), p3.Value.GetLocalReference()}, reads[:2])
		require.Equal(t, []object.LocalReference{p2.Value.GetLocalReference()}, reads[2:])
	})

	t.Run("ReadFailure", func(t *testing.T) {
		reader := newReader(func(reference object.LocalReference) error {
			return status.Error(codes.Unavailable, "Storage is offline")
		})
		_, err := btree.AllLeavesByLevel(t.Context(), reader, newRoot("a", newObject("b")))
		require.Equal(t, codes.Unavailable, status.Code(err))
	})

	t.Run("InvalidNode", func(t *testing.T) {
		nodes := newStringNodes("a")
		nodes.Message = protorecordtest.NewRepeatedMessage(
			nodes.Message.At(0),
			util.Must(protorecord.Parse[stringNodeView](util.Must(protorecord.Marshal((&model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).Build())), protorecord.UnknownLinkTableSize)),
		)
		_, err := btree.AllLeavesByLevel(t.Context(), nil, nodes)
		require.EqualError(t, err, "node is neither a leaf nor a parent")
	})
}
