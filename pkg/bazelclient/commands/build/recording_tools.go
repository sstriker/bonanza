package build

import (
	"context"
	"io"
	"os"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/logging"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// OpenRecordingArchive opens an archive created by the
// "record-build-graphs" command for reading, so that tools other than
// bonanza_bazel can analyze the recordings it contains. The encryption
// seed must be the value of --remote_encryption_seed with which the
// builds were recorded.
func OpenRecordingArchive(ctx context.Context, remoteEncryptionSeed, archivePath string) (*graphanalysis.RecordingArchiveReader, io.Closer, error) {
	commonFlags := &arguments.CommonFlags{
		RemoteEncryptionSeed: remoteEncryptionSeed,
	}
	archive, err := newOutcomesLoader(logging.NewLoggerFromFlags(commonFlags), commonFlags).openArchive(ctx, archivePath)
	if err != nil {
		return nil, nil, err
	}
	return archive.recordings, archive, nil
}

// ReadHoistedKeysFile reads a set of keys that should be hoisted from a
// file created by the "train-hoisted-keys" command.
func ReadHoistedKeysFile(filePath string) (*model_evaluation.HoistedKeys, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseHoistedKeys(f)
}
