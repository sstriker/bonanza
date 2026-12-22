package evaluation

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/protobuf/types/known/durationpb"
)

// fanOutTaskExecutionTimeout is the maximum amount of time tasks may take
// to execute. As builds as a whole may take long as well, this is merely
// a safeguard.
const fanOutTaskExecutionTimeout = 24 * time.Hour

// FanOutOptions contains the parameters that Executor needs to let other
// builders evaluate cut points.
type FanOutOptions struct {
	// Client for submitting tasks to other builders. The priority it
	// uses should be lower than that of builds.
	Client remoteexecution.Client[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]]
	// Public key of the platform of the builders.
	PlatformPublicKey *ecdh.PublicKey
	// The maximum number of tasks a single build may create.
	MaximumConcurrentTasks uint32
	// The maximum number of cut points that are part of a single
	// task.
	MaximumTaskSize uint32
	// The size of the heap above which cut points are left for
	// other builders to evaluate. If zero, there is no limit.
	HeapBudgetBytes uint64
	// The amount of time keys that were evaluated on behalf of another
	// builder are kept in memory after a task completes.
	SessionIdleTimeout time.Duration
}

// fanOutBuild contains the parameters of tasks that are the same for all
// cut points that are evaluated by other builders as part of a build.
type fanOutBuild struct {
	session *executorSession
	// The action of the build, from which overrides and other
	// parameters are copied.
	actionMessage       model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]
	client              remoteexecution.Client[*model_executewithstorage.Action[buffered.Reference], *model_core.Decodable[buffered.Reference], *model_core.Decodable[buffered.Reference]]
	resultReader        model_parser.MessageObjectReader[buffered.Reference, model_evaluation_pb.ResultView]
	impureResultsReader model_parser.MessageObjectReader[buffered.Reference, list_pb.ListView[model_evaluation_pb.ImpureResultsView]]
	buildID             []byte
}

// shouldFanOut decides whether cut points of a build may be evaluated
// by other builders.
//
// This is only done if the client provides a set of hoisted keys. Without
// it, graphlets are not stored in the cache. This builder would then need
// to look up the values of all of the keys that others evaluated, as
// opposed to just the cut points.
func shouldFanOut(options *FanOutOptions, hoistedKeys *HoistedKeys) bool {
	return options != nil && hoistedKeys != nil
}

// newFanOutBuild creates the parameters of tasks that are needed to let
// other builders evaluate cut points of a build.
func (s *executorSession) newFanOutBuild(actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]) *fanOutBuild {
	encodedObjectParser := model_parser.NewEncodedObjectParser[buffered.Reference](s.deterministicEncoder)
	buildID := make([]byte, 16)
	rand.Read(buildID)
	return &fanOutBuild{
		session:       s,
		actionMessage: actionMessage,
		client: model_executewithstorage.NewObjectExportingClient(
			model_executewithstorage.NewNamespaceAddingClient(s.executor.fanOutOptions.Client, s.action.Namespace),
			s.objectExporter,
		),
		resultReader: model_parser.LookupParsedObjectReader(
			s.parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				encodedObjectParser,
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.ResultView](),
			),
		),
		impureResultsReader: model_parser.LookupParsedObjectReader(
			s.parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				encodedObjectParser,
				model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_pb.ImpureResultsView]](),
			),
		),
		buildID: buildID,
	}
}

// remoteFanOutTaskRunner lets other builders evaluate cut points by
// submitting actions to the scheduler.
type remoteFanOutTaskRunner struct {
	build   *fanOutBuild
	attempt uint32
}

func (r *remoteFanOutTaskRunner) runTask(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference], deadline time.Time, reportExecuting func()) (*fanOutTaskResult[buffered.Reference], error) {
	b := r.build
	s := b.session
	createdAction, err := model_core.MarshalAndEncodeDeterministic(
		model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ActionBuilder {
			requestedKeys := make([]protorecord.Built[model_evaluation_pb.KeysView], 0, len(keys))
			for _, key := range keys {
				requestedKeys = append(requestedKeys, (&model_evaluation_pb.KeysBuilder{}).
					SetLeaf(model_core.EmbedTopLevelAny(patcher, s.objectManager, key).Build()).
					Build())
			}
			action := b.actionMessage.Message
			return (&model_evaluation_pb.ActionBuilder{}).
				SetOverridesReference(model_core.Patch(s.objectManager, model_core.Nested(b.actionMessage, action.GetOverridesReference())).Merge(patcher)).
				SetRequestedKeys(protorecord.BuildRepeatedMessage(requestedKeys...)).
				SetChunkingParameters(model_core.Patch(s.objectManager, model_core.Nested(b.actionMessage, action.GetChunkingParameters())).Merge(patcher)).
				SetHoistedKeysReference(model_core.Patch(s.objectManager, model_core.Nested(b.actionMessage, action.GetHoistedKeysReference())).Merge(patcher)).
				SetFanOut((&model_evaluation_pb.Action_FanOutBuilder{}).
					SetBuildId(b.buildID).
					SetAttempt(r.attempt).
					SetDeadline(wellknown.NewTimestampBuilderFromTime(deadline).Build()).
					Build())
		})),
		s.referenceFormat,
		s.deterministicEncoder,
	)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to marshal and encode action")
	}
	capturedAction, err := createdAction.Value.Capture(ctx, s.objectManager)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to capture action")
	}
	actionReference := model_core.CopyDecodable(createdAction, s.objectManager.ReferenceObject(capturedAction))

	var resultReference *model_core.Decodable[buffered.Reference]
	var errRun error
	for update := range b.client.RunAction(
		ctx,
		s.executor.fanOutOptions.PlatformPublicKey,
		&model_executewithstorage.Action[buffered.Reference]{
			Reference: &actionReference,
			Encoders:  s.action.Encoders,
			Type:      actionObjectType,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			ExecutionTimeout: durationpb.New(fanOutTaskExecutionTimeout),
		}.Build(),
		&resultReference,
		&errRun,
	) {
		if update.Stage == remoteexecution.ExecutionStageExecuting {
			// TODO: Include the progress of tasks in that of
			// the build.
			reportExecuting()
		}
	}
	if errRun != nil {
		return nil, errRun
	}
	if resultReference == nil {
		// All keys were evaluated successfully.
		return &fanOutTaskResult[buffered.Reference]{}, nil
	}
	result, err := b.resultReader.ReadObject(ctx, *resultReference)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to read result")
	}
	return decodeFanOutTaskResult(ctx, s.referenceFormat, s.keysReader, b.impureResultsReader, result)
}
