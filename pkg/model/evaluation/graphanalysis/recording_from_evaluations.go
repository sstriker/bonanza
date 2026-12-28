package graphanalysis

import (
	"context"
	"fmt"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRecordingFromEvaluationsValue(ctx context.Context, key model_core.Message[model_graphanalysis_pb.RecordingFromEvaluations_KeyView, TReference], e RecordingFromEvaluationsEnvironment[TReference, TMetadata]) (PatchedRecordingFromEvaluationsValue[TMetadata], error) {
	// Outcomes of evaluations are encoded using the encoders that
	// were provided as part of their actions. Use the same encoders
	// for the recording, as it is just as confidential.
	encoder, err := c.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		key.Message.GetEvaluationEncoders(),
		uint32(c.referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return PatchedRecordingFromEvaluationsValue[TMetadata]{}, fmt.Errorf("invalid evaluation encoders: %w", err)
	}

	outcomesReference, err := model_core.FlattenDecodableReference(model_core.Nested(key, key.Message.GetOutcomesReference()))
	if err != nil {
		return PatchedRecordingFromEvaluationsValue[TMetadata]{}, fmt.Errorf("invalid outcomes reference: %w", err)
	}
	outcomes, err := NewOutcomesReaders(c.parsedObjectPoolIngester, encoder).ReadOutcomes(
		ctx,
		c.referenceFormat,
		model_core.Nested(key, key.Message.GetRequestedKeys()),
		outcomesReference,
	)
	if err != nil {
		return PatchedRecordingFromEvaluationsValue[TMetadata]{}, fmt.Errorf("failed to read outcomes: %w", err)
	}
	if key.Message.HasMinimumCachedGraphletHeight() {
		outcomes.MinimumCachedGraphletHeight = new(key.Message.GetMinimumCachedGraphletHeight())
	}

	recording, err := NewRecording(
		ctx,
		outcomes,
		btree.Options[TMetadata]{
			Capturer:           e,
			ChunkingParameters: c.chunkingParameters,
		},
		model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]](c.referenceFormat, encoder),
	)
	if err != nil {
		return PatchedRecordingFromEvaluationsValue[TMetadata]{}, fmt.Errorf("failed to create recording: %w", err)
	}
	capturedRecording, err := model_core.NewDeterministicMessageObjectCreator[TMetadata, model_graphanalysis_pb.RecordingView](c.referenceFormat, encoder).WriteObject(ctx, e, model_core.BuildPatched(recording))
	if err != nil {
		return PatchedRecordingFromEvaluationsValue[TMetadata]{}, fmt.Errorf("failed to create and capture recording object: %w", err)
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_graphanalysis_pb.RecordingFromEvaluations_ValueBuilder {
		return (&model_graphanalysis_pb.RecordingFromEvaluations_ValueBuilder{}).
			SetRecordingReference(patcher.AddDecodableReference(capturedRecording).Build())
	}), nil
}
