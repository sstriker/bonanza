package btree_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// failingSummarizer is a Summarizer that is unable to compute summaries
// of parent nodes.
type failingSummarizer struct {
	sizeSummarizer
}

func (failingSummarizer) Combine([]uint64) (uint64, error) {
	return 0, errors.New("total size overflows")
}

func TestParentNodeComputerCombineFailure(t *testing.T) {
	// If the summary of a parent node can't be computed, the object
	// containing its children is not captured. The metadata of the
	// objects referenced by the children should be discarded.
	ctrl := gomock.NewController(t)
	builder := btree.NewBuilder(
		t.Context(),
		btree.Options[*MockReferenceMetadata]{
			Capturer: model_core.CreatedObjectCapturerFunc[*MockReferenceMetadata](
				func(context.Context, model_core.CreatedObject[*MockReferenceMetadata]) (*MockReferenceMetadata, error) {
					panic("object should not be captured")
				},
			),
			ChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
		},
		model_core.NewDeterministicMessageObjectCreator[*MockReferenceMetadata, list_pb.ListView[model_filesystem_pb.FileContentsView]](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		btree.Summarizer[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, uint64](failingSummarizer{}),
	)

	var err error
	for i := 0; i < 10000 && err == nil; i++ {
		metadata := NewMockReferenceMetadata(ctrl)
		metadata.EXPECT().Discard()
		patcher := model_core.NewReferencePatcher[*MockReferenceMetadata]()
		patcher.AddReference(model_core.MetadataEntry[*MockReferenceMetadata]{
			LocalReference: object.MustNewSHA256V1LocalReference(fmt.Sprintf("%064x", i+1), 100, 0, 0, 0),
			Metadata:       metadata,
		})
		err = builder.PushLeaf(
			model_core.NewPatchedMessage(
				(&model_filesystem_pb.FilePartBuilder{}).
					SetHole((&wellknown.EmptyBuilder{}).Build()).
					Build(),
				patcher,
			),
			1,
		)
	}
	require.EqualError(t, err, "total size overflows")
	builder.Discard()
}
