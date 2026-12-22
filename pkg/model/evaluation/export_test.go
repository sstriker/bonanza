package evaluation

import (
	"context"
	"crypto/sha256"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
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

// GetNeededCutPointsForTesting exposes
// RecursiveComputer.getNeededCutPoints() to tests, returning references
// of keys.
func GetNeededCutPointsForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], keyStates []*KeyState[TReference, TMetadata]) map[object.LocalReference][]object.LocalReference {
	neededCutPoints := map[object.LocalReference][]object.LocalReference{}
	for ks, needed := range rc.getNeededCutPoints(keyStates) {
		references := []object.LocalReference{}
		for _, ksNeeded := range sortedKeyStates(needed) {
			references = append(references, ksNeeded.keyReference)
		}
		neededCutPoints[ks.keyReference] = references
	}
	return neededCutPoints
}

// ErrStalledForTesting exposes errStalled to tests.
var ErrStalledForTesting = errStalled
