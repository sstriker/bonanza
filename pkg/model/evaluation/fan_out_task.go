package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_parser "bonanza.build/pkg/model/parser"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fanOutTaskResult is the result of evaluating a set of cut points on
// behalf of another builder. The values of the cut points are not part
// of it, as they can be obtained from the cache.
type fanOutTaskResult[TReference object.BasicReference] struct {
	// Cut points that need to be evaluated by other builders,
	// before evaluation of all requested keys can complete.
	neededKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	// The requested keys whose evaluation did not complete because
	// of that.
	waitingKeys []fanOutWaitingKey
	// The values of keys of functions that are not pure that were
	// used.
	impureResults []fanOutImpureResult[TReference]
	// If set, one of the requested keys failed to evaluate.
	failure *fanOutFailure[TReference]
}

// fanOutWaitingKey is a requested key whose evaluation can't complete.
type fanOutWaitingKey struct {
	keyReference object.LocalReference
	// Indices of elements in fanOutTaskResult.neededKeys. This may be
	// empty if the key is part of a cycle.
	neededKeysIndices []uint32
}

// fanOutImpureResult is the value of a key of a function that is not
// pure that was used by a task.
type fanOutImpureResult[TReference object.BasicReference] struct {
	key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	// The hash of the key of the tag under which the value is stored.
	tagKeyHash model_tag.DecodableKeyHash
	// The reference of the LookupResult containing the value.
	reference TReference
}

// fanOutFailure is the reason why evaluation of a requested key failed.
type fanOutFailure[TReference object.BasicReference] struct {
	// The keys leading up to the failure. The first one is the
	// requested key. If empty, the failure is not caused by any
	// specific key.
	stackTraceKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	err            error
}

// checkFanOutDeadline returns an error if a task should no longer be
// started, because the builder that created it likely no longer waits for
// it. If it does, returning an error prevents it from assuming that all
// keys were evaluated.
func checkFanOutDeadline(fanOut model_evaluation_pb.Action_FanOutView, now time.Time) error {
	deadline, ok := fanOut.GetDeadline().Time()
	if !ok {
		return status.Error(codes.InvalidArgument, "No deadline for starting evaluation provided")
	}
	if now.After(deadline) {
		return status.Errorf(codes.DeadlineExceeded, "Evaluation was started %s after the deadline", now.Sub(deadline))
	}
	return nil
}

// getFailure converts an error returned by evaluateAndUpload() to the
// keys leading up to the failure, and the error of the key that caused
// it.
func (rc *RecursiveComputer[TReference, TMetadata]) getFailure(ctx context.Context, err error) (*fanOutFailure[TReference], error) {
	failure := &fanOutFailure[TReference]{err: err}
	for {
		var nestedErr NestedError[TReference, TMetadata]
		if !errors.As(failure.err, &nestedErr) {
			return failure, nil
		}
		key, err := rc.GetKeyStateKeyMessage(ctx, nestedErr.KeyState)
		if err != nil {
			return nil, err
		}
		failure.stackTraceKeys = append(failure.stackTraceKeys, key)
		failure.err = nestedErr.Err
	}
}

// getTaskResult returns the result of a task, given its requested keys
// and the error returned by evaluateAndUpload().
func (rc *RecursiveComputer[TReference, TMetadata]) getTaskResult(ctx context.Context, requestedKeyStates []*KeyState[TReference, TMetadata], errEvaluation error) (*fanOutTaskResult[TReference], error) {
	result := &fanOutTaskResult[TReference]{}
	for _, impureResult := range rc.getImpureResultsOfRun() {
		key, err := rc.GetKeyStateKeyMessage(ctx, impureResult.keyState)
		if err != nil {
			return nil, err
		}
		result.impureResults = append(result.impureResults, fanOutImpureResult[TReference]{
			key:        key,
			tagKeyHash: impureResult.tagKeyHash,
			reference:  impureResult.reference,
		})
	}

	slices.SortFunc(result.impureResults, func(a, b fanOutImpureResult[TReference]) int {
		return bytes.Compare(a.tagKeyHash.Value[:], b.tagKeyHash.Value[:])
	})

	if errEvaluation == errStalled {
		neededCutPoints := rc.getNeededCutPoints(requestedKeyStates)
		allNeededCutPoints := map[*KeyState[TReference, TMetadata]]struct{}{}
		for _, needed := range neededCutPoints {
			for ks := range needed {
				allNeededCutPoints[ks] = struct{}{}
			}
		}
		indices := make(map[*KeyState[TReference, TMetadata]]uint32, len(allNeededCutPoints))
		for i, ks := range sortedKeyStates(allNeededCutPoints) {
			indices[ks] = uint32(i)
			key, err := rc.GetKeyStateKeyMessage(ctx, ks)
			if err != nil {
				return nil, err
			}
			result.neededKeys = append(result.neededKeys, key)
		}
		for _, ks := range requestedKeyStates {
			if needed, ok := neededCutPoints[ks]; ok {
				waitingKey := fanOutWaitingKey{keyReference: ks.keyReference}
				for _, ksNeeded := range sortedKeyStates(needed) {
					waitingKey.neededKeysIndices = append(waitingKey.neededKeysIndices, indices[ksNeeded])
				}
				result.waitingKeys = append(result.waitingKeys, waitingKey)
			}
		}
	} else if errEvaluation != nil {
		failure, err := rc.getFailure(ctx, errEvaluation)
		if err != nil {
			return nil, err
		}
		result.failure = failure
	}
	return result, nil
}

// impureResultsNode is a node of a B-tree of type ImpureResults that is
// under construction.
type impureResultsNode = btree.Node[model_evaluation_pb.ImpureResultView, wellknown.EmptyView, struct{}]

// encodeFailure stores a failure in a Result message.
func encodeFailure[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	patcher *model_core.ReferencePatcher[TMetadata],
	objectManager model_core.ObjectManager[TReference, TMetadata],
	failure *fanOutFailure[TReference],
	out *model_evaluation_pb.ResultBuilder,
) {
	var stackTraceKeys []protorecord.Built[model_core_pb.AnyView]
	for _, key := range failure.stackTraceKeys {
		stackTraceKeys = append(stackTraceKeys, model_core.EmbedTopLevelAny(patcher, objectManager, key).Build())
	}
	out.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
		SetStackTraceKeys(protorecord.BuildRepeatedMessage(stackTraceKeys...)).
		SetStatus(wellknown.NewStatusBuilderFromProto(status.Convert(failure.err).Proto()).Build()).
		Build())
}

// encodeFanOutTaskResult stores the result of a task in a Result message.
func encodeFanOutTaskResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	btreeOptions btree.Options[TMetadata],
	referenceFormat object.ReferenceFormat,
	patcher *model_core.ReferencePatcher[TMetadata],
	objectManager model_core.ObjectManager[TReference, TMetadata],
	result *fanOutTaskResult[TReference],
	out *model_evaluation_pb.ResultBuilder,
) error {
	if len(result.neededKeys) > 0 {
		neededKeysBuilder := btree.NewBuilder(
			ctx,
			btreeOptions,
			btree.Summarizer[model_core_pb.AnyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.AnyView]{}),
		)
		defer neededKeysBuilder.Discard()
		for _, key := range result.neededKeys {
			if err := neededKeysBuilder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) keysNode {
				return btree.NewLeaf[model_core_pb.AnyView, wellknown.EmptyView](
					model_core.EmbedTopLevelAny(patcher, objectManager, key).Build(),
					struct{}{},
				)
			})); err != nil {
				return err
			}
		}
		neededKeys, err := neededKeysBuilder.FinalizeList()
		if err != nil {
			return err
		}
		out.SetNeededKeys(btree.BuildAll(neededKeys.Merge(patcher)))
	}

	if len(result.waitingKeys) > 0 {
		waitingKeys := make([]protorecord.Built[model_evaluation_pb.Result_WaitingKeyView], 0, len(result.waitingKeys))
		for _, waitingKey := range result.waitingKeys {
			waitingKeys = append(waitingKeys, (&model_evaluation_pb.Result_WaitingKeyBuilder{}).
				SetKeyReference(waitingKey.keyReference.GetRawReference()).
				SetNeededKeysIndices(protorecord.BuildRepeatedInt(waitingKey.neededKeysIndices...)).
				Build())
		}
		out.SetWaitingKeys(protorecord.BuildRepeatedMessage(waitingKeys...))
	}

	if len(result.impureResults) > 0 {
		impureResultsBuilder := btree.NewBuilder(
			ctx,
			btreeOptions,
			btree.Summarizer[model_evaluation_pb.ImpureResultView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_evaluation_pb.ImpureResultView]{}),
		)
		defer impureResultsBuilder.Discard()
		for _, impureResult := range result.impureResults {
			if err := impureResultsBuilder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) impureResultsNode {
				return btree.NewLeaf[model_evaluation_pb.ImpureResultView, wellknown.EmptyView](
					(&model_evaluation_pb.ImpureResultBuilder{}).
						SetKey(model_core.EmbedTopLevelAny(patcher, objectManager, impureResult.key).Build()).
						SetTagKeyHash(impureResult.tagKeyHash.Value[:]).
						SetLookupResultReference(patcher.AddDecodableReference(model_core.CopyDecodable(
							impureResult.tagKeyHash,
							model_core.MetadataEntry[TMetadata]{
								LocalReference: impureResult.reference.GetLocalReference(),
								Metadata:       objectManager.CaptureExistingObject(impureResult.reference),
							},
						)).Build()).
						Build(),
					struct{}{},
				)
			})); err != nil {
				return err
			}
		}
		impureResults, err := impureResultsBuilder.FinalizeList()
		if err != nil {
			return err
		}
		createdImpureResults, err := model_core.MarshalAndEncodeDeterministic(
			model_core.NewPatchedMessage[protorecord.PayloadBuilder](
				(&list_pb.ListBuilder[model_evaluation_pb.ImpureResultsView]{}).
					SetElements(btree.BuildAll(impureResults.Message)),
				impureResults.Patcher,
			),
			referenceFormat,
			btreeOptions.Encoder,
		)
		if err != nil {
			return err
		}
		capturedImpureResults, err := createdImpureResults.Value.Capture(ctx, objectManager)
		if err != nil {
			return err
		}
		out.SetImpureResultsReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdImpureResults, capturedImpureResults)).Build())
	}

	if result.failure != nil {
		encodeFailure(patcher, objectManager, result.failure, out)
	}
	return nil
}

// decodeFanOutTaskResult is the inverse of encodeFanOutTaskResult.
func decodeFanOutTaskResult[TReference object.BasicReference](
	ctx context.Context,
	referenceFormat object.ReferenceFormat,
	keysReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]],
	impureResultsReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.ImpureResultsView]],
	message model_core.Message[model_evaluation_pb.ResultView, TReference],
) (*fanOutTaskResult[TReference], error) {
	result := &fanOutTaskResult[TReference]{}
	var errIter error
	for neededKey := range btree.AllLeaves(ctx, keysReader, model_core.Nested(message, message.Message.GetNeededKeys()), &errIter) {
		key, err := model_core.FlattenAny(neededKey)
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid needed key")
		}
		result.neededKeys = append(result.neededKeys, key)
	}
	if errIter != nil {
		return nil, util.StatusWrap(errIter, "Failed to read needed keys")
	}

	for _, waitingKey := range message.Message.GetWaitingKeys().All() {
		keyReference, err := referenceFormat.NewLocalReference(waitingKey.GetKeyReference())
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid reference of waiting key")
		}
		neededKeysIndices := waitingKey.GetNeededKeysIndices().ToSlice()
		for _, index := range neededKeysIndices {
			if uint64(index) >= uint64(len(result.neededKeys)) {
				return nil, status.Errorf(codes.InvalidArgument, "Waiting key refers to needed key at index %d, while only %d are provided", index, len(result.neededKeys))
			}
		}
		result.waitingKeys = append(result.waitingKeys, fanOutWaitingKey{
			keyReference:      keyReference,
			neededKeysIndices: neededKeysIndices,
		})
	}

	impureResults, err := model_parser.DereferenceList(
		ctx,
		impureResultsReader,
		model_core.Nested(message, message.Message.GetImpureResultsReference()),
		/* requireNonEmpty = */ false,
	)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to read values of impure keys")
	}
	for impureResult := range btree.AllLeaves(ctx, impureResultsReader, impureResults, &errIter) {
		key, err := model_core.FlattenAny(model_core.Nested(impureResult, impureResult.Message.GetKey()))
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid impure key")
		}
		tagKeyHash := impureResult.Message.GetTagKeyHash()
		if len(tagKeyHash) != sha256.Size {
			return nil, status.Errorf(codes.InvalidArgument, "Tag key hash of value of impure key is %d bytes in size, while %d bytes were expected", len(tagKeyHash), sha256.Size)
		}
		reference, err := model_core.FlattenDecodableReference(model_core.Nested(impureResult, impureResult.Message.GetLookupResultReference()))
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid lookup result reference of impure key")
		}
		result.impureResults = append(result.impureResults, fanOutImpureResult[TReference]{
			key:        key,
			tagKeyHash: model_core.CopyDecodable(reference, *(*[sha256.Size]byte)(tagKeyHash)),
			reference:  reference.Value,
		})
	}
	if errIter != nil {
		return nil, util.StatusWrap(errIter, "Failed to read values of impure keys")
	}

	if failureMessage := message.Message.GetFailure(); failureMessage.IsSet() {
		failure := &fanOutFailure[TReference]{
			err: status.ErrorProto(failureMessage.GetStatus().ToProto()),
		}
		if failure.err == nil {
			return nil, status.Error(codes.InvalidArgument, "Failure does not have an error status")
		}
		for _, stackTraceKey := range failureMessage.GetStackTraceKeys().All() {
			key, err := model_core.FlattenAny(model_core.Nested(message, stackTraceKey))
			if err != nil {
				return nil, util.StatusWrap(err, "Invalid stack trace key")
			}
			failure.stackTraceKeys = append(failure.stackTraceKeys, key)
		}
		result.failure = failure
	}
	return result, nil
}
