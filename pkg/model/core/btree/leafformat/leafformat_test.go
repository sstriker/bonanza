// Package leafformat_test contains a throwaway benchmark for
// designs/btree_leaf_format.html. It compares ways of storing the
// leaves of B-trees, by building and reading the same list of paths in
// each of them. It is removed once the leaf format has been decided.
package leafformat_test

import (
	"context"
	"fmt"
	"iter"
	"testing"
	"unicode/utf8"
	"unsafe"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	leafformat_pb "bonanza.build/pkg/proto/model/core/btree/leafformat"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// metadata is the type of references and reference metadata used by
// this benchmark. Created objects are kept in memory, so that they can
// be read back.
type metadata = model_core.CreatedObjectTree

type createdObjectReader struct{}

func (createdObjectReader) ReadObject(ctx context.Context, reference metadata) (model_core.Message[[]byte, metadata], error) {
	return model_core.NewMessage(reference.GetPayload(), object.OutgoingReferencesList[metadata](reference.Metadata)), nil
}

var capturer = model_core.CreatedObjectCapturerFunc[metadata](func(ctx context.Context, createdObject model_core.CreatedObject[metadata]) (metadata, error) {
	return metadata(createdObject), nil
})

// packedNode is a node of a B-tree under construction whose leaves are
// stored in runs. It either holds a single leaf, or a parent. Leaves
// are only combined into runs when the nodes are stored, so that
// chunking still places cuts between individual leaves.
type packedNode[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
] struct {
	protorecord.Built[[]byte]
	isParent bool
}

func (n packedNode[TLeafView, TSummaryView]) IsParent() bool {
	return n.isParent
}

// buildAllPacked combines a list of nodes under construction into a
// list of PackedNode messages, storing consecutive leaves in a single
// run.
func buildAllPacked[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
](nodes []packedNode[TLeafView, TSummaryView]) protorecord.Built[protorecord.RepeatedMessage[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]]] {
	var built []protorecord.Built[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]]
	for i := 0; i < len(nodes); {
		if nodes[i].isParent {
			built = append(built, (&leafformat_pb.PackedNodeBuilder[TLeafView, TSummaryView]{}).
				SetParent(protorecord.BuildPayload[leafformat_pb.PackedNode_ParentView[TLeafView, TSummaryView]](nodes[i].Built)).
				Build())
			i++
			continue
		}
		end := i + 1
		for end < len(nodes) && !nodes[end].isParent {
			end++
		}
		leaves := make([]protorecord.Built[TLeafView], 0, end-i)
		for _, node := range nodes[i:end] {
			leaves = append(leaves, protorecord.BuildPayload[TLeafView](node.Built))
		}
		built = append(built, (&leafformat_pb.PackedNodeBuilder[TLeafView, TSummaryView]{}).
			SetLeaves((&list_pb.ListBuilder[TLeafView]{}).
				SetElements(protorecord.BuildRepeatedMessage(leaves...)).
				Build()).
			Build())
		i = end
	}
	return protorecord.BuildRepeatedMessage(built...)
}

// newPackedBuilder creates a builder of B-trees whose leaves are stored
// in runs, reusing the chunker and the height-aware builder of
// pkg/model/core/btree. Summaries are not supported.
func newPackedBuilder[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TMetadata model_core.ReferenceMetadata,
](
	ctx context.Context,
	options btree.Options[TMetadata],
	creator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]]],
) btree.TreeBuilder[packedNode[TLeafView, TSummaryView], TMetadata] {
	return btree.NewHeightAwareBuilder(
		btree.NewProllyChunkerFactory[packedNode[TLeafView, TSummaryView], TMetadata](options.ChunkingParameters),
		func(list model_core.PatchedMessage[[]packedNode[TLeafView, TSummaryView], TMetadata]) (model_core.PatchedMessage[packedNode[TLeafView, TSummaryView], TMetadata], error) {
			createdObject, err := creator.CreateObject(
				model_core.NewPatchedMessage(
					(&list_pb.ListBuilder[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]]{}).
						SetElements(buildAllPacked(list.Message)).
						Build(),
					list.Patcher,
				),
			)
			if err != nil {
				return model_core.PatchedMessage[packedNode[TLeafView, TSummaryView], TMetadata]{}, err
			}
			metadataEntry, err := createdObject.Value.Capture(ctx, options.Capturer)
			if err != nil {
				return model_core.PatchedMessage[packedNode[TLeafView, TSummaryView], TMetadata]{}, err
			}
			patcher := model_core.NewReferencePatcher[TMetadata]()
			return model_core.NewPatchedMessage(
				packedNode[TLeafView, TSummaryView]{
					Built: (&leafformat_pb.PackedNode_ParentBuilder[TLeafView, TSummaryView]{}).
						SetReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdObject, metadataEntry)).Build()).
						Build().
						Untyped(),
					isParent: true,
				},
				patcher,
			), nil
		},
	)
}

// allLeavesPacked is the counterpart of btree.AllLeaves() for B-trees
// whose leaves are stored in runs.
func allLeavesPacked[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TReference any,
](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]]],
	root model_core.Message[protorecord.RepeatedMessage[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]], TReference],
	errOut *error,
) iter.Seq[model_core.Message[TLeafView, TReference]] {
	type position struct {
		nodes model_core.Message[protorecord.RepeatedMessage[leafformat_pb.PackedNodeView[TLeafView, TSummaryView]], TReference]
		index int
	}
	return func(yield func(model_core.Message[TLeafView, TReference]) bool) {
		stack := []position{{nodes: root}}
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.index >= top.nodes.Message.Len() {
				stack = stack[:len(stack)-1]
				continue
			}
			node := top.nodes.Message.At(top.index)
			nodes := top.nodes
			top.index++

			if leaves := node.GetLeaves(); leaves.IsSet() {
				for leaf := range leaves.GetElements().Values() {
					if !yield(model_core.Nested(nodes, leaf)) {
						return
					}
				}
				continue
			}

			parent := model_core.Nested(nodes, node.GetParent())
			if !parent.Message.IsSet() {
				*errOut = fmt.Errorf("node is neither a run of leaves nor a parent")
				return
			}
			children, err := model_parser.DereferenceList(
				ctx,
				reader,
				model_core.Nested(parent, parent.Message.GetReference()),
				/* requireNonEmpty = */ true,
			)
			if err != nil {
				*errOut = err
				return
			}
			stack = append(stack, position{nodes: children})
		}
	}
}

type (
	stringNodeView       = model_core_btree_pb.NodeView[wellknown.StringValueView, wellknown.EmptyView]
	packedStringNodeView = leafformat_pb.PackedNodeView[wellknown.StringValueView, wellknown.EmptyView]
)

// storedValue is a value containing a list of paths, as it would be
// loaded from storage: the marshaled value, and the objects it refers
// to.
type storedValue struct {
	data     []byte
	metadata []metadata
}

func (v storedValue) outgoingReferences() object.OutgoingReferences[metadata] {
	return object.OutgoingReferencesList[metadata](v.metadata)
}

func newStoredValue[TView protorecord.ValidatedViewConstructor[TView]](value model_core.PatchedMessage[protorecord.Built[TView], metadata]) storedValue {
	_, metadata := value.Patcher.SortAndSetReferences()
	return storedValue{
		data:     util.Must(protorecord.Marshal(value.Message)),
		metadata: metadata,
	}
}

// rawList iterates the elements of a list stored in the list layout,
// validating its header along the way. It is used to determine how fast
// code that is specialized for a single type of node can be.
type rawList struct {
	header   []byte
	payloads []byte
	width    int
	count    int
	index    int
	start    int
	current  int
	valid    bool
}

func (l *rawList) readInteger(i int) int {
	v := 0
	for j := l.width - 1; j >= 0; j-- {
		v = v<<8 | int(l.header[i*l.width+j])
	}
	return v
}

func newRawList(b []byte) rawList {
	l := rawList{width: protorecord.ListWidthBytes(len(b))}
	if len(b) < l.width {
		return l
	}
	l.header = b
	l.current = l.readInteger(0)
	l.count = l.current>>1 + 1
	if l.count*l.width > len(b) {
		return rawList{}
	}
	l.payloads = b[l.count*l.width:]
	l.valid = true
	return l
}

// next returns the next element, and whether it is flagged as
// containing links.
func (l *rawList) next() ([]byte, bool, bool) {
	if l.index >= l.count {
		return nil, false, false
	}
	flagged := l.current&1 != 0
	l.index++
	end := len(l.payloads)
	if l.index < l.count {
		l.current = l.readInteger(l.index)
		end = l.current >> 1
		if end < l.start || end > len(l.payloads) {
			l.valid = false
			return nil, false, false
		}
	}
	element := l.payloads[l.start:end]
	l.start = end
	return element, flagged, true
}

func BenchmarkLeafFormat(b *testing.B) {
	ctx := b.Context()

	// Use the chunking parameters of bonanza_bazel, and cache
	// parsed objects like bonanza_builder, as BenchmarkGlob does.
	referenceFormat := object.SHA256V1ReferenceFormat
	options := btree.Options[metadata]{
		Capturer:           capturer,
		ChunkingParameters: util.Must(chunking.NewParameters(8*1024, 8*8*1024, referenceFormat)),
	}
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	ingester := model_parser.NewParsedObjectPoolIngester(
		model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1<<20, 1<<30),
		createdObjectReader{},
	)
	encodedObjectParser := model_parser.NewEncodedObjectParser[metadata](encoder)

	nodeCreator := model_core.NewDeterministicMessageObjectCreator[metadata, list_pb.ListView[stringNodeView]](referenceFormat, encoder)
	nodeReader := model_parser.LookupParsedObjectReader(
		ingester,
		model_parser.NewChainedObjectParser(
			encodedObjectParser,
			model_parser.NewProtoObjectParser[metadata, list_pb.ListView[stringNodeView]](),
		),
	)
	packedCreator := model_core.NewDeterministicMessageObjectCreator[metadata, list_pb.ListView[packedStringNodeView]](referenceFormat, encoder)
	packedReader := model_parser.LookupParsedObjectReader(
		ingester,
		model_parser.NewChainedObjectParser(
			encodedObjectParser,
			model_parser.NewProtoObjectParser[metadata, list_pb.ListView[packedStringNodeView]](),
		),
	)

	// A plain repeated field, as used by Glob before its matched
	// paths were stored as a B-tree.
	buildPlain := func(paths []string) model_core.PatchedMessage[protorecord.Built[leafformat_pb.PlainPathsView], metadata] {
		return model_core.NewSimplePatchedMessage[metadata]((&leafformat_pb.PlainPathsBuilder{}).
			SetPaths(protorecord.BuildRepeatedString(paths...)).
			Build())
	}
	readPlain := func(v storedValue) []string {
		view := util.Must(protorecord.Parse[leafformat_pb.PlainPathsView](v.data, len(v.metadata)))
		return view.GetPaths().ToSlice()
	}
	readPlainAppend := func(v storedValue) []string {
		view := util.Must(protorecord.Parse[leafformat_pb.PlainPathsView](v.data, len(v.metadata)))
		var paths []string
		for path := range view.GetPaths().Values() {
			paths = append(paths, path)
		}
		return paths
	}
	iteratePlain := func(v storedValue) int {
		view := util.Must(protorecord.Parse[leafformat_pb.PlainPathsView](v.data, len(v.metadata)))
		sizeBytes := 0
		for path := range view.GetPaths().Values() {
			sizeBytes += len(path)
		}
		return sizeBytes
	}

	// The current format: every leaf is a Node message of its own.
	buildNode := func(paths []string) model_core.PatchedMessage[protorecord.Built[list_pb.ListView[stringNodeView]], metadata] {
		builder := btree.NewBuilder(
			ctx,
			options,
			nodeCreator,
			btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}),
		)
		defer builder.Discard()
		for _, path := range paths {
			if err := builder.PushLeaf(model_core.NewSimplePatchedMessage[metadata](wellknown.NewStringValue(path)), struct{}{}); err != nil {
				b.Fatal(err)
			}
		}
		root := util.Must(builder.FinalizeList())
		return model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[stringNodeView]{}).
				SetElements(btree.BuildAll(root.Message)).
				Build(),
			root.Patcher,
		)
	}
	readNode := func(v storedValue) []string {
		view := util.Must(protorecord.Parse[list_pb.ListView[stringNodeView]](v.data, len(v.metadata)))
		var paths []string
		var errIter error
		for leaf := range btree.AllLeaves(ctx, nodeReader, model_core.NewMessage(view.GetElements(), v.outgoingReferences()), &errIter) {
			paths = append(paths, leaf.Message.GetValue())
		}
		if errIter != nil {
			b.Fatal(errIter)
		}
		return paths
	}
	iterateNode := func(v storedValue) int {
		view := util.Must(protorecord.Parse[list_pb.ListView[stringNodeView]](v.data, len(v.metadata)))
		sizeBytes := 0
		var errIter error
		for leaf := range btree.AllLeaves(ctx, nodeReader, model_core.NewMessage(view.GetElements(), v.outgoingReferences()), &errIter) {
			sizeBytes += len(leaf.Message.GetValue())
		}
		if errIter != nil {
			b.Fatal(errIter)
		}
		return sizeBytes
	}

	// The current format, read by code that is specialized for
	// nodes whose leaves are google.protobuf.StringValue messages,
	// validating and reading the leaves in a single pass. This is
	// only implemented for B-trees that fit in their root. It is a
	// lower bound for what generated code that is specific to an
	// instance of Node could achieve.
	readNodeSpecialized := func(v storedValue) []string {
		// Presence mask of a record only holding field 1, stored
		// in the list layout.
		if len(v.data) < 1 || v.data[0] != 1<<2|byte(protorecord.FieldLayoutListOfFlaggedElements) {
			b.Fatal("value is not a list of nodes")
		}
		l := newRawList(v.data[1:])
		var paths []string
		for {
			node, flagged, ok := l.next()
			if !ok {
				break
			}
			// Both the node and the leaf are records only
			// holding field 1, without any links.
			if flagged || len(node) < 3 || node[0] != 1<<2 || node[1] != 1<<2 || !utf8.Valid(node[2:]) {
				b.Fatal("node is not a leaf holding a non-empty string")
			}
			paths = append(paths, unsafe.String(&node[2], len(node)-2))
		}
		if !l.valid {
			b.Fatal("invalid list")
		}
		return paths
	}

	// The prototype: leaves are stored in runs.
	buildPacked := func(paths []string) model_core.PatchedMessage[protorecord.Built[list_pb.ListView[packedStringNodeView]], metadata] {
		builder := newPackedBuilder(ctx, options, packedCreator)
		defer builder.Discard()
		for _, path := range paths {
			if err := builder.PushChild(model_core.NewSimplePatchedMessage[metadata](packedNode[wellknown.StringValueView, wellknown.EmptyView]{
				Built: wellknown.NewStringValue(path).Untyped(),
			})); err != nil {
				b.Fatal(err)
			}
		}
		root := util.Must(builder.FinalizeList())
		return model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[packedStringNodeView]{}).
				SetElements(buildAllPacked(root.Message)).
				Build(),
			root.Patcher,
		)
	}
	readPacked := func(v storedValue) []string {
		view := util.Must(protorecord.Parse[list_pb.ListView[packedStringNodeView]](v.data, len(v.metadata)))
		var paths []string
		var errIter error
		for leaf := range allLeavesPacked(ctx, packedReader, model_core.NewMessage(view.GetElements(), v.outgoingReferences()), &errIter) {
			paths = append(paths, leaf.Message.GetValue())
		}
		if errIter != nil {
			b.Fatal(errIter)
		}
		return paths
	}
	iteratePacked := func(v storedValue) int {
		view := util.Must(protorecord.Parse[list_pb.ListView[packedStringNodeView]](v.data, len(v.metadata)))
		sizeBytes := 0
		var errIter error
		for leaf := range allLeavesPacked(ctx, packedReader, model_core.NewMessage(view.GetElements(), v.outgoingReferences()), &errIter) {
			sizeBytes += len(leaf.Message.GetValue())
		}
		if errIter != nil {
			b.Fatal(errIter)
		}
		return sizeBytes
	}

	// Runs that hold strings directly, which templates can't
	// express. Only implemented for B-trees that fit in their root.
	buildScalar := func(paths []string) model_core.PatchedMessage[protorecord.Built[leafformat_pb.ScalarPathsView], metadata] {
		return model_core.NewSimplePatchedMessage[metadata]((&leafformat_pb.ScalarPathsBuilder{}).
			SetNodes(protorecord.BuildRepeatedMessage((&leafformat_pb.ScalarNodeBuilder{}).
				SetLeaves((&leafformat_pb.ScalarNode_LeavesBuilder{}).
					SetValues(protorecord.BuildRepeatedString(paths...)).
					Build()).
				Build())).
			Build())
	}
	readScalar := func(v storedValue) []string {
		view := util.Must(protorecord.Parse[leafformat_pb.ScalarPathsView](v.data, len(v.metadata)))
		var paths []string
		for node := range view.GetNodes().Values() {
			for path := range node.GetLeaves().GetValues().Values() {
				paths = append(paths, path)
			}
		}
		return paths
	}

	type format struct {
		name     string
		build    func(paths []string) storedValue
		discard  func(paths []string)
		read     func(v storedValue) []string
		iterate  func(v storedValue) int
		rootOnly bool
	}
	formats := []format{
		{
			name:    "Plain",
			build:   func(paths []string) storedValue { return newStoredValue(buildPlain(paths)) },
			discard: func(paths []string) { v := buildPlain(paths); v.Discard() },
			read:    readPlain,
			iterate: iteratePlain,
		},
		{
			name:  "PlainAppend",
			build: func(paths []string) storedValue { return newStoredValue(buildPlain(paths)) },
			read:  readPlainAppend,
		},
		{
			name:    "Node",
			build:   func(paths []string) storedValue { return newStoredValue(buildNode(paths)) },
			discard: func(paths []string) { v := buildNode(paths); v.Discard() },
			read:    readNode,
			iterate: iterateNode,
		},
		{
			name:     "NodeSpecialized",
			build:    func(paths []string) storedValue { return newStoredValue(buildNode(paths)) },
			read:     readNodeSpecialized,
			rootOnly: true,
		},
		{
			name:    "Packed",
			build:   func(paths []string) storedValue { return newStoredValue(buildPacked(paths)) },
			discard: func(paths []string) { v := buildPacked(paths); v.Discard() },
			read:    readPacked,
			iterate: iteratePacked,
		},
		{
			name:     "PackedScalar",
			build:    func(paths []string) storedValue { return newStoredValue(buildScalar(paths)) },
			read:     readScalar,
			rootOnly: true,
		},
	}

	for _, pathsCount := range []int{10, 100, 1000, 10000, 60000} {
		// The same paths as BenchmarkGlob.
		paths := make([]string, 0, pathsCount)
		for i := range pathsCount {
			paths = append(paths, fmt.Sprintf("include/d%04d/source_file_%06d.h", i/100, i))
		}
		pathsSizeBytes := 0
		for _, path := range paths {
			pathsSizeBytes += len(path)
		}

		for _, f := range formats {
			if f.rootOnly && pathsCount > 100 {
				continue
			}
			v := f.build(paths)
			require.Equal(b, paths, f.read(v))

			objectsCount, objectsSizeBytes := 0, 0
			var addObjects func(objects []metadata)
			addObjects = func(objects []metadata) {
				for _, o := range objects {
					objectsCount++
					objectsSizeBytes += o.GetSizeBytes()
					addObjects(o.Metadata)
				}
			}
			addObjects(v.metadata)

			if f.discard != nil {
				b.Run(fmt.Sprintf("Build/%d/%s", pathsCount, f.name), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						f.discard(paths)
					}
				})
			}
			b.Run(fmt.Sprintf("Read/%d/%s", pathsCount, f.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					f.read(v)
				}
				b.ReportMetric(float64(len(v.data)), "value-bytes")
				b.ReportMetric(float64(objectsCount), "objects")
				b.ReportMetric(float64(objectsSizeBytes), "object-bytes")
			})
			if f.iterate != nil {
				require.Equal(b, pathsSizeBytes, f.iterate(v))
				b.Run(fmt.Sprintf("Iterate/%d/%s", pathsCount, f.name), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						f.iterate(v)
					}
				})
			}
		}
	}
}
