package graphanalysis

import (
	"context"

	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	"bonanza.build/pkg/storage/object"
)

type baseComputerFactory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	binaryEncoderFactory model_encoding.BinaryEncoderFactory
}

// NewBaseComputerFactory creates a factory that can be provided to
// evaluation.Executor to obtain computers that are capable of analyzing
// the outcomes of previous evaluations.
func NewBaseComputerFactory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
) evaluation.ComputerFactory[TReference, TMetadata] {
	return &baseComputerFactory[TReference, TMetadata]{
		binaryEncoderFactory: binaryEncoderFactory,
	}
}

func (cf *baseComputerFactory[TReference, TMetadata]) NewComputer(ctx context.Context, namespace object.Namespace, parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference], objectExporter model_core.ObjectExporter[TReference, object.LocalReference], chunkingParameters chunking.Parameters, credentialGrant []byte, overrides map[object.LocalReference]model_core.TopLevelMessage[[]byte, TReference]) (evaluation.Computer[TReference, TMetadata], evaluation.BackgroundTask, error) {
	return NewTypedComputer(
		NewBaseComputer[TReference, TMetadata](
			parsedObjectPoolIngester,
			namespace.ReferenceFormat,
			cf.binaryEncoderFactory,
			chunkingParameters,
		),
	), evaluation.NoBackgroundTask, nil
}

type baseComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference]
	referenceFormat          object.ReferenceFormat
	binaryEncoderFactory     model_encoding.BinaryEncoderFactory
	chunkingParameters       chunking.Parameters
}

// NewBaseComputer constructs a computer that is capable of analyzing
// the outcomes of previous evaluations.
func NewBaseComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference],
	referenceFormat object.ReferenceFormat,
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	chunkingParameters chunking.Parameters,
) Computer[TReference, TMetadata] {
	return &baseComputer[TReference, TMetadata]{
		parsedObjectPoolIngester: parsedObjectPoolIngester,
		referenceFormat:          referenceFormat,
		binaryEncoderFactory:     binaryEncoderFactory,
		chunkingParameters:       chunkingParameters,
	}
}
