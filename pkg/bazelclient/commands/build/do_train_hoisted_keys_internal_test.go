package build

import (
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTrainHoistedKeys(t *testing.T) {
	ctx := t.Context()
	loader := newOutcomesLoader(
		logging.NewConsoleLogger(io.Discard, formatted.WritePlainText),
		&arguments.CommonFlags{
			RemoteEncryptionSeed: base64.StdEncoding.EncodeToString(make([]byte, 32)),
		},
		/* credentialHelpers = */ nil,
	)
	directory := t.TempDir()
	archivePath := filepath.Join(directory, "recordings.bar")
	w := graphanalysis.NewRecordingArchiveWriter(loader.referenceFormat, loader.evaluationEncoder, loader.chunkingParameters)
	require.NoError(t, w.Append(ctx, "build", &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
		},
	}))
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	require.NoError(t, w.Write(ctx, f))
	require.NoError(t, f.Close())

	// Problems with recordings should be reported before attempting
	// to access storage.
	outputPath := filepath.Join(directory, ".bonanza", "hoisted_keys")
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Training requires recordings of at least two builds, while 1 were provided"),
		trainHoistedKeys(ctx, loader, 1000, outputPath, []string{archivePath}),
	)
	require.NoDirExists(t, filepath.Dir(outputPath))
}

func TestWriteReplays(t *testing.T) {
	newReplay := func(lookupsCount, minimumLookupsCount, unchangedLookupsCount uint32) model_graphanalysis_pb.HoistedKeysFromRecordings_ReplayView {
		return protorecord.ToView(
			(&model_graphanalysis_pb.HoistedKeysFromRecordings_ReplayBuilder{}).
				SetLookupsCount(lookupsCount).
				SetMinimumLookupsCount(minimumLookupsCount).
				SetUnchangedLookupsCount(unchangedLookupsCount).
				Build(),
		)
	}
	var b strings.Builder
	require.NoError(t, writeReplays(
		&b,
		[]string{"3903f7e", "28351a6"},
		[]model_graphanalysis_pb.HoistedKeysFromRecordings_ReplayView{
			newReplay(51258, 31711, 1001),
			newReplay(1718, 400, 1001),
		},
	))
	require.Equal(t, `  Lookups  Minimum  If unchanged  Build
    51258    31711          1001  3903f7e
     1718      400          1001  28351a6
`, b.String())
}
