package evaluation

import (
	"context"
	"crypto/sha256"
	"errors"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"

	dto "github.com/prometheus/client_model/go"
)

// EvaluateRestartingIfSupersededForTesting exposes
// evaluateRestartingIfSuperseded() to tests.
func EvaluateRestartingIfSupersededForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], error),
	run func(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
) (*RecursiveComputer[TReference, TMetadata], uint32, error) {
	return evaluateRestartingIfSuperseded(ctx, newRecursiveComputer, run, flushTags)
}

// SupersededForTesting returns a channel that is closed when an
// evaluation is superseded, and the error that functions performing an
// evaluation return when they stop because of that.
func SupersededForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) (<-chan struct{}, error) {
	return rc.superseded, errSuperseded
}

// ImpureResultVerificationsForTesting returns the number of values of
// keys of functions that are not pure that were verified before
// restarting superseded evaluations, having a given outcome.
func ImpureResultVerificationsForTesting(outcome string) float64 {
	return sumCounterVecForTesting(impureResultVerificationsTotal, "outcome", outcome)
}

// SetMaximumSupersededRestartsForTesting sets the number of times an
// evaluation may be restarted. The previous value is returned.
func SetMaximumSupersededRestartsForTesting(restarts uint32) uint32 {
	previous := maximumSupersededRestarts
	maximumSupersededRestarts = restarts
	return previous
}

// SetCoverDeepEntriesForTesting controls whether deep entries refer to
// the deep entries of keys below them. Tests disable it to show what
// happens without it. The previous value is returned.
func SetCoverDeepEntriesForTesting(cover bool) bool {
	previous := coverDeepEntries
	coverDeepEntries = cover
	return previous
}

// SetDeepEntryUploadHooksForTesting sets functions that are called
// after the deep entries of a key are written, before keys above it can
// observe that, and when a walk of a cut needs to wait for a key below
// to be uploaded. Passing nil removes them.
func SetDeepEntryUploadHooksForTesting(beforeUploaded, cutPending func(keyReference object.LocalReference)) {
	beforeDeepEntriesUploadedHook = beforeUploaded
	cutPendingHook = cutPending
}

// DeepEntryLookupsForTesting returns the number of lookups of deep
// entries with a given outcome, summed over all tiers and stop sets.
func DeepEntryLookupsForTesting(outcome string) float64 {
	return sumCounterVecForTesting(deepEntryLookupsTotal, "outcome", outcome)
}

// DeepEntryWritesForTesting returns the value of the counter of deep
// entry writes of a given kind, summed over all tiers and stop sets.
func DeepEntryWritesForTesting(kind string) float64 {
	return sumCounterVecForTesting(deepEntryWritesTotal, "kind", kind)
}

func sumCounterVecForTesting(counterVec *prometheus.CounterVec, labelName, labelValue string) float64 {
	metrics := make(chan prometheus.Metric)
	go func() {
		counterVec.Collect(metrics)
		close(metrics)
	}()
	total := 0.0
	for metric := range metrics {
		var m dto.Metric
		if err := metric.Write(&m); err != nil {
			panic(err)
		}
		for _, label := range m.GetLabel() {
			if label.GetName() == labelName && label.GetValue() == labelValue {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// DependenciesHashRecordReferencesForTesting returns the references of
// the DependenciesHashRecord messages of all keys that have been
// evaluated successfully and are variable, indexed by key reference.
// As these references are computed over the keys and values, tests can
// use them to compare values across builds.
func DependenciesHashRecordReferencesForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) map[object.LocalReference]object.LocalReference {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	references := map[object.LocalReference]object.LocalReference{}
	for keyReference, ks := range rc.keys {
		if vs := ks.valueState; vs.isEvaluated() && vs.getError() == nil && !vs.isOverridden() && vs.isVariableDependency() {
			references[keyReference] = vs.getDependenciesHashRecordReference()
		}
	}
	return references
}

// InitialLookupTagKeyHashForTesting returns the key of the tag of the
// initial lookup result of a key that has been requested.
func InitialLookupTagKeyHashForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], keyReference object.LocalReference) ([sha256.Size]byte, error) {
	rc.lock.RLock()
	ks, ok := rc.keys[keyReference]
	rc.lock.RUnlock()
	if !ok {
		return [sha256.Size]byte{}, errors.New("key has not been requested")
	}
	tagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return tagKeyHash.Value, nil
}
