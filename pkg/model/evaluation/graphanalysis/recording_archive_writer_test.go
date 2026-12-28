package graphanalysis_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"bonanza.build/pkg/model/chunking"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/bar"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newEncryptingEncoder(t *testing.T, key byte) model_encoding.DeterministicBinaryEncoder {
	encoder, err := model_encoding.NewEncryptingDeterministicBinaryEncoder(append(make([]byte, 31), key), nil)
	require.NoError(t, err)
	return encoder
}

func newRecordingArchiveWriter(encoder model_encoding.DeterministicBinaryEncoder) *graphanalysis.RecordingArchiveWriter {
	return graphanalysis.NewRecordingArchiveWriter(
		object.SHA256V1ReferenceFormat,
		encoder,
		util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
	)
}

func writeRecordingArchive(t *testing.T, w *graphanalysis.RecordingArchiveWriter) string {
	archivePath := filepath.Join(t.TempDir(), "recordings.bar")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	require.NoError(t, w.Write(t.Context(), f))
	require.NoError(t, f.Close())
	return archivePath
}

func openArchive(t *testing.T, archivePath string) *bar.Reader {
	f, err := os.Open(archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	fileInfo, err := f.Stat()
	require.NoError(t, err)
	reader, err := bar.NewReader(f, fileInfo.Size())
	require.NoError(t, err)
	return reader
}

func requireEqualOutcomes(t *testing.T, expected, actual *graphanalysis.Outcomes) {
	require.Equal(t, expected.KeyReferenceTypes, actual.KeyReferenceTypes)
	require.Equal(t, expected.Keys, actual.Keys)
	require.Equal(t, expected.MinimumCachedGraphletHeight, actual.MinimumCachedGraphletHeight)
}

func TestRecordingArchiveWriter(t *testing.T) {
	ctx := t.Context()
	outcomes1 := newTestOutcomes(10000)
	outcomes2 := newTestOutcomes(10000)
	outcomes2.Keys[5000] = graphanalysis.Outcome{KeyReferences: outcomes2.Keys[5000].KeyReferences, ValueReference: 2}
	outcomes2.MinimumCachedGraphletHeight = new(uint32(4))

	// Recordings should be returned in the order in which they were
	// added, even if some of them are identical.
	w := newRecordingArchiveWriter(newEncryptingEncoder(t, 1))
	require.NoError(t, w.Append(ctx, "b", outcomes1))
	require.NoError(t, w.Append(ctx, "c", outcomes2))
	require.NoError(t, w.Append(ctx, "a", outcomes1))
	archivePath := writeRecordingArchive(t, w)
	r, err := graphanalysis.NewRecordingArchiveReader(ctx, openArchive(t, archivePath), newEncryptingEncoder(t, 1))
	require.NoError(t, err)
	require.Equal(t, []string{"b", "c", "a"}, r.GetNames())
	copyWriter := newRecordingArchiveWriter(newEncryptingEncoder(t, 1))
	for i, expected := range []*graphanalysis.Outcomes{outcomes1, outcomes2, outcomes1} {
		actual, err := r.ReadOutcomes(ctx, i)
		require.NoError(t, err)
		requireEqualOutcomes(t, expected, actual)
		require.NoError(t, copyWriter.Append(ctx, r.GetNames()[i], actual))
	}

	// Copying recordings to another archive should have no effect.
	data, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	copiedData, err := os.ReadFile(writeRecordingArchive(t, copyWriter))
	require.NoError(t, err)
	require.Equal(t, data, copiedData)

	// Objects that recordings have in common should only be stored
	// once.
	w = newRecordingArchiveWriter(newEncryptingEncoder(t, 1))
	require.NoError(t, w.Append(ctx, "b", outcomes1))
	singleData, err := os.ReadFile(writeRecordingArchive(t, w))
	require.NoError(t, err)
	require.Less(t, len(data), len(singleData)*5/4)

	// The shape of the build graph should only be accessible if the
	// encryption key is known.
	r, err = graphanalysis.NewRecordingArchiveReader(ctx, openArchive(t, archivePath), newEncryptingEncoder(t, 2))
	require.NoError(t, err)
	_, err = r.ReadOutcomes(ctx, 0)
	require.Error(t, err)
}

func TestRecordingArchiveWriterEmpty(t *testing.T) {
	w := newRecordingArchiveWriter(newEncryptingEncoder(t, 1))
	r, err := graphanalysis.NewRecordingArchiveReader(t.Context(), openArchive(t, writeRecordingArchive(t, w)), newEncryptingEncoder(t, 1))
	require.NoError(t, err)
	require.Empty(t, r.GetNames())
}

type singleObjectDownloader struct {
	contents *object.Contents
}

func (d singleObjectDownloader) DownloadObject(ctx context.Context, reference object.LocalReference) (*object.Contents, error) {
	return d.contents, nil
}

func TestNewRecordingArchiveReaderUnknownRootType(t *testing.T) {
	// Archives may contain arbitrary DAGs, such as backups.
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("\x00"))
	archivePath := filepath.Join(t.TempDir(), "other.bar")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	require.NoError(t, bar.Write(t.Context(), f, singleObjectDownloader{contents: contents}, contents.LocalReference, object.Unlimited, semaphore.NewWeighted(1)))
	require.NoError(t, f.Close())
	_, err = graphanalysis.NewRecordingArchiveReader(t.Context(), openArchive(t, archivePath), model_encoding.NewChainedDeterministicBinaryEncoder(nil))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
