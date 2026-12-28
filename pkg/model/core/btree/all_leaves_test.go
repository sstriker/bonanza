package btree_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// stringNodeView is the type of the nodes of B-trees containing
// strings, which are used by these tests.
type stringNodeView = model_core_btree_pb.NodeView[wellknown.StringValueView, wellknown.EmptyView]

// newStringNodes creates the top level of a B-tree that only consists
// of leaves containing the provided strings.
func newStringNodes(values ...string) model_core.Message[protorecord.RepeatedMessage[stringNodeView], object.LocalReference] {
	nodes := make([]stringNodeView, 0, len(values))
	for _, value := range values {
		nodes = append(nodes, util.Must(protorecord.Parse[stringNodeView](util.Must(protorecord.Marshal((&model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).
			SetLeaf(wellknown.NewStringValue(value)).Build())),
			protorecord.UnknownLinkTableSize)))
	}
	return model_core.NewSimpleMessage[object.LocalReference](protorecordtest.NewRepeatedMessage(nodes...))
}

// stringNodeFactory creates a node of a B-tree containing strings,
// using a patcher to add the references it contains.
type stringNodeFactory func(*model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[stringNodeView]

// stringLeaf returns a factory of leaves containing a string.
func stringLeaf(value string) stringNodeFactory {
	return func(*model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[stringNodeView] {
		return (&model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).
			SetLeaf(wellknown.NewStringValue(value)).
			Build()
	}
}

// stringParent returns a factory of parent nodes, referring to the
// object containing their children.
func stringParent(reference object.LocalReference) stringNodeFactory {
	return func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[stringNodeView] {
		return (&model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).
			SetParent((&model_core_btree_pb.Node_ParentBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).
				SetReference((&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
						LocalReference: reference,
					})).
					Build()).
				Build()).
			Build()
	}
}

// newStringNodesObject creates an object containing a list of nodes of
// a B-tree containing strings, as it is returned by object readers.
func newStringNodesObject(nodes ...stringNodeFactory) model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference] {
	list := model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[list_pb.ListView[stringNodeView]] {
		built := make([]protorecord.Built[stringNodeView], 0, len(nodes))
		for _, node := range nodes {
			built = append(built, node(patcher))
		}
		return (&list_pb.ListBuilder[stringNodeView]{}).
			SetElements(protorecord.BuildRepeatedMessage(built...)).
			Build()
	})
	m, _ := model_core.SortAndSetReferences(list)
	return m.Decay()
}

// References of objects containing the children of parent nodes,
// which are used by these tests.
var (
	referenceChildren1 = object.MustNewSHA256V1LocalReference("2d3fcf0e7bd5fe1e3c1b4a6ed1e6a9b5c1c1d84ae0a6e71fd3b69e14c35c1fb4", 100, 0, 0, 0)
	referenceChildren2 = object.MustNewSHA256V1LocalReference("7c1b5ea9e3f2bc3ad6e36c1b16e2f1d0fa3a7cf1e7e0f8b0a1b6a7a6d1c2e3f4", 100, 0, 0, 0)
)

// stringNodesReader is an object reader for objects containing lists
// of nodes of B-trees containing strings. It records which objects are
// read.
type stringNodesReader struct {
	objects     map[object.LocalReference]model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference]
	objectsRead []object.LocalReference
}

func (r *stringNodesReader) ReadObject(_ context.Context, reference model_core.Decodable[object.LocalReference]) (model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference], error) {
	r.objectsRead = append(r.objectsRead, reference.Value)
	list, ok := r.objects[reference.Value]
	if !ok {
		return model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference]{}, errors.New("object not found")
	}
	return list, nil
}

func (*stringNodesReader) GetDecodingParametersSizeBytes() int {
	return 0
}

func TestAllLeaves(t *testing.T) {
	t.Run("Success", func(t *testing.T) {
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), nil, newStringNodes("a", "b", "c"), &errIter) {
			values = append(values, leaf.Message.GetValue())
		}
		require.NoError(t, errIter)
		require.Equal(t, []string{"a", "b", "c"}, values)
	})

	t.Run("InvalidNode", func(t *testing.T) {
		// Nodes that are neither leaves nor parents should
		// cause iteration to stop.
		nodes := newStringNodes("a")
		nodes.Message = protorecordtest.NewRepeatedMessage(
			nodes.Message.At(0),
			util.Must(protorecord.Parse[stringNodeView](util.Must(protorecord.Marshal((&model_core_btree_pb.NodeBuilder[wellknown.StringValueView, wellknown.EmptyView]{}).Build())), protorecord.UnknownLinkTableSize)),
		)
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), nil, nodes, &errIter) {
			values = append(values, leaf.Message.GetValue())
		}
		require.EqualError(t, errIter, "node is neither a leaf nor a parent")
		require.Equal(t, []string{"a"}, values)
	})

	t.Run("StopEarlyRetainsError", func(t *testing.T) {
		// Callers may wrap the iterator, and store errors that
		// are raised while processing leaves in the same error
		// that is provided to AllLeaves(). These errors must
		// not be cleared when iteration is stopped as a
		// result.
		errIter := errors.New("error raised by caller")
		for range btree.AllLeaves(t.Context(), nil, newStringNodes("a", "b", "c"), &errIter) {
			break
		}
		require.EqualError(t, errIter, "error raised by caller")
	})

	t.Run("EmptyLeaf", func(t *testing.T) {
		// Leaves containing an empty message are present, and
		// should therefore be yielded.
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), nil, newStringNodes("a", "", "b"), &errIter) {
			values = append(values, leaf.Message.GetValue())
		}
		require.NoError(t, errIter)
		require.Equal(t, []string{"a", "", "b"}, values)
	})

	newReader := func() *stringNodesReader {
		return &stringNodesReader{
			objects: map[object.LocalReference]model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference]{
				referenceChildren1: newStringNodesObject(stringLeaf("b"), stringParent(referenceChildren2), stringLeaf("e")),
				referenceChildren2: newStringNodesObject(stringLeaf("c"), stringLeaf("d")),
			},
		}
	}
	root := newStringNodesObject(stringLeaf("a"), stringParent(referenceChildren1), stringLeaf("f"))
	rootNodes := model_core.Nested(root, root.Message.GetElements())

	t.Run("Parents", func(t *testing.T) {
		// The leaves of parent nodes should be yielded in
		// order, by reading the objects containing them.
		reader := newReader()
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), reader, rootNodes, &errIter) {
			values = append(values, leaf.Message.GetValue())
		}
		require.NoError(t, errIter)
		require.Equal(t, []string{"a", "b", "c", "d", "e", "f"}, values)
		require.Equal(t, []object.LocalReference{referenceChildren1, referenceChildren2}, reader.objectsRead)
	})

	t.Run("StopEarlyInChildren", func(t *testing.T) {
		// Stopping iteration at a leaf of a parent node should
		// not cause any further objects to be read.
		reader := newReader()
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), reader, rootNodes, &errIter) {
			values = append(values, leaf.Message.GetValue())
			if leaf.Message.GetValue() == "b" {
				break
			}
		}
		require.NoError(t, errIter)
		require.Equal(t, []string{"a", "b"}, values)
		require.Equal(t, []object.LocalReference{referenceChildren1}, reader.objectsRead)
	})

	t.Run("ReadFailure", func(t *testing.T) {
		// Failures to read the children of parent nodes should
		// cause iteration to stop.
		reader := newReader()
		delete(reader.objects, referenceChildren2)
		var values []string
		var errIter error
		for leaf := range btree.AllLeaves(t.Context(), reader, rootNodes, &errIter) {
			values = append(values, leaf.Message.GetValue())
		}
		require.EqualError(t, errIter, "object not found")
		require.Equal(t, []string{"a", "b"}, values)
	})
}

func TestAllLeavesSkippingDuplicateParents(t *testing.T) {
	// Parent nodes referring to an object whose leaves have already
	// been yielded should be skipped.
	reader := &stringNodesReader{
		objects: map[object.LocalReference]model_core.Message[list_pb.ListView[stringNodeView], object.LocalReference]{
			referenceChildren1: newStringNodesObject(stringLeaf("b"), stringLeaf("c")),
		},
	}
	root := newStringNodesObject(stringParent(referenceChildren1), stringLeaf("a"), stringParent(referenceChildren1))
	var values []string
	var errIter error
	for leaf := range btree.AllLeavesSkippingDuplicateParents(
		t.Context(),
		reader,
		model_core.Nested(root, root.Message.GetElements()),
		map[model_core.Decodable[object.LocalReference]]struct{}{},
		&errIter,
	) {
		values = append(values, leaf.Message.GetValue())
	}
	require.NoError(t, errIter)
	require.Equal(t, []string{"b", "c", "a"}, values)
	require.Equal(t, []object.LocalReference{referenceChildren1}, reader.objectsRead)
}

func BenchmarkAllLeaves(b *testing.B) {
	// Iterate B-trees that only consist of leaves stored inline,
	// which is how small lists are stored.
	for _, leavesCount := range []int{10, 100, 1000} {
		values := make([]string, 0, leavesCount)
		for i := range leavesCount {
			values = append(values, fmt.Sprintf("value_%d", i))
		}
		nodes := newStringNodes(values...)
		b.Run(fmt.Sprintf("Leaves/%d", leavesCount), func(b *testing.B) {
			for b.Loop() {
				var errIter error
				leavesSeen := 0
				for range btree.AllLeaves(b.Context(), nil, nodes, &errIter) {
					leavesSeen++
				}
				if errIter != nil || leavesSeen != leavesCount {
					b.Fatalf("Saw %d leaves with error %v", leavesSeen, errIter)
				}
			}
		})
	}
}
