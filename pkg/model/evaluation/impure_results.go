package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	model_tag "bonanza.build/pkg/model/tag"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	impureResultsPrometheusMetrics sync.Once

	impureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_results_total",
			Help:      "Number of values of keys of functions that are not pure that were written to the cache, partitioned by whether storage kept a value having the same reference, a value that another build wrote first describing the same outcome, a different one, or a failure where this build was successful, one that could not be compared, or a cache entry of a different kind, or rejected the value.",
		},
		[]string{"outcome"},
	)
	impureResultsSameReference    = impureResultsTotal.WithLabelValues("same_reference")
	impureResultsSameOutcome      = impureResultsTotal.WithLabelValues("same_outcome")
	impureResultsDifferentOutcome = impureResultsTotal.WithLabelValues("different_outcome")
	impureResultsKeptFailure      = impureResultsTotal.WithLabelValues("kept_failure")
	impureResultsComparisonFailed = impureResultsTotal.WithLabelValues("comparison_failed")
	impureResultsDifferentKind    = impureResultsTotal.WithLabelValues("different_kind")
	impureResultsRejected         = impureResultsTotal.WithLabelValues("rejected")

	supersededEvaluationRestartsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "superseded_evaluation_restarts_total",
			Help:      "Number of times evaluations were restarted, because storage kept values of keys of functions that are not pure that were written by other builds, describing different outcomes.",
		},
	)
)

func registerImpureResultsMetrics() {
	impureResultsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(impureResultsTotal)
		prometheus.MustRegister(supersededEvaluationRestartsTotal)
	})
}

// supersedingResult identifies a value of a key of a function that is not
// pure that storage kept instead of one having a different outcome.
type supersedingResult struct {
	tagKeyHash [sha256.Size]byte
	// The reference of the LookupResult containing the value.
	reference object.LocalReference
}

// impureValueConfirmation indicates whether the value of a key of a
// function that is not pure that is used by an evaluation is the one
// that storage kept.
type impureValueConfirmation uint8

const (
	// The value was computed by this evaluation, and storage has not
	// yet reported which value it kept.
	impureValuePending impureValueConfirmation = iota
	// The value was obtained from the cache, storage reported that
	// it kept it, or storage kept a value describing the same outcome
	// that the evaluation adopted.
	impureValueConfirmed
	// Storage kept another value or rejected the value, or the value
	// was not written. This includes values describing successful
	// outcomes that an evaluation that was restarted retained, as
	// storage kept a failure in their place.
	impureValueUnconfirmed
)

// impureKeyState is the part of the state of a key of a function that is
// not pure that tracks whether storage kept its value.
//
// The tag keys of lookup results of keys depending on it contain its
// value. Other builds obtain the value that storage kept, meaning that
// lookup results keyed by another value are of no use to them. Uploads
// of lookup results that list the key as a dependency are therefore held
// while the value is pending, and skipped if it turns out to be
// unconfirmed.
//
// All fields are protected by the RecursiveComputer's lock.
type impureKeyState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	confirmation impureValueConfirmation

	// The reference of the LookupResult whose value is used by this
	// evaluation. It is set when the value is obtained from the
	// cache, or right before it is written.
	ownResult TReference
	// Whether the value was written to storage.
	written bool
	// Whether ProcessNextUploadableKey() has finished uploading the
	// value. The value only leaves the pending state once that is
	// the case, so that keys depending on it don't observe a value
	// state that is replaced afterwards.
	uploaded bool
	// Set if storage reported which value it kept before the upload
	// finished.
	answered bool
	answer   impureValueConfirmation
	// Set if storage kept a value that another build wrote, which
	// describes the same outcome. The evaluation adopts it when the
	// value leaves the pending state.
	adoption *impureValueAdoption[TReference]
	// The value state of the key after adopting the value that
	// storage kept.
	adoptedValueState valueState[TReference, TMetadata]

	// Keys whose uploads are held until the value leaves the pending
	// state.
	heldUploads []*KeyState[TReference, TMetadata]
}

// confirmImpureValue is called when the value of a key of a function
// that is not pure is obtained from the cache. As storage only keeps the
// first value written, it is the one that other builds obtain as well,
// unless it was retained by an evaluation that was restarted (see
// readRetainedLookupResult()).
func (rc *RecursiveComputer[TReference, TMetadata]) confirmImpureValue(ks *KeyState[TReference, TMetadata], reference TReference, retained bool) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks.impureState.ownResult = reference
	if retained {
		rc.resolveImpureValueLocked(ks, impureValueUnconfirmed)
	} else {
		rc.resolveImpureValueLocked(ks, impureValueConfirmed)
	}
}

// writingImpureValue is called right before the value of a key of a
// function that is not pure is written to storage.
func (rc *RecursiveComputer[TReference, TMetadata]) writingImpureValue(ks *KeyState[TReference, TMetadata], reference TReference) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks.impureState.ownResult = reference
	ks.impureState.written = true
}

// impureValueAdoption contains the properties of a value of a key of a
// function that is not pure that storage kept in place of the value
// that the evaluation computed, describing the same outcome.
type impureValueAdoption[TReference any] struct {
	lookupResultReference           model_core.Decodable[TReference]
	dependenciesHashRecordReference object.LocalReference
}

// receiveImpureResult is called when storage has processed a write of
// the value of a key of a function that is not pure. If storage kept a
// value that another build wrote first, subsequent builds obtain that
// one. If both values describe the same outcome, this evaluation adopts
// the value that was kept, so that results that it derives from it are
// keyed by it. Otherwise it continues to use its own value, and the
// evaluation is superseded.
//
// The exception is if this evaluation obtained a successful outcome,
// while the value that was kept describes a failure. Restarting could
// then cause the evaluation to fail, or to continue without the outcome.
// The value is retained in that case, even if evaluation is restarted
// for another reason. If the values can't be compared, evaluation also
// continues, as restarting it merely prevents duplicate work.
//
// Storage may also keep a list of missing dependencies that was written
// by an evaluation having a different set of dependencies, as described
// at uploadLookupResultChain(). Such entries don't provide another
// value for the key.
//
// This function may be called before or after ProcessNextUploadableKey()
// has finished uploading the key.
func (rc *RecursiveComputer[TReference, TMetadata]) receiveImpureResult(ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, kept TReference, keptIsResult bool, err error) {
	if err != nil {
		impureResultsRejected.Inc()
		rc.answerImpureValue(ks, impureValueUnconfirmed, nil)
		return
	}
	if !keptIsResult {
		impureResultsDifferentKind.Inc()
		rc.answerImpureValue(ks, impureValueUnconfirmed, nil)
		return
	}
	rc.lock.RLock()
	own := ks.impureState.ownResult
	rc.lock.RUnlock()
	if bytes.Equal(own.GetRawReference(), kept.GetRawReference()) {
		impureResultsSameReference.Inc()
		rc.answerImpureValue(ks, impureValueConfirmed, nil)
		return
	}

	// Comparing values may require reading objects from storage.
	// Don't block processing of other messages from storage.
	rc.outcomeComparisons.Go(func() {
		keptLookupResultReference := model_core.CopyDecodable(tagKeyHash, kept)
		comparison, keptValue, err := rc.compareOutcomes(
			rc.outcomeComparisonsContext,
			ks,
			model_core.CopyDecodable(tagKeyHash, own),
			keptLookupResultReference,
		)
		if err != nil {
			log.Printf("Failed to compare outcomes of values of key with reference %s, continuing to use own value: %s", ks.keyReference, err)
			impureResultsComparisonFailed.Inc()
			rc.answerImpureValue(ks, impureValueUnconfirmed, nil)
			return
		}
		switch comparison {
		case OutcomeSame:
		case OutcomeKeptFailure:
			impureResultsKeptFailure.Inc()
			rc.lock.Lock()
			rc.retainedResults[tagKeyHash.Value] = own
			rc.answerImpureValueLocked(ks, impureValueUnconfirmed)
			rc.lock.Unlock()
			return
		default:
			impureResultsDifferentOutcome.Inc()
			result := supersedingResult{
				tagKeyHash: tagKeyHash.Value,
				reference:  kept.GetLocalReference(),
			}
			rc.lock.Lock()
			if rc.supersedingResults != nil {
				if _, ok := rc.supersedingResults[result]; !ok {
					rc.supersedingResults[result] = struct{}{}
					rc.supersedeLocked()
				}
			}
			rc.answerImpureValueLocked(ks, impureValueUnconfirmed)
			rc.lock.Unlock()
			return
		}
		impureResultsSameOutcome.Inc()
		rc.answerImpureValue(ks, impureValueConfirmed, &impureValueAdoption[TReference]{
			lookupResultReference:           keptLookupResultReference,
			dependenciesHashRecordReference: rc.computeDependenciesHashRecordReference(ks.keyReference, keptValue),
		})
	})
}

// compareOutcomes compares the values contained in two LookupResults of
// the same key. The value contained in the second one is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) compareOutcomes(ctx context.Context, ks *KeyState[TReference, TMetadata], own, kept model_core.Decodable[TReference]) (OutcomeComparison, model_core.TopLevelMessage[[]byte, TReference], error) {
	var values [2]model_core.TopLevelMessage[[]byte, TReference]
	key, err := rc.GetKeyStateKeyMessage(ctx, ks)
	if err != nil {
		return OutcomeDifferent, values[1], util.StatusWrap(err, "Failed to obtain key")
	}
	for i, reference := range []model_core.Decodable[TReference]{own, kept} {
		lookupResult, err := rc.lookupResultReader.ReadObject(ctx, reference)
		if err != nil {
			return OutcomeDifferent, values[1], util.StatusWrapf(err, "Failed to read lookup result with reference %s", reference.Value.GetLocalReference())
		}
		values[i], err = model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
		if err != nil {
			return OutcomeDifferent, values[1], util.StatusWrapf(err, "Invalid value in lookup result with reference %s", reference.Value.GetLocalReference())
		}
	}
	comparison, err := rc.base.CompareOutcomes(ctx, key, values[0], values[1], rc.newEnvironment(ctx, ks))
	return comparison, values[1], err
}

// answerImpureValue is identical to answerImpureValueLocked(), except
// that it acquires the RecursiveComputer's lock.
func (rc *RecursiveComputer[TReference, TMetadata]) answerImpureValue(ks *KeyState[TReference, TMetadata], confirmation impureValueConfirmation, adoption *impureValueAdoption[TReference]) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks.impureState.adoption = adoption
	rc.answerImpureValueLocked(ks, confirmation)
}

// answerImpureValueLocked records whether storage kept the value of a
// key of a function that is not pure. If the key is still being
// uploaded, the value only leaves the pending state once the upload
// completes.
func (rc *RecursiveComputer[TReference, TMetadata]) answerImpureValueLocked(ks *KeyState[TReference, TMetadata], confirmation impureValueConfirmation) {
	is := ks.impureState
	if is.uploaded {
		rc.resolveImpureValueLocked(ks, confirmation)
	} else {
		is.answered = true
		is.answer = confirmation
	}
}

// uploadedImpureKeyLocked is called by ProcessNextUploadableKey() after
// uploading a key of a function that is not pure.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadedImpureKeyLocked(ks *KeyState[TReference, TMetadata]) {
	is := ks.impureState
	if is.adoptedValueState != nil {
		// The key was processed once more after it adopted the
		// value that storage kept. Don't revert to its own value.
		ks.valueState = is.adoptedValueState
	}
	is.uploaded = true
	if is.answered {
		is.answered = false
		rc.resolveImpureValueLocked(ks, is.answer)
	} else if !is.written {
		// The value was not written, for example because the
		// value of one of its own dependencies was not kept.
		// Storage will thus not report anything.
		rc.resolveImpureValueLocked(ks, impureValueUnconfirmed)
	}
}

// resolveImpureValueLocked lets the value of a key of a function that is
// not pure leave the pending state. If storage kept a value describing
// the same outcome, it is adopted first. Uploads that were held are
// resumed, so that they are keyed by the value that is adopted.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveImpureValueLocked(ks *KeyState[TReference, TMetadata], confirmation impureValueConfirmation) {
	is := ks.impureState
	if is.confirmation != impureValuePending {
		return
	}
	if adoption := is.adoption; adoption != nil && confirmation == impureValueConfirmed {
		// Values of keys of functions that are not pure are
		// always uploaded as values (see storesGraphlets()).
		// Replace the reference to the LookupResult and the
		// DependenciesHashRecord. Keys depending on it obtain
		// the value from the cache from now on.
		if vs, ok := ks.valueState.(*variableDependenciesValueUploadedValueState[TReference, TMetadata]); ok {
			is.adoptedValueState = &variableDependenciesValueUploadedValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
					dependenciesHashRecordReference: adoption.dependenciesHashRecordReference,
					graphletHeight:                  vs.graphletHeight,
				},
				hitValueLookupResultReference: adoption.lookupResultReference,
				directVariableDependencies:    vs.directVariableDependencies,
			}
			ks.valueState = is.adoptedValueState
			is.ownResult = adoption.lookupResultReference.Value
		} else {
			confirmation = impureValueUnconfirmed
		}
	}
	is.confirmation = confirmation
	for _, ksHeld := range is.heldUploads {
		rc.uploadingKeys.remove(ksHeld)
		rc.evaluatedKeys.pushLast(ksHeld)
	}
	rc.heldUploadsCount -= len(is.heldUploads)
	is.heldUploads = nil
	rc.evaluatedKeysWait.Broadcast()
}

// holdUploadLocked returns whether the upload of a key needs to be held,
// because the values of one or more keys of functions that are not pure
// that are listed by the lookup results to be uploaded are pending. If
// so, the upload is resumed once the value leaves the pending state.
//
// Only computed values and graphlets are uploaded. Lookup results of
// values list their direct dependencies, while those of graphlets list
// their hoisted dependencies. As keys of functions that are not pure are
// always hoisted, only the latter need to be checked.
func (rc *RecursiveComputer[TReference, TMetadata]) holdUploadLocked(ks *KeyState[TReference, TMetadata]) bool {
	var hoistedDependencies []*KeyState[TReference, TMetadata]
	switch vs := ks.valueState.(type) {
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		hoistedDependencies = vs.hoistedVariableDependencies
	case *variableDependenciesMarshaledValueState[TReference, TMetadata]:
		hoistedDependencies = vs.hoistedVariableDependencies
	default:
		return false
	}
	for _, ksDep := range hoistedDependencies {
		if is := ksDep.impureState; is != nil && is.confirmation == impureValuePending {
			is.heldUploads = append(is.heldUploads, ks)
			rc.heldUploadsCount++
			return true
		}
	}
	return false
}

// impureValuesConfirmed returns whether the values of all keys of
// functions that are not pure in a list of dependencies are the ones
// that storage kept. Lookup results listing these dependencies may only
// be written if that is the case. Otherwise their tag keys would contain
// values that other builds don't obtain.
func (rc *RecursiveComputer[TReference, TMetadata]) impureValuesConfirmed(dependencies []*KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	for _, ksDep := range dependencies {
		if is := ksDep.impureState; is != nil && is.confirmation != impureValueConfirmed {
			return false
		}
	}
	return true
}

// readRetainedLookupResult reads the LookupResult message of a key of a
// function that is not pure. It is identical to readLookupResult(),
// except that it returns the result that was obtained by an evaluation
// that was restarted, if storage kept a failure in its place.
//
// Whether the result was retained is returned as well. The value it
// contains is not the one that storage kept.
func (rc *RecursiveComputer[TReference, TMetadata]) readRetainedLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, bool, error) {
	rc.lock.RLock()
	retained, ok := rc.retainedResults[tagKeyHash.Value]
	rc.lock.RUnlock()
	if !ok {
		lookupResult, lookupResultReference, found, err := rc.readLookupResult(ctx, tagKeyHash)
		return lookupResult, lookupResultReference, found, false, err
	}
	lookupResult, lookupResultReference, found, err := rc.readLookupResultByReference(ctx, model_core.CopyDecodable(tagKeyHash, retained))
	return lookupResult, lookupResultReference, found, true, err
}

// supersedeLocked is called if storage kept a value of a key of a
// function that is not pure that was written by another build,
// describing a different outcome than the one used by this evaluation.
// Continuing would yield results that other builds don't use, while
// they already have or are computing results for the value that was
// kept. The evaluation should therefore be restarted (see
// evaluateRestartingIfSuperseded()).
//
// No more keys are evaluated from this point on. Keys that are
// currently being evaluated are permitted to complete, so that their
// results can be used by the restarted evaluation.
//
// TODO: Cancel actions whose results will be discarded on completion,
// because their inputs depend on the outcome that was superseded.
func (rc *RecursiveComputer[TReference, TMetadata]) supersedeLocked() {
	if !rc.superseded {
		rc.superseded = true
		if rc.evaluatingKeys.empty() {
			close(rc.drained)
		}
	}
}

// errSuperseded is returned when an evaluation did not complete, because
// it was superseded.
var errSuperseded = errors.New("evaluation was superseded by values written by other builds")

// evaluateRestartingIfSuperseded evaluates keys using a
// RecursiveComputer returned by newRecursiveComputer. If run returns
// errSuperseded, evaluation is restarted using a new RecursiveComputer.
// It obtains the values that were kept by storage from the cache, and
// any other results that don't depend on the ones that were superseded.
//
// Restarts are not repeated indefinitely, even if maximumRestarts is
// zero. A restarted evaluation obtains the values that were kept, so it
// can only be superseded by yet another value that a different build
// wrote. The same value does not cause more than one restart, so that
// evaluation completes if a restarted evaluation is unable to obtain it
// (e.g., because it can't be read).
//
// If maximumRestarts is non-zero, it limits the number of restarts. The
// last evaluation can't be superseded, meaning that it completes using
// its own values.
//
// An evaluation that is superseded after all requested keys have been
// evaluated is not restarted, as there is no more work that can be
// saved.
//
// The same holds if any of the requested keys failed to evaluate.
//
// TODO: Restart evaluations in the latter case as well, as the failure
// may be caused by the outcome that was superseded. For example, if an
// action failed to execute while storage kept a successful result, the
// failure tends to reach the requested key before storage has reported
// which value it kept. This requires that uploads are completed if
// evaluation fails.
//
// TODO: If storage kept a failure while this evaluation obtained a
// successful outcome, subsequent builds still obtain the failure. Most
// of these no longer occur once results of actions that did not run to
// completion are not cached:
// https://github.com/bonanzabuild/bonanza/pull/118. For the remaining
// ones, let storage prefer successes over failures (e.g., by using
// different epochs).
//
// The RecursiveComputer that was used last is returned, so that the
// outcomes of the evaluation can be obtained.
func evaluateRestartingIfSuperseded[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], error),
	run func(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
	maximumRestarts uint32,
) (*RecursiveComputer[TReference, TMetadata], error) {
	supersedingResults := map[supersedingResult]struct{}{}
	retainedResults := map[[sha256.Size]byte]TReference{}
	for restarts := uint32(0); ; restarts++ {
		rc, err := newRecursiveComputer()
		if err != nil {
			return nil, err
		}
		rc.outcomeComparisonsContext = ctx
		rc.retainedResults = retainedResults
		if maximumRestarts == 0 || restarts < maximumRestarts {
			rc.supersedingResults = supersedingResults
		}
		if err := run(ctx, rc); err != errSuperseded {
			return rc, err
		}

		// Ensure that the restarted evaluation is able to obtain
		// all results from the cache. Also wait for any other
		// outcomes to be compared, as those comparisons access
		// the maps of results that are shared with it.
		if err := flushTags(ctx); err != nil {
			return rc, util.StatusWrap(err, "Failed to write cached evaluation results")
		}
		rc.outcomeComparisons.Wait()
		supersededEvaluationRestartsTotal.Inc()
	}
}
