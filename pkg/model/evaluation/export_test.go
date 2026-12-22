package evaluation

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/status"
)

// GetCacheGranularitiesForTesting exposes getCacheGranularities() to
// tests.
var GetCacheGranularitiesForTesting = getCacheGranularities

// EvaluateAndUploadForTesting exposes evaluateAndUpload() to tests.
func EvaluateAndUploadForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	recursiveComputer *RecursiveComputer[TReference, TMetadata],
	queues RecursiveComputerEvaluationQueues[TReference, TMetadata],
	requestedKeyStates []*KeyState[TReference, TMetadata],
	uploadConcurrency uint32,
) error {
	return evaluateAndUpload(ctx, recursiveComputer, queues, requestedKeyStates, uploadConcurrency /* reportProgress = */, nil)
}

// EvaluateRestartingIfSupersededForTesting exposes
// evaluateRestartingIfSuperseded() to tests.
func EvaluateRestartingIfSupersededForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], error),
	run func(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
	maximumRestarts uint32,
) (*RecursiveComputer[TReference, TMetadata], error) {
	return evaluateRestartingIfSuperseded(ctx, newSupersededEvaluationState[TReference](), newRecursiveComputer, run, flushTags, maximumRestarts)
}

// IsSupersededForTesting returns whether an evaluation was superseded.
func IsSupersededForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.superseded
}

// WaitForOutcomeComparisonsForTesting waits until the values that were
// kept by storage have been compared against the ones that are used by
// an evaluation.
func WaitForOutcomeComparisonsForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) {
	rc.outcomeComparisons.Wait()
}

// BeginRunForTesting exposes RecursiveComputer.beginRun() to tests.
func BeginRunForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], evaluationQueuePicker RecursiveComputerEvaluationQueuePicker[TReference, TMetadata]) bool {
	return rc.beginRun(evaluationQueuePicker)
}

// ImpureResultForTesting is a value of a key of a function that is not
// pure that is used by an evaluation.
type ImpureResultForTesting struct {
	KeyReference object.LocalReference
	TagKeyHash   [sha256.Size]byte
	Reference    object.LocalReference
}

// GetImpureResultsOfRunForTesting exposes
// RecursiveComputer.getImpureResultsOfRun() to tests.
func GetImpureResultsOfRunForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) []ImpureResultForTesting {
	var results []ImpureResultForTesting
	for _, result := range rc.getImpureResultsOfRun() {
		results = append(results, ImpureResultForTesting{
			KeyReference: result.keyState.keyReference,
			TagKeyHash:   result.tagKeyHash.Value,
			Reference:    result.reference.GetLocalReference(),
		})
	}
	return results
}

// StartTaskForTesting lets a RecursiveComputer evaluate a set of keys on
// behalf of another builder.
func StartTaskForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], requestedKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) ([]*KeyState[TReference, TMetadata], error) {
	rc.setFanOutRole(fanOutRoleTask)
	return rc.requestTaskKeys(requestedKeys)
}

// TaskResultForTesting is the result of a task, in which keys are
// identified by reference.
type TaskResultForTesting struct {
	NeededKeys    []object.LocalReference
	WaitingKeys   map[object.LocalReference][]object.LocalReference
	ImpureResults []ImpureResultForTesting
	StackTrace    []object.LocalReference
	Err           string
}

func taskResultForTesting[TReference object.BasicReference](referenceFormat object.ReferenceFormat, result *fanOutTaskResult[TReference]) TaskResultForTesting {
	getKeyReference := func(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) object.LocalReference {
		return util.Must(model_core.ComputeTopLevelMessageReference(key, referenceFormat))
	}
	out := TaskResultForTesting{WaitingKeys: map[object.LocalReference][]object.LocalReference{}}
	for _, key := range result.neededKeys {
		out.NeededKeys = append(out.NeededKeys, getKeyReference(key))
	}
	for _, waitingKey := range result.waitingKeys {
		references := []object.LocalReference{}
		for _, index := range waitingKey.neededKeysIndices {
			references = append(references, out.NeededKeys[index])
		}
		out.WaitingKeys[waitingKey.keyReference] = references
	}
	for _, impureResult := range result.impureResults {
		out.ImpureResults = append(out.ImpureResults, ImpureResultForTesting{
			KeyReference: getKeyReference(impureResult.key),
			TagKeyHash:   impureResult.tagKeyHash.Value,
			Reference:    impureResult.reference.GetLocalReference(),
		})
	}
	if result.failure != nil {
		for _, key := range result.failure.stackTraceKeys {
			out.StackTrace = append(out.StackTrace, getKeyReference(key))
		}
		out.Err = status.Convert(result.failure.err).String()
	}
	return out
}

// getTransferredTaskResult obtains the result of a task, storing it in a
// Result message and reading it back in the same way as is done if the
// task is run by another builder.
func getTransferredTaskResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	rc *RecursiveComputer[TReference, TMetadata],
	keyStates []*KeyState[TReference, TMetadata],
	errEvaluation error,
	objectReader model_parser.ObjectReader[TReference, model_core.Message[[]byte, TReference]],
) (*fanOutTaskResult[TReference], *fanOutTaskResult[TReference], error) {
	result, err := rc.getTaskResult(ctx, keyStates, errEvaluation)
	if err != nil {
		return nil, nil, err
	}
	message, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_evaluation_pb.ResultBuilder, error) {
		out := &model_evaluation_pb.ResultBuilder{}
		return out, encodeFanOutTaskResult(ctx, rc.btreeOptions, rc.referenceFormat, patcher, rc.objectManager, result, out)
	})
	if err != nil {
		return nil, nil, err
	}
	builtMessage := model_core.BuildPatched(message)
	if builtMessage.Message.SizeBytes() == 0 {
		// Empty messages are not stored in an object.
		return result, &fanOutTaskResult[TReference]{}, nil
	}
	created, err := model_core.MarshalAndEncodeDeterministic(builtMessage, rc.referenceFormat, rc.btreeOptions.Encoder)
	if err != nil {
		return nil, nil, err
	}
	captured, err := created.Value.Capture(ctx, rc.objectManager)
	if err != nil {
		return nil, nil, err
	}
	encodedObjectParser := model_parser.NewEncodedObjectParser[TReference](rc.btreeOptions.Encoder)
	resultMessage, err := model_parser.NewParsedObjectReader(
		objectReader,
		model_parser.NewChainedObjectParser(
			encodedObjectParser,
			model_parser.NewProtoObjectParser[TReference, model_evaluation_pb.ResultView](),
		),
	).ReadObject(ctx, model_core.CopyDecodable(created, rc.objectManager.ReferenceObject(captured)))
	if err != nil {
		return nil, nil, err
	}
	decodedResult, err := decodeFanOutTaskResult(
		ctx,
		rc.referenceFormat,
		model_parser.NewParsedObjectReader(
			objectReader,
			model_parser.NewChainedObjectParser(
				encodedObjectParser,
				model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_evaluation_pb.KeysView]](),
			),
		),
		model_parser.NewParsedObjectReader(
			objectReader,
			model_parser.NewChainedObjectParser(
				encodedObjectParser,
				model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_evaluation_pb.ImpureResultsView]](),
			),
		),
		resultMessage,
	)
	return result, decodedResult, err
}

// GetTaskResultForTesting returns the result of a task, both before and
// after storing it in a Result message.
func GetTaskResultForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	rc *RecursiveComputer[TReference, TMetadata],
	keyStates []*KeyState[TReference, TMetadata],
	errEvaluation error,
	objectReader model_parser.ObjectReader[TReference, model_core.Message[[]byte, TReference]],
) (TaskResultForTesting, TaskResultForTesting, error) {
	result, decodedResult, err := getTransferredTaskResult(ctx, rc, keyStates, errEvaluation, objectReader)
	if err != nil {
		return TaskResultForTesting{}, TaskResultForTesting{}, err
	}
	return taskResultForTesting(rc.referenceFormat, result), taskResultForTesting(rc.referenceFormat, decodedResult), nil
}

// ErrStalledForTesting exposes errStalled to tests.
var ErrStalledForTesting = errStalled

// FanOutTaskResultForTesting is the result of a task that is returned by
// FanOutTaskRunnerForTesting.
type FanOutTaskResultForTesting = fanOutTaskResult[object.LocalReference]

// NewFailedTaskResultForTesting returns the result of a task that failed
// for a reason that isn't related to any of its keys.
func NewFailedTaskResultForTesting(err error) *FanOutTaskResultForTesting {
	return &FanOutTaskResultForTesting{failure: &fanOutFailure[object.LocalReference]{err: err}}
}

// FanOutTaskRunnerForTesting is a function that evaluates cut points on
// behalf of a build.
type FanOutTaskRunnerForTesting func(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], deadline time.Time, reportExecuting func()) (*FanOutTaskResultForTesting, error)

func (f FanOutTaskRunnerForTesting) runTask(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], deadline time.Time, reportExecuting func()) (*FanOutTaskResultForTesting, error) {
	return f(ctx, keys, deadline, reportExecuting)
}

// SetFanOutCoordinatorForTesting exposes
// RecursiveComputer.setFanOutCoordinator() to tests.
func SetFanOutCoordinatorForTesting[TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[object.LocalReference, TMetadata], runner FanOutTaskRunnerForTesting, maximumConcurrentTasks, maximumTaskSize uint32, heapBudgetBytes uint64, isOverHeapBudget bool) {
	rc.setFanOutCoordinator(runner, fanOutLimits{
		maximumConcurrentTasks: maximumConcurrentTasks,
		maximumTaskSize:        maximumTaskSize,
		heapBudgetBytes:        heapBudgetBytes,
		probeTime:              fanOutProbeTime,
		minimumRetryInterval:   time.Millisecond,
		maximumRetryInterval:   10 * time.Millisecond,
	})
	rc.fanOutCoordinator.isOverHeapBudget = isOverHeapBudget
}

// IsOverHeapBudgetForTesting returns whether cut points are left for
// other builders to evaluate, because the heap has become too large.
func IsOverHeapBudgetForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.fanOutCoordinator.isOverHeapBudget
}

// EvaluateTaskForTesting evaluates keys in the same way as a builder does
// if it executes a task.
func EvaluateTaskForTesting[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	rc *RecursiveComputer[object.LocalReference, TMetadata],
	queues RecursiveComputerEvaluationQueues[object.LocalReference, TMetadata],
	keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference],
	objectReader model_parser.ObjectReader[object.LocalReference, model_core.Message[[]byte, object.LocalReference]],
) (*FanOutTaskResultForTesting, error) {
	keyStates, err := StartTaskForTesting(rc, keys)
	if err != nil {
		return nil, err
	}
	_, result, err := getTransferredTaskResult(
		ctx,
		rc,
		keyStates,
		EvaluateAndUploadForTesting(ctx, rc, queues, keyStates /* uploadConcurrency = */, 2),
		objectReader,
	)
	return result, err
}

// IsEvaluatedForTesting returns whether a key has been evaluated.
func IsEvaluatedForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], keyReference object.LocalReference) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	ks, ok := rc.keys[keyReference]
	return ok && ks.valueState.isEvaluated()
}

// GetStackTraceForTesting returns the references of the keys leading up to
// a failure.
func GetStackTraceForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](err error) []object.LocalReference {
	var keyReferences []object.LocalReference
	for {
		var nestedErr NestedError[TReference, TMetadata]
		if !errors.As(err, &nestedErr) {
			return keyReferences
		}
		keyReferences = append(keyReferences, nestedErr.KeyState.keyReference)
		err = nestedErr.Err
	}
}

var (
	// FanOutProbeTimeForTesting exposes fanOutProbeTime to tests.
	FanOutProbeTimeForTesting = fanOutProbeTime
	// FanOutHeapPollIntervalForTesting exposes fanOutHeapPollInterval
	// to tests.
	FanOutHeapPollIntervalForTesting = fanOutHeapPollInterval
	// ShouldFanOutForTesting exposes shouldFanOut() to tests.
	ShouldFanOutForTesting = shouldFanOut
	// CheckFanOutDeadlineForTesting exposes checkFanOutDeadline() to
	// tests.
	CheckFanOutDeadlineForTesting = checkFanOutDeadline
)

// IsImpureResultRecordedForTesting returns whether any values of keys of
// functions that are not pure were used.
func IsImpureResultRecordedForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return len(rc.impureResults) > 0
}

// SessionForTesting is a session that can be stored in a
// SessionCacheForTesting.
type SessionForTesting struct {
	RecursiveComputer *RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	Closed            func()
}

func (s *SessionForTesting) close() {
	s.Closed()
}

// SessionCacheForTesting exposes fanOutSessionCache to tests.
type SessionCacheForTesting struct {
	cache *fanOutSessionCache[*SessionForTesting]
}

// NewSessionCacheForTesting exposes newFanOutSessionCache() to tests.
func NewSessionCacheForTesting(clock clock.Clock, idleTimeout time.Duration, heapBudgetBytes uint64, getHeapBytes func(collectGarbage bool) uint64) SessionCacheForTesting {
	return SessionCacheForTesting{cache: newFanOutSessionCache[*SessionForTesting](clock, idleTimeout, heapBudgetBytes, getHeapBytes)}
}

// Acquire exposes fanOutSessionCache.acquire() to tests.
func (c SessionCacheForTesting) Acquire(buildID string, attempt uint32) (*SessionForTesting, bool) {
	return c.cache.acquire(fanOutSessionKey{buildID: buildID}, attempt)
}

// Release exposes fanOutSessionCache.release() to tests.
func (c SessionCacheForTesting) Release(buildID string, attempt uint32, session *SessionForTesting) {
	c.cache.release(fanOutSessionKey{buildID: buildID}, attempt, session)
}

// DropAll exposes fanOutSessionCache.dropAll() to tests.
func (c SessionCacheForTesting) DropAll() {
	c.cache.dropAll()
}
