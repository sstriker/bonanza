package filesystem

import (
	"bufio"
	"io"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FileCreationParameters contains parameters such as encoders, and
// minimum object sizes that need to be considered when creating
// Merkle trees of files.
type FileCreationParameters struct {
	*FileAccessParameters
	referenceFormat            object.ReferenceFormat
	contentDefinedChunker      cdc.ContentDefinedChunker
	fileContentsListParameters chunking.Parameters

	// Creators of chunks and file contents lists, which are converted
	// to the type of metadata used by the caller.
	chunkCreator            model_core.DeterministicMessageObjectCreator[model_core.ReferenceMetadata, wellknown.BytesValueView]
	fileContentsListCreator model_core.DeterministicMessageObjectCreator[model_core.ReferenceMetadata, list_pb.ListView[model_filesystem_pb.FileContentsView]]
}

// NewFileCreationParameters validates the file creation parameters
// and converts them to their native representation.
func NewFileCreationParameters(m model_filesystem_pb.FileCreationParametersView, referenceFormat object.ReferenceFormat, binaryEncoderFactory model_encoding.BinaryEncoderFactory) (*FileCreationParameters, error) {
	if !m.IsSet() {
		return nil, status.Error(codes.InvalidArgument, "No file creation parameters provided")
	}

	accessParameters, err := NewFileAccessParameters(m.GetAccess(), referenceFormat, binaryEncoderFactory)
	if err != nil {
		return nil, err
	}

	chunkParameters, err := chunking.NewParametersFromView(m.GetChunkParameters(), referenceFormat)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid chunk parameters")
	}
	fileContentsListParameters, err := chunking.NewParametersFromView(m.GetFileContentsListParameters(), referenceFormat)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid file contents list parameters")
	}

	return &FileCreationParameters{
		FileAccessParameters: accessParameters,
		referenceFormat:      referenceFormat,
		contentDefinedChunker: cdc.NewRepMaxContentDefinedChunker(
			cdc.NewSeededGearTable(m.GetChunkGearTableSeed()),
			chunkParameters.GetMinimumSizeBytes(),
			chunkParameters.GetHorizonSizeBytes(),
		),
		fileContentsListParameters: fileContentsListParameters,
		chunkCreator:               model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, wellknown.BytesValueView](referenceFormat, accessParameters.chunkEncoder),
		fileContentsListCreator:    model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, list_pb.ListView[model_filesystem_pb.FileContentsView]](referenceFormat, accessParameters.fileContentsListEncoder),
	}, nil
}

// getChunkingBufferSizeBytes returns the size of a buffer that is
// large enough to perform chunking.
func (p *FileCreationParameters) getChunkingBufferSizeBytes() int {
	return max(
		p.referenceFormat.GetMaximumObjectSizeBytes(),
		p.contentDefinedChunker.GetMaximumPeekSizeBytes(),
	)
}

// NewChunkingReader creates a buffered reader that can be provided to
// CreateFileMerkleTree(). Its buffer is large enough to perform
// chunking. As this buffer may be large, callers that create Merkle
// trees of many files sequentially should reuse the buffered reader by
// calling Reset() on it. Callers that have an io.ReaderAt should call
// CreateFileMerkleTreeFromFile() instead.
func (p *FileCreationParameters) NewChunkingReader(r io.Reader) *bufio.Reader {
	return bufio.NewReaderSize(r, p.getChunkingBufferSizeBytes())
}
