package btree_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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

// newTestPaths returns a list of paths of source files, similar to the
// ones matched by glob().
func newTestPaths(count int) []string {
	paths := make([]string, 0, count)
	for i := range count {
		paths = append(paths, fmt.Sprintf("include/source_file_%06d.h", i))
	}
	return paths
}

// pushTestPaths inserts paths into a B-tree, storing each of them in a
// leaf of type google.protobuf.StringValue.
func pushTestPaths(tb testing.TB, builder btree.Builder[wellknown.StringValueView, wellknown.EmptyView, struct{}, model_core.NoopReferenceMetadata], paths []string) {
	for _, path := range paths {
		if err := builder.PushLeaf(model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](wellknown.NewStringValue(path)), struct{}{}); err != nil {
			tb.Fatal(err)
		}
	}
}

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

func TestBuilderRootDigest(t *testing.T) {
	// Changes to the builder that affect how nodes are spread out
	// across objects, or how these objects are encoded, prevent
	// values that were cached by earlier versions from being
	// reused. Compare the roots of some B-trees against known
	// digests, so that such changes are not made by accident. If a
	// change is intentional, the digests need to be updated.
	for _, test := range []struct {
		pathsCount       int
		minimumSizeBytes uint32
		rootDigest       string
	}{
		{0, 8 * 1024, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{1, 8 * 1024, "9f2676f2bc3d4a21b54664ed165754e13d7deb2c9637642487d242512f735561"},
		{10, 8 * 1024, "22b927c4e2651d2319e0e0d302d3b74efe24f94899e7a42563e1c6647257a709"},
		{100, 8 * 1024, "69b565e556de3cbc6cb2aaf262cc46f5ecab090988bc8602671eecbd49b9d13a"},
		{1000, 8 * 1024, "2fd210e152fb2dffa86d87e23caf6e06659bd6dad0a6424a67eb5c0c0541a172"},
		{10000, 8 * 1024, "8b551ea8d258a84c0eb3c613ec6fed97caa68c27ab8f8bf471bd46972c731ad3"},
		{60000, 8 * 1024, "c3730ea0afff33a3dbe2f523d9862fb5ed395e3244b6dbf951b1b7b7d9d4573f"},
		{10000, 1024, "771d979117cd1afd389e7d1eb6fc8844d775f5fe748532c5e0f60a4291231a00"},
	} {
		t.Run(fmt.Sprintf("Paths%d/MinimumSize%d", test.pathsCount, test.minimumSizeBytes), func(t *testing.T) {
			builder := newTestBuilderFactory(test.minimumSizeBytes, btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}))(t.Context())
			defer builder.Discard()
			pushTestPaths(t, builder, newTestPaths(test.pathsCount))
			require.Equal(t, test.rootDigest, getRootDigest(t, builder))
		})
	}

	t.Run("FileParts", func(t *testing.T) {
		// Leaves that contain references, and parent nodes
		// that contain summaries. Some of the leaves refer to
		// the same chunk, so that references are deduplicated.
		// Other leaves are holes, which don't contain any
		// references. As leaves are placed at a level
		// corresponding to their height, holes followed by
		// chunks cause the lower level to be drained.
		builder := newTestBuilderFactory(1024, btree.Summarizer[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64](sizeSummarizer{}))(t.Context())
		defer builder.Discard()
		for i := range 5000 {
			sizeBytes := uint64(i*7919%1000 + 1)
			chunkDigest := sha256.Sum256([]byte{byte(i % 3000 >> 8), byte(i % 3000)})
			require.NoError(t, builder.PushLeaf(
				model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_filesystem_pb.FilePartView] {
					part := &model_filesystem_pb.FilePartBuilder{}
					if i%7 < 3 {
						part.SetHole((&wellknown.EmptyBuilder{}).Build())
					} else {
						part.SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
								LocalReference: object.MustNewSHA256V1LocalReference(hex.EncodeToString(chunkDigest[:]), uint32(sizeBytes), 0, 0, 0),
							})).
							Build())
					}
					return part.
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
							SetTotalSizeBytes(sizeBytes).
							Build()).
						Build()
				}),
				sizeBytes,
			))
		}
		require.Equal(t, "7a2f633da800c793d8692a11d985a2aff4e8e8b4a5c0c2035d8c86a85983ff00", getRootDigest(t, builder))
	})
}

func BenchmarkBuilder(b *testing.B) {
	// Build B-trees containing paths, using the chunking
	// parameters of bonanza_bazel. Small B-trees end up being
	// stored in their root, while large ones span many objects.
	newBuilder := newTestBuilderFactory(8*1024, btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}))
	for _, pathsCount := range []int{10, 100, 1000, 10000} {
		paths := newTestPaths(pathsCount)
		b.Run(fmt.Sprintf("%d", pathsCount), func(b *testing.B) {
			for b.Loop() {
				builder := newBuilder(b.Context())
				pushTestPaths(b, builder, paths)
				root, err := builder.FinalizeList()
				if err != nil {
					b.Fatal(err)
				}
				root.Discard()
			}
		})
	}
}
