package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"slices"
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

// impureResult is a value of a key of a function that is not pure that is
// used by an evaluation.
type impureResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyState *KeyState[TReference, TMetadata]
	// The hash of the key of the tag under which the value is stored.
	tagKeyHash model_tag.DecodableKeyHash
	// The reference of the LookupResult containing the value.
	reference TReference
}

// supersededEvaluationState contains the results that need to be retained
// when an evaluation is superseded, so that they can be provided to the
// one that replaces it. The maps are identical to the ones having the
// same name in RecursiveComputer.
type supersededEvaluationState[TReference object.BasicReference] struct {
	supersedingResults map[supersedingResult]struct{}
	retainedResults    map[[sha256.Size]byte]TReference
}

func newSupersededEvaluationState[TReference object.BasicReference]() *supersededEvaluationState[TReference] {
	return &supersededEvaluationState[TReference]{
		supersedingResults: map[supersedingResult]struct{}{},
		retainedResults:    map[[sha256.Size]byte]TReference{},
	}
}

// recordImpureResult records the reference of the LookupResult
// containing the value of a key of a function that is not pure, right
// after obtaining it from the cache or before writing it. If one was
// recorded for the same tag previously, it was used by another builder
// that evaluated cut points. As this evaluation uses the provided one,
// it takes precedence.
func (rc *RecursiveComputer[TReference, TMetadata]) recordImpureResult(ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, reference TReference) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if recorded, ok := rc.impureResults[tagKeyHash.Value]; ok {
		if rc.fanOutCoordinator != nil && !bytes.Equal(recorded.GetRawReference(), reference.GetRawReference()) {
			rc.impureResults[tagKeyHash.Value] = reference
			rc.fanOutCoordinator.addConflictLocked(impureResultConflict[TReference, TMetadata]{
				keyState:   ks,
				tagKeyHash: tagKeyHash,
				own:        reference,
				other:      recorded,
			})
		}
	} else {
		rc.impureResults[tagKeyHash.Value] = reference
		rc.impureResultsOfRun = append(rc.impureResultsOfRun, impureResult[TReference, TMetadata]{
			keyState:   ks,
			tagKeyHash: tagKeyHash,
			reference:  reference,
		})
	}
}

// getImpureResultsOfRun returns the values of keys of functions that are
// not pure that the evaluation used, leaving out ones that were already
// used during previous runs. Results of keys depending on these are keyed
// by them. This allows other evaluations that use these results to
// determine whether they use the same values.
func (rc *RecursiveComputer[TReference, TMetadata]) getImpureResultsOfRun() []impureResult[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return slices.Clone(rc.impureResultsOfRun)
}

// receiveImpureResult is called when storage has processed a write of
// the value of a key of a function that is not pure. If storage kept a
// value that another build wrote first, subsequent builds obtain that
// one, while this evaluation continues to use its own. If the values
// describe different outcomes, the evaluation is superseded.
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
func (rc *RecursiveComputer[TReference, TMetadata]) receiveImpureResult(ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, kept TReference, keptIsResult bool, err error) {
	if err != nil {
		impureResultsRejected.Inc()
		return
	}
	if !keptIsResult {
		impureResultsDifferentKind.Inc()
		return
	}
	rc.lock.RLock()
	own := rc.impureResults[tagKeyHash.Value]
	rc.lock.RUnlock()
	if bytes.Equal(own.GetRawReference(), kept.GetRawReference()) {
		impureResultsSameReference.Inc()
		return
	}

	// Comparing values may require reading objects from storage.
	// Don't block processing of other messages from storage.
	rc.outcomeComparisons.Go(func() {
		comparison, err := rc.compareOutcomes(
			rc.outcomeComparisonsContext,
			rc.newEnvironment(rc.outcomeComparisonsContext, ks),
			model_core.CopyDecodable(tagKeyHash, own),
			model_core.CopyDecodable(tagKeyHash, kept),
		)
		if err != nil {
			log.Printf("Failed to compare outcomes of values of key with reference %s, continuing to use own value: %s", ks.keyReference, err)
			impureResultsComparisonFailed.Inc()
			return
		}
		switch comparison {
		case OutcomeSame:
			impureResultsSameOutcome.Inc()
		case OutcomeKeptFailure:
			rc.lock.Lock()
			rc.retainedResults[tagKeyHash.Value] = own
			rc.lock.Unlock()
			impureResultsKeptFailure.Inc()
		default:
			rc.supersedeByResult(supersedingResult{
				tagKeyHash: tagKeyHash.Value,
				reference:  kept.GetLocalReference(),
			})
			impureResultsDifferentOutcome.Inc()
		}
	})
}

// supersedeByResult supersedes the evaluation, because a key of a function
// that is not pure has another value that describes a different outcome.
// This is not done if the same value already superseded a previous
// evaluation, as restarting evaluation did not cause it to be used.
//
// TODO: Storage could keep a log of values that were not kept, together
// with the ones that were. Obtaining conflicts from there would allow
// them to be detected while other builders are still using such values.
func (rc *RecursiveComputer[TReference, TMetadata]) supersedeByResult(result supersedingResult) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if rc.supersedingResults != nil {
		if _, ok := rc.supersedingResults[result]; !ok {
			rc.supersedingResults[result] = struct{}{}
			rc.supersedeLocked()
		}
	}
}

// compareOutcomes compares the values contained in two LookupResults of
// the same key, using an environment that was created for that key.
func (rc *RecursiveComputer[TReference, TMetadata]) compareOutcomes(ctx context.Context, e *recursivelyComputingEnvironment[TReference, TMetadata], own, kept model_core.Decodable[TReference]) (OutcomeComparison, error) {
	key, err := rc.GetKeyStateKeyMessage(ctx, e.keyState)
	if err != nil {
		return OutcomeDifferent, util.StatusWrap(err, "Failed to obtain key")
	}
	var values [2]model_core.TopLevelMessage[[]byte, TReference]
	for i, reference := range []model_core.Decodable[TReference]{own, kept} {
		lookupResult, err := rc.lookupResultReader.ReadObject(ctx, reference)
		if err != nil {
			return OutcomeDifferent, util.StatusWrapf(err, "Failed to read lookup result with reference %s", reference.Value.GetLocalReference())
		}
		values[i], err = model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
		if err != nil {
			return OutcomeDifferent, util.StatusWrapf(err, "Invalid value in lookup result with reference %s", reference.Value.GetLocalReference())
		}
	}
	return rc.base.CompareOutcomes(ctx, key, values[0], values[1], e)
}

// readRetainedLookupResult reads the LookupResult message of a key of a
// function that is not pure. It is identical to readLookupResult(),
// except that it returns the result that was obtained by an evaluation
// that was restarted, if storage kept a failure in its place.
//
// If other builders evaluate cut points, it also returns the value that
// they were the first to report. Cut points were evaluated using that
// value, while storage may have kept another one (e.g., a failure
// written by another build). Cut points would then not be found.
func (rc *RecursiveComputer[TReference, TMetadata]) readRetainedLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, error) {
	rc.lock.RLock()
	retained, ok := rc.retainedResults[tagKeyHash.Value]
	if !ok && rc.fanOutCoordinator != nil {
		retained, ok = rc.impureResults[tagKeyHash.Value]
	}
	rc.lock.RUnlock()
	if !ok {
		return rc.readLookupResult(ctx, tagKeyHash)
	}
	return rc.readLookupResultByReference(ctx, model_core.CopyDecodable(tagKeyHash, retained))
}

// supersedeLocked is called if storage kept a value of a key of a
// function that is not pure that was written by another build,
// describing a different outcome than the one used by this evaluation.
// It is also called if another builder that evaluated cut points used
// such a value. Continuing would yield results that other builds don't
// use, while they already have or are computing results for the value
// that was kept. The evaluation should therefore be restarted (see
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

func (rc *RecursiveComputer[TReference, TMetadata]) isSuperseded() bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.superseded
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
// Tasks that evaluate cut points on behalf of another builder are the
// exception to both of these. They complete long before the build does,
// meaning that storage may not have reported which values it kept. As
// the build uses the values that tasks report, wait for storage to do
// so.
//
// The RecursiveComputer that was used last is returned, so that the
// outcomes of the evaluation can be obtained. The provided state should
// be reused if that RecursiveComputer is used to evaluate more keys.
func evaluateRestartingIfSuperseded[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	state *supersededEvaluationState[TReference],
	newRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], error),
	run func(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
	maximumRestarts uint32,
) (*RecursiveComputer[TReference, TMetadata], error) {
	for restarts := uint32(0); ; restarts++ {
		rc, err := newRecursiveComputer()
		if err != nil {
			return nil, err
		}
		rc.outcomeComparisonsContext = ctx
		rc.retainedResults = state.retainedResults
		if maximumRestarts == 0 || restarts < maximumRestarts {
			rc.supersedingResults = state.supersedingResults
		}
		errRun := run(ctx, rc)
		if errRun != errSuperseded && rc.fanOutRole != fanOutRoleTask {
			return rc, errRun
		}

		// Ensure that the restarted evaluation is able to obtain
		// all results from the cache. Also wait for any other
		// outcomes to be compared, as those comparisons access
		// the maps of results that are shared with it.
		if err := flushTags(ctx); err != nil {
			return rc, util.StatusWrap(err, "Failed to write cached evaluation results")
		}
		rc.outcomeComparisons.Wait()
		if errRun != errSuperseded && !rc.isSuperseded() {
			return rc, errRun
		}
		supersededEvaluationRestartsTotal.Inc()
	}
}
