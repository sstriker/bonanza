package btree_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// newTestBuilderFactory returns a function for creating Builders of
// B-trees whose objects are discarded, as only the roots of the B-trees
// are of interest.
func newTestBuilderFactory[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
](minimumSizeBytes uint32, summarizer btree.Summarizer[TLeafView, TSummaryView, TSummary]) func(ctx context.Context) btree.Builder[TLeafView, TSummaryView, TSummary, model_core.NoopReferenceMetadata] {
	options := btree.Options[model_core.NoopReferenceMetadata]{
		Capturer:           model_core.DiscardingCreatedObjectCapturer,
		ChunkingParameters: util.Must(chunking.NewParameters(minimumSizeBytes, 8*minimumSizeBytes, object.SHA256V1ReferenceFormat)),
	}
	creator := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, list_pb.ListView[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil))
	return func(ctx context.Context) btree.Builder[TLeafView, TSummaryView, TSummary, model_core.NoopReferenceMetadata] {
		return btree.NewBuilder(ctx, options, creator, summarizer)
	}
}

// testLeavesPusher inserts leaves into a B-tree.
type testLeavesPusher[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
] func(tb testing.TB, builder btree.Builder[TLeafView, TSummaryView, TSummary, model_core.NoopReferenceMetadata])

// newTestPathsPusher returns a function that inserts paths of source
// files into a B-tree, similar to the ones matched by glob(). Each of
// them is stored in a leaf of type google.protobuf.StringValue.
func newTestPathsPusher(count int) testLeavesPusher[wellknown.StringValueView, wellknown.EmptyView, struct{}] {
	paths := make([]string, 0, count)
	for i := range count {
		paths = append(paths, fmt.Sprintf("include/source_file_%06d.h", i))
	}
	return func(tb testing.TB, builder btree.Builder[wellknown.StringValueView, wellknown.EmptyView, struct{}, model_core.NoopReferenceMetadata]) {
		patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
		for _, path := range paths {
			if err := builder.PushLeaf(model_core.NewPatchedMessage(*(&wellknown.StringValueBuilder{}).SetValue(path), patcher), struct{}{}); err != nil {
				tb.Fatal(err)
			}
		}
	}
}

// newTestIntegersPusher returns a function that inserts integers into a
// B-tree. Each of them is stored in a leaf of type
// google.protobuf.UInt64Value.
func newTestIntegersPusher(count int) testLeavesPusher[wellknown.UInt64ValueView, wellknown.EmptyView, struct{}] {
	return func(tb testing.TB, builder btree.Builder[wellknown.UInt64ValueView, wellknown.EmptyView, struct{}, model_core.NoopReferenceMetadata]) {
		patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
		for i := range count {
			if err := builder.PushLeaf(
				model_core.NewPatchedMessage(
					*(&wellknown.UInt64ValueBuilder{}).SetValue(uint64(i) * uint64(i)),
					patcher,
				),
				struct{}{},
			); err != nil {
				tb.Fatal(err)
			}
		}
	}
}

// newTestFilePartsPusherFactory returns a function for creating
// functions that insert parts of a file into a B-tree. The leaves
// contain nested messages.
//
// The provided callback determines which chunk is stored at a given
// index, if any. Leaves of chunks contain a reference, while the other
// leaves are holes that don't contain any.
func newTestFilePartsPusherFactory(getChunk func(index int) (int, bool)) func(count int) testLeavesPusher[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64] {
	return func(count int) testLeavesPusher[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64] {
		references := make([]object.LocalReference, count)
		for i := range count {
			if chunk, ok := getChunk(i); ok {
				digest := sha256.Sum256(binary.LittleEndian.AppendUint32(nil, uint32(chunk)))
				references[i] = object.MustNewSHA256V1LocalReference(hex.EncodeToString(digest[:]), uint32(chunk+1), 0, 0, 0)
			}
		}
		return func(tb testing.TB, builder btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64, model_core.NoopReferenceMetadata]) {
			patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
			for i, reference := range references {
				chunk, ok := getChunk(i)
				sizeBytes := uint64(i + 1)
				if ok {
					sizeBytes = uint64(chunk + 1)
				}
				part := (&model_filesystem_pb.FilePartBuilder{}).
					SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
						SetTotalSizeBytes(sizeBytes).
						Build())
				if ok {
					part.SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
						SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
							LocalReference: reference,
						})).
						Build())
				} else {
					part.SetHole((&wellknown.EmptyBuilder{}).Build())
				}
				if err := builder.PushLeaf(model_core.NewPatchedMessage(*part, patcher), sizeBytes); err != nil {
					tb.Fatal(err)
				}
			}
		}
	}
}

var (
	pathsSummarizer     = btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{})
	integersSummarizer  = btree.Summarizer[wellknown.UInt64ValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.UInt64ValueView]{})
	filePartsSummarizer = btree.Summarizer[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64](sizeSummarizer{})

	newTestHolesPusher  = newTestFilePartsPusherFactory(func(index int) (int, bool) { return 0, false })
	newTestChunksPusher = newTestFilePartsPusherFactory(func(index int) (int, bool) { return index, true })
)

// getRootDigest finalizes a B-tree, and returns a digest of the root
// of the B-tree and its outgoing references. As outgoing references
// contain the digests of the objects they refer to, it covers the
// contents of the entire B-tree.
func getRootDigest[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
](t *testing.T, builder btree.Builder[TLeafView, TSummaryView, TSummary, model_core.NoopReferenceMetadata]) string {
	root, err := builder.FinalizeList()
	require.NoError(t, err)
	references, _ := root.Patcher.SortAndSetReferences()
	hasher := sha256.New()
	hasher.Write(util.Must(protorecord.Marshal((&list_pb.ListBuilder[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]{}).
		SetElements(btree.BuildAll(root.Message)).
		Build())))
	for _, reference := range references {
		hasher.Write(reference.GetRawReference())
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// testBuilderRootDigests builds B-trees of various sizes, and compares
// their roots against known digests.
func testBuilderRootDigests[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
](
	t *testing.T,
	name string,
	minimumSizeBytes uint32,
	summarizer btree.Summarizer[TLeafView, TSummaryView, TSummary],
	newLeavesPusher func(count int) testLeavesPusher[TLeafView, TSummaryView, TSummary],
	rootDigests map[int]string,
) {
	newBuilder := newTestBuilderFactory(minimumSizeBytes, summarizer)
	for _, leavesCount := range slices.Sorted(maps.Keys(rootDigests)) {
		t.Run(fmt.Sprintf("%s%d/MinimumSize%d", name, leavesCount, minimumSizeBytes), func(t *testing.T) {
			builder := newBuilder(t.Context())
			defer builder.Discard()
			newLeavesPusher(leavesCount)(t, builder)
			require.Equal(t, rootDigests[leavesCount], getRootDigest(t, builder))
		})
	}
}

func TestBuilderRootDigest(t *testing.T) {
	// Changes to the builder that affect how nodes are spread out
	// across objects, or how these objects are encoded, prevent
	// values that were cached by earlier versions from being
	// reused. Compare the roots of some B-trees against known
	// digests, so that such changes are not made by accident. If a
	// change is intentional, the digests need to be updated.
	testBuilderRootDigests(t, "Paths", 8*1024, pathsSummarizer, newTestPathsPusher, map[int]string{
		0:     "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		1:     "9f2676f2bc3d4a21b54664ed165754e13d7deb2c9637642487d242512f735561",
		10:    "22b927c4e2651d2319e0e0d302d3b74efe24f94899e7a42563e1c6647257a709",
		100:   "69b565e556de3cbc6cb2aaf262cc46f5ecab090988bc8602671eecbd49b9d13a",
		1000:  "2fd210e152fb2dffa86d87e23caf6e06659bd6dad0a6424a67eb5c0c0541a172",
		10000: "8b551ea8d258a84c0eb3c613ec6fed97caa68c27ab8f8bf471bd46972c731ad3",
		60000: "c3730ea0afff33a3dbe2f523d9862fb5ed395e3244b6dbf951b1b7b7d9d4573f",
	})
	testBuilderRootDigests(t, "Paths", 1024, pathsSummarizer, newTestPathsPusher, map[int]string{
		10000: "771d979117cd1afd389e7d1eb6fc8844d775f5fe748532c5e0f60a4291231a00",
	})
	testBuilderRootDigests(t, "Integers", 8*1024, integersSummarizer, newTestIntegersPusher, map[int]string{
		1:     "b4cc09a903fa62a167ff8ad0e48085c54509806d3d259a89c43d2d3d16da6eb0",
		100:   "7ea37d736ac5e0cfe8bde6c71d8d5f0a13999caff69a0a610990a2a3f30b8d05",
		3000:  "402930a7c0143713a63e40454d759cf75ba88e393e55e90a38117a175a053d45",
		60000: "5a0aca3201f8c4568816a908f0eb64a576cad80ac51a464ececc52f72f13bd8e",
	})
	testBuilderRootDigests(t, "Holes", 8*1024, filePartsSummarizer, newTestHolesPusher, map[int]string{
		1:     "4912cb040e54e72a25de64f88ade8d3d4e2da41dd044ccdf603f53ac47dd8ca2",
		100:   "7aa856764e2ecca4c763fc92a363bde28252aceedd5cc7b49121a7a264b523c2",
		3000:  "9b296e780d6dfc8214eb3e3ca1b6f47f2f4c41fc5e6ebab37f154ac4be795153",
		60000: "45435e339e0e5427ed8f8a17c7c9ca6383f09ce3d836d5fbcc97ece37cf7a5a9",
	})
	testBuilderRootDigests(t, "Chunks", 8*1024, filePartsSummarizer, newTestChunksPusher, map[int]string{
		1:     "1e00645fc9fa3b8882b5cc2cfd268d695de25cd62299b6ee8ee54fea6cf02ffc",
		100:   "3e9921f67d30eb6a6b2d3a8dd9b1d78ddd0a865b9ffe87cc57b1b33d383031c1",
		3000:  "375be6802ba580d9573a17eea48d196c1092f69c93beb9c0cfb0cb498a3bd0c6",
		60000: "3b64c97d4b30babc5d68c060190d292176a7fc05155437727bc0ff26489b2f7c",
	})

	// Interleave holes and chunks. As leaves are placed at a level
	// corresponding to their height, holes followed by chunks cause
	// the lower level to be drained. Successive chunks are
	// identical, so that objects contain multiple references to
	// them that need to be deduplicated.
	testBuilderRootDigests(t, "HolesAndChunks", 1024, filePartsSummarizer, newTestFilePartsPusherFactory(func(index int) (int, bool) {
		return index / 7, index%7 >= 3
	}), map[int]string{
		5000: "086890bcabbf398828bc3ec97f6e330524ffc3bcc4849a3ab57f8e7204871b29",
	})
}

func TestBuilderPushLeaf(t *testing.T) {
	// PushLeaf() stores leaves differently, depending on their size
	// and whether they contain references. This should not affect
	// the B-tree that is built. Compare against B-trees that are
	// built by calling PushChild(), which always keeps leaves in the
	// form in which they are provided.
	type fileBuilder = btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64, model_core.NoopReferenceMetadata]
	type leaf struct {
		sizeBytes                   uint64
		hasReference                bool
		decodingParametersSizeBytes int
	}
	newLeaf := func(l leaf, patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) *model_filesystem_pb.FilePartBuilder {
		part := (&model_filesystem_pb.FilePartBuilder{}).
			SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
				SetTotalSizeBytes(l.sizeBytes).
				Build())
		if !l.hasReference {
			return part.SetHole((&wellknown.EmptyBuilder{}).Build())
		}
		digest := sha256.Sum256(binary.LittleEndian.AppendUint64(nil, l.sizeBytes))
		return part.SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: object.MustNewSHA256V1LocalReference(hex.EncodeToString(digest[:]), uint32(l.sizeBytes), 0, 0, 0),
			})).
			SetDecodingParameters(make([]byte, l.decodingParametersSizeBytes)).
			Build())
	}

	newBuilder := newTestBuilderFactory(1024, filePartsSummarizer)
	random := rand.New(rand.NewPCG(1, 2))
	for _, leavesCount := range []int{0, 1, 2, 3, 10, 100, 1000, 10000} {
		for _, referencesPercentage := range []int{0, 10, 90, 100} {
			t.Run(fmt.Sprintf("Leaves%d/References%d", leavesCount, referencesPercentage), func(t *testing.T) {
				expectedList, expectedSingle := newBuilder(t.Context()), newBuilder(t.Context())
				actualList, actualSingle := newBuilder(t.Context()), newBuilder(t.Context())
				actualBuilders := []fileBuilder{actualList, actualSingle}
				reusedPatcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
				for i := range leavesCount {
					l := leaf{
						sizeBytes:                   uint64(i + 1),
						hasReference:                random.IntN(100) < referencesPercentage,
						decodingParametersSizeBytes: random.IntN(50),
					}
					pushNode := func(builder fileBuilder) {
						patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
						node := btree.NewLeaf[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView](newLeaf(l, patcher).Build(), l.sizeBytes)
						require.NoError(t, builder.PushChild(model_core.NewPatchedMessage(node, patcher)))
					}
					pushNode(expectedList)
					pushNode(expectedSingle)

					// Alternate between the ways in which
					// leaves can be inserted.
					method := random.IntN(10)
					for _, builder := range actualBuilders {
						switch method {
						case 0:
							pushNode(builder)
						case 1:
							patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
							require.NoError(t, builder.PushLeaf(model_core.NewPatchedMessage(newLeaf(l, patcher).Build(), patcher), l.sizeBytes))
						default:
							require.NoError(t, builder.PushLeaf(model_core.NewPatchedMessage(*newLeaf(l, reusedPatcher), reusedPatcher), l.sizeBytes))
							require.Zero(t, reusedPatcher.GetHeight())
						}
					}
				}
				require.Equal(t, getRootDigest(t, expectedList), getRootDigest(t, actualList))

				expectedNode, err := expectedSingle.FinalizeSingle()
				require.NoError(t, err)
				actualNode, err := actualSingle.FinalizeSingle()
				require.NoError(t, err)
				expectedReferences, _ := expectedNode.Patcher.SortAndSetReferences()
				actualReferences, _ := actualNode.Patcher.SortAndSetReferences()
				require.Equal(t, expectedReferences, actualReferences)
				require.Equal(t, expectedNode.Message.AppendTo(nil), actualNode.Message.AppendTo(nil))
			})
		}
	}

	t.Run("Large", func(t *testing.T) {
		// Leaves whose sizes are close to the maximum size for
		// marshaling them immediately. Those below the limit
		// are marshaled, while others are kept as is.
		newBuilder := newTestBuilderFactory(1024, pathsSummarizer)
		expected, actual := newBuilder(t.Context()), newBuilder(t.Context())
		patcher := model_core.NewReferencePatcher[model_core.NoopReferenceMetadata]()
		for i := range 1000 {
			value := strings.Repeat("x", 1000+i%50) + fmt.Sprintf("%d", i)
			require.NoError(t, expected.PushChild(model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
				btree.NewLeaf[wellknown.StringValueView, wellknown.EmptyView](wellknown.NewStringValue(value), struct{}{}),
			)))
			require.NoError(t, actual.PushLeaf(model_core.NewPatchedMessage(*(&wellknown.StringValueBuilder{}).SetValue(value), patcher), struct{}{}))
		}
		require.Equal(t, getRootDigest(t, expected), getRootDigest(t, actual))
	})

	t.Run("Allocations", func(t *testing.T) {
		// Building B-trees should not require memory to be
		// allocated for every leaf, if these are small and
		// don't contain any references.
		newBuilder := newTestBuilderFactory(8*1024, pathsSummarizer)
		pushLeaves := newTestPathsPusher(1000)
		require.Less(t, testing.AllocsPerRun(10, func() {
			builder := newBuilder(t.Context())
			pushLeaves(t, builder)
			if _, err := builder.FinalizeList(); err != nil {
				t.Fatal(err)
			}
		}), 500.0)
	})
}

// benchmarkBuilder measures how long it takes to construct leaves and
// build B-trees out of them, using the chunking parameters of
// bonanza_bazel. Small B-trees end up being stored in their root, while
// large ones span many objects.
func benchmarkBuilder[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
](
	b *testing.B,
	name string,
	summarizer btree.Summarizer[TLeafView, TSummaryView, TSummary],
	newLeavesPusher func(count int) testLeavesPusher[TLeafView, TSummaryView, TSummary],
) {
	newBuilder := newTestBuilderFactory(8*1024, summarizer)
	for _, leavesCount := range []int{1, 10, 100, 1000, 60000} {
		pushLeaves := newLeavesPusher(leavesCount)
		b.Run(fmt.Sprintf("%s/%d", name, leavesCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				builder := newBuilder(b.Context())
				pushLeaves(b, builder)
				root, err := builder.FinalizeList()
				if err != nil {
					b.Fatal(err)
				}
				root.Discard()
			}
		})
	}
}

func BenchmarkBuilder(b *testing.B) {
	benchmarkBuilder(b, "Paths", pathsSummarizer, newTestPathsPusher)
	benchmarkBuilder(b, "Integers", integersSummarizer, newTestIntegersPusher)
	benchmarkBuilder(b, "Holes", filePartsSummarizer, newTestHolesPusher)
	benchmarkBuilder(b, "Chunks", filePartsSummarizer, newTestChunksPusher)
}
