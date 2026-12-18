package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	impureResultsPrometheusMetrics sync.Once

	impureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_results_total",
			Help:      "Number of graphlets and values of keys of functions that are not pure that were written to the cache, partitioned by whether storage kept a value having the same reference, a different value that another build wrote first, or an entry of another kind, which results cannot replace.",
		},
		[]string{"outcome"},
	)
	impureResultsSameReference      = impureResultsTotal.WithLabelValues("same_reference")
	impureResultsDifferentReference = impureResultsTotal.WithLabelValues("different_reference")
	impureResultsDifferentKind      = impureResultsTotal.WithLabelValues("different_kind")

	impureResultVerificationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_result_verifications_total",
			Help:      "Number of tags of graphlets and values of keys of functions that are not pure that superseded evaluations obtained or wrote, and that were resolved before restarting, partitioned by whether storage still keeps the same value.",
		},
		[]string{"outcome"},
	)
	impureResultVerificationsKept    = impureResultVerificationsTotal.WithLabelValues("kept")
	impureResultVerificationsLost    = impureResultVerificationsTotal.WithLabelValues("lost")
	impureResultVerificationsMissing = impureResultVerificationsTotal.WithLabelValues("missing")

	supersededEvaluationRestartsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "superseded_evaluation_restarts_total",
			Help:      "Number of times evaluations were restarted, because storage kept values of keys of functions that are not pure written by other builds.",
		},
	)
)

func registerImpureResultsMetrics() {
	impureResultsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(impureResultsTotal)
		prometheus.MustRegister(impureResultVerificationsTotal)
		prometheus.MustRegister(supersededEvaluationRestartsTotal)
	})
}

// receiveImpureResult is called when storage has processed the write
// of a graphlet or value of a key of a function that is not pure,
// providing the reference of the value that storage kept. If it
// differs from the one that was written, another build wrote a
// different value first. That build and subsequent builds obtain the
// other value, while this build continues to use its own. The
// evaluation is then superseded (see evaluateRestartingIfSuperseded()).
//
// Storage may also keep an entry of another kind that was written
// without an epoch (e.g., a list of missing dependencies of another
// evaluation of the key), which results cannot replace. Such entries
// lead lookups elsewhere, as opposed to providing another value. They
// don't supersede the evaluation.
func (rc *RecursiveComputer[TReference, TMetadata]) receiveImpureResult(tagKeyHash [sha256.Size]byte, written, kept TReference, keptIsResult bool) {
	if bytes.Equal(written.GetRawReference(), kept.GetRawReference()) {
		impureResultsSameReference.Inc()
		rc.recordImpureResult(tagKeyHash, written)
	} else if keptIsResult {
		impureResultsDifferentReference.Inc()
		rc.recordImpureResult(tagKeyHash, written)
		rc.supersededOnce.Do(func() { close(rc.superseded) })
	} else {
		impureResultsDifferentKind.Inc()
	}
}

// recordImpureResult records the reference of a graphlet or value of a
// key of a function that is not pure that was obtained from the cache
// or written to it, so that verifyImpureResults() can check whether
// storage still keeps it.
func (rc *RecursiveComputer[TReference, TMetadata]) recordImpureResult(tagKeyHash [sha256.Size]byte, reference TReference) {
	rc.impureResultsLock.Lock()
	rc.impureResults[tagKeyHash] = reference
	rc.impureResultsLock.Unlock()
}

// isSuperseded returns whether storage reported that it kept a value
// written by another build for a key of a function that is not pure,
// instead of the value written by the evaluation.
func (rc *RecursiveComputer[TReference, TMetadata]) isSuperseded() bool {
	select {
	case <-rc.superseded:
		return true
	default:
		return false
	}
}

// verifyImpureResultsConcurrency is the maximum number of tags that
// verifyImpureResults() resolves in parallel.
const verifyImpureResultsConcurrency = 64

// verifyImpureResults resolves the tags of all graphlets and values of
// keys of functions that are not pure that the evaluation obtained from
// the cache or wrote to it, and counts whether storage still keeps
// them. It is called before a superseded evaluation is restarted, so
// that the number of values that were superseded at once can be
// observed.
func (rc *RecursiveComputer[TReference, TMetadata]) verifyImpureResults(ctx context.Context) error {
	rc.impureResultsLock.Lock()
	impureResults := maps.Clone(rc.impureResults)
	rc.impureResultsLock.Unlock()

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(verifyImpureResultsConcurrency)
	for tagKeyHash, reference := range impureResults {
		group.Go(func() error {
			kept, err := rc.tagStore.ResolveTag(groupCtx, tagKeyHash)
			if err != nil {
				if status.Code(err) == codes.NotFound {
					impureResultVerificationsMissing.Inc()
					return nil
				}
				return err
			}
			if bytes.Equal(kept.GetRawReference(), reference.GetRawReference()) {
				impureResultVerificationsKept.Inc()
			} else {
				impureResultVerificationsLost.Inc()
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return util.StatusWrap(err, "Failed to verify values of keys of functions that are not pure")
	}
	return nil
}

// errSuperseded is returned by functions performing an evaluation if
// they stopped, because the evaluation was superseded.
var errSuperseded = errors.New("results of the evaluation were superseded by values written by other builds")

// maximumSupersededRestarts is the number of times an evaluation may be
// restarted before evaluateRestartingIfSuperseded() gives up. As
// explained there, restarts terminate without a limit. The limit only
// guards against bugs.
var maximumSupersededRestarts uint32 = 100

// evaluateRestartingIfSuperseded performs an evaluation by calling
// newRecursiveComputer and run, restarting it if it was superseded by
// other builds.
//
// Graphlets and values of keys of functions that are not pure are
// written such that storage keeps the value having the lowest
// timestamp. If storage reports that it kept a value written by another
// build instead of one that this evaluation wrote, the evaluation is
// superseded: other builds obtain the other value, and the cache
// entries derived from it. Continuing the evaluation only yields
// results that other builds won't use. The evaluation is therefore
// stopped, and performed again with a new RecursiveComputer, which
// obtains the values that storage kept. Cache entries that are not
// derived from superseded values are cache hits, and the ones derived
// from the values kept by storage are as well if other builds wrote them
// already. Only keys depending on superseded values are evaluated again.
//
// The run function must perform the evaluation and upload its results.
// It should stop evaluating keys once rc.superseded is closed, while
// still uploading the keys that were evaluated. Before restarting, all
// tags are flushed, so that the restarted evaluation obtains everything
// that was written, and the values that the evaluation obtained or
// wrote are verified, so that the number of values that were superseded
// at once is known. Values that are superseded after an evaluation
// completes don't cause it to be restarted, as no work remains to be
// saved. The evaluation used a single value for every key either way.
//
// Restarting terminates. An evaluation is only superseded by a value
// having a lower timestamp than the value it wrote. A value that is
// written during a restarted evaluation has a higher timestamp than any
// value that was already present, so it cannot supersede one of those.
// Every restart thus replaces values by strictly older ones, and the
// number of values older than the start of a restarted evaluation is
// finite. If maximumSupersededRestarts is exceeded regardless, the
// evaluation fails.
//
// The RecursiveComputer of the last evaluation, the number of restarts
// and the error returned by run are returned.
func evaluateRestartingIfSuperseded[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], error),
	run func(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
) (*RecursiveComputer[TReference, TMetadata], uint32, error) {
	for restarts := uint32(0); ; restarts++ {
		rc, err := newRecursiveComputer()
		if err != nil {
			return nil, restarts, err
		}
		errRun := run(ctx, rc)
		if !rc.isSuperseded() {
			return rc, restarts, errRun
		}
		if err := flushTags(ctx); err != nil {
			return rc, restarts, err
		}
		if err := rc.verifyImpureResults(ctx); err != nil {
			return rc, restarts, err
		}
		if restarts >= maximumSupersededRestarts {
			return rc, restarts, status.Errorf(codes.Internal, "Evaluation was superseded by values written by other builds %d times, which should not happen, as values only supersede ones that are newer", restarts+1)
		}
		supersededEvaluationRestartsTotal.Inc()
	}
}
