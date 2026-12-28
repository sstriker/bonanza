package build

import (
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/model/chunking"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRecordBuildGraphs(t *testing.T) {
	ctx := t.Context()
	// No address of storage is provided, as it should not be needed
	// for processing archives.
	loader := newOutcomesLoader(
		logging.NewConsoleLogger(io.Discard, formatted.WritePlainText),
		&arguments.CommonFlags{
			RemoteEncryptionSeed: base64.StdEncoding.EncodeToString(make([]byte, 32)),
		},
		/* credentialHelpers = */ nil,
	)
	directory := t.TempDir()
	writeArchive := func(filename, name string, valueReference uint64, minimumCachedGraphletHeight *uint32) string {
		w := graphanalysis.NewRecordingArchiveWriter(
			loader.referenceFormat,
			loader.evaluationEncoder,
			util.Must(chunking.NewParameters(1024, 8*1024, loader.referenceFormat)),
		)
		require.NoError(t, w.Append(ctx, name, &graphanalysis.Outcomes{
			KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
				model_evaluation_pb.KeyReferenceType_KEY,
				model_evaluation_pb.KeyReferenceType_ERASED_KEY,
				model_evaluation_pb.KeyReferenceType_KEY_TYPE,
			},
			Keys: map[graphanalysis.Key]graphanalysis.Outcome{
				1: {KeyReferences: []uint64{1, 1, 789}, ValueReference: valueReference},
			},
			MinimumCachedGraphletHeight: minimumCachedGraphletHeight,
		}))
		archivePath := filepath.Join(directory, filename)
		f, err := os.Create(archivePath)
		require.NoError(t, err)
		require.NoError(t, w.Write(ctx, f))
		require.NoError(t, f.Close())
		return archivePath
	}
	archive1 := writeArchive("1.bar", "build1", 123, new(uint32(6)))
	// Recordings of builds whose results don't state the minimum
	// height of cached graphlets should keep it absent.
	archive2 := writeArchive("2.bar", "build2", 456, nil)

	// Existing archives can be concatenated. The order in which they
	// are provided should be respected.
	output := filepath.Join(directory, "output.bar")
	require.NoError(t, recordBuildGraphs(ctx, loader, output, []string{archive2, archive1}))
	var names []string
	var valueReferences []uint64
	var minimumCachedGraphletHeights []*uint32
	require.NoError(t, loader.load(ctx, []string{output}, func(name string, outcomes *graphanalysis.Outcomes) error {
		names = append(names, name)
		valueReferences = append(valueReferences, outcomes.Keys[1].ValueReference)
		minimumCachedGraphletHeights = append(minimumCachedGraphletHeights, outcomes.MinimumCachedGraphletHeight)
		return nil
	}))
	require.Equal(t, []string{"build2", "build1"}, names)
	require.Equal(t, []uint64{456, 123}, valueReferences)
	require.Equal(t, []*uint32{nil, new(uint32(6))}, minimumCachedGraphletHeights)

	// Existing files should not be overwritten.
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, codes.AlreadyExists, status.Code(recordBuildGraphs(ctx, loader, output, []string{archive1})))
	newData, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, data, newData)

	// No files should be left behind upon failure.
	failed := filepath.Join(directory, "failed.bar")
	require.Error(t, recordBuildGraphs(ctx, loader, failed, []string{archive1, filepath.Join(directory, "nonexistent.bar")}))
	require.NoFileExists(t, failed)

	// The path of the output is likely omitted if it is not one of
	// an archive.
	require.Equal(t, codes.InvalidArgument, status.Code(recordBuildGraphs(ctx, loader, "reference", []string{archive1})))
}
