package btree_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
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
}

// createdObjectReader reads objects that are kept in memory after
// having been created.
type createdObjectReader struct{}

func (createdObjectReader) ReadObject(ctx context.Context, reference model_core.CreatedObjectTree) (model_core.Message[[]byte, model_core.CreatedObjectTree], error) {
	return model_core.NewMessage(
		reference.GetPayload(),
		object.OutgoingReferences[model_core.CreatedObjectTree](object.OutgoingReferencesList[model_core.CreatedObjectTree](reference.Metadata)),
	), nil
}

func BenchmarkAllLeaves(b *testing.B) {
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	reader := model_parser.LookupParsedObjectReader(
		model_parser.NewParsedObjectPoolIngester(
			model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1<<20, 1<<30),
			createdObjectReader{},
		),
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[model_core.CreatedObjectTree](encoder),
			model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[stringNodeView]](),
		),
	)

	for _, leavesCount := range []int{10, 100, 1000, 60000} {
		values := make([]string, 0, leavesCount)
		for i := range leavesCount {
			values = append(values, fmt.Sprintf("value_%d", i))
		}

		// Iterate B-trees that only consist of leaves stored
		// inline, which is how small lists are stored.
		nodes := newStringNodes(values...)
		b.Run(fmt.Sprintf("Leaves/%d", leavesCount), func(b *testing.B) {
			b.ReportAllocs()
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

		// Parse a list that is part of another message, and
		// gather its values. Large lists are stored in objects
		// of their own, which are only parsed once.
		builder := btree.NewBuilder(
			b.Context(),
			btree.Options[model_core.CreatedObjectTree]{
				Capturer: model_core.CreatedObjectCapturerFunc[model_core.CreatedObjectTree](func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
					return model_core.CreatedObjectTree(createdObject), nil
				}),
				ChunkingParameters: util.Must(chunking.NewParameters(8*1024, 8*8*1024, object.SHA256V1ReferenceFormat)),
			},
			model_core.NewDeterministicMessageObjectCreator[model_core.CreatedObjectTree, list_pb.ListView[stringNodeView]](object.SHA256V1ReferenceFormat, encoder),
			btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}),
		)
		for _, value := range values {
			require.NoError(b, builder.PushLeaf(model_core.NewSimplePatchedMessage[model_core.CreatedObjectTree](wellknown.NewStringValue(value)), struct{}{}))
		}
		root := util.Must(builder.FinalizeList())
		builder.Discard()
		_, objects := root.Patcher.SortAndSetReferences()
		outgoingReferences := object.OutgoingReferences[model_core.CreatedObjectTree](object.OutgoingReferencesList[model_core.CreatedObjectTree](objects))
		data := util.Must(protorecord.Marshal((&list_pb.ListBuilder[stringNodeView]{}).SetElements(btree.BuildAll(root.Message)).Build()))
		b.Run(fmt.Sprintf("Read/%d", leavesCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				list, err := protorecord.Parse[list_pb.ListView[stringNodeView]](data, len(objects))
				if err != nil {
					b.Fatal(err)
				}
				var valuesSeen []string
				var errIter error
				for leaf := range btree.AllLeaves(b.Context(), reader, model_core.NewMessage(list.GetElements(), outgoingReferences), &errIter) {
					valuesSeen = append(valuesSeen, leaf.Message.GetValue())
				}
				if errIter != nil || len(valuesSeen) != leavesCount {
					b.Fatalf("Saw %d leaves with error %v", len(valuesSeen), errIter)
				}
			}
		})
	}
}

// benchmarkReadLeaves measures how long it takes to parse a list of
// leaves that is part of another message, and to iterate it. The leaves
// are created by calling newLeaf with their index.
func benchmarkReadLeaves[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
](b *testing.B, name string, newLeaf func(index int) protorecord.Built[TLeafView]) {
	type nodeView = model_core_btree_pb.NodeView[TLeafView, TSummaryView]
	for _, leavesCount := range []int{2, 10, 100, 1000} {
		nodes := make([]protorecord.Built[nodeView], 0, leavesCount)
		for i := range leavesCount {
			nodes = append(nodes, (&model_core_btree_pb.NodeBuilder[TLeafView, TSummaryView]{}).SetLeaf(newLeaf(i)).Build())
		}
		data := util.Must(protorecord.Marshal((&list_pb.ListBuilder[nodeView]{}).SetElements(protorecord.BuildRepeatedMessage(nodes...)).Build()))
		b.Run(fmt.Sprintf("%s/%d", name, leavesCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				list, err := protorecord.Parse[list_pb.ListView[nodeView]](data, leavesCount)
				if err != nil {
					b.Fatal(err)
				}
				var errIter error
				leavesSeen := 0
				for range btree.AllLeaves(b.Context(), nil, model_core.NewSimpleMessage[object.LocalReference](list.GetElements()), &errIter) {
					leavesSeen++
				}
				if errIter != nil || leavesSeen != leavesCount {
					b.Fatalf("Saw %d leaves with error %v", leavesSeen, errIter)
				}
			}
		})
	}
}

// BenchmarkReadLeafTypes measures how long it takes to read B-trees
// whose leaves are more complex than a single string.
func BenchmarkReadLeafTypes(b *testing.B) {
	newValue := func(s string) protorecord.Built[model_starlark_pb.ValueView] {
		return (&model_starlark_pb.ValueBuilder{}).
			SetStr((&model_filesystem_pb.MaybeInlineFileContentsBuilder{}).SetContentsInline([]byte(s)).Build()).
			Build()
	}
	benchmarkReadLeaves[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView](b, "StarlarkList", func(index int) protorecord.Built[model_starlark_pb.ValueView] {
		return newValue(fmt.Sprintf("value_%d", index))
	})
	benchmarkReadLeaves[model_starlark_pb.Dict_EntryView, wellknown.EmptyView](b, "StarlarkDict", func(index int) protorecord.Built[model_starlark_pb.Dict_EntryView] {
		return (&model_starlark_pb.Dict_EntryBuilder{}).
			SetKey(newValue(fmt.Sprintf("key_%d", index))).
			SetValue(newValue(fmt.Sprintf("value_%d", index))).
			Build()
	})
	benchmarkReadLeaves[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView](b, "FileContents", func(index int) protorecord.Built[model_filesystem_pb.FilePartView] {
		// Every leaf refers to an object.
		return (&model_filesystem_pb.FilePartBuilder{}).
			SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).SetReference(new(model_core_pb.Reference(index))).Build()).
			SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(65536).SetUtf8Stat(12345).Build()).
			Build()
	})
}
