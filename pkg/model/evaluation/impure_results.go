package evaluation

import (
	"bytes"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	impureResultsPrometheusMetrics sync.Once

	impureResultsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "impure_results_total",
			Help:      "Number of values of keys of functions that are not pure that were written to the cache, partitioned by whether storage kept a value having the same reference, a different value that another build wrote first, or a cache entry of a different kind, or rejected the value.",
		},
		[]string{"outcome"},
	)
	impureResultsSameReference      = impureResultsTotal.WithLabelValues("same_reference")
	impureResultsDifferentReference = impureResultsTotal.WithLabelValues("different_reference")
	impureResultsDifferentKind      = impureResultsTotal.WithLabelValues("different_kind")
	impureResultsRejected           = impureResultsTotal.WithLabelValues("rejected")
)

func registerImpureResultsMetrics() {
	impureResultsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(impureResultsTotal)
	})
}

// impureValueConfirmation indicates whether the value of a key of a
// function that is not pure that is used by an evaluation is the one
// that storage kept.
type impureValueConfirmation uint8

const (
	// The value was computed by this evaluation, and storage has not
	// yet reported which value it kept.
	impureValuePending impureValueConfirmation = iota
	// The value was obtained from the cache, or storage reported that
	// it kept it.
	impureValueConfirmed
	// Storage kept another value or rejected the value, or the value
	// was not written.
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

	// Keys whose uploads are held until the value leaves the pending
	// state.
	heldUploads []*KeyState[TReference, TMetadata]
}

// confirmImpureValue is called when the value of a key of a function
// that is not pure is obtained from the cache. As storage only keeps the
// first value written, it is the one that other builds obtain as well.
func (rc *RecursiveComputer[TReference, TMetadata]) confirmImpureValue(ks *KeyState[TReference, TMetadata], reference TReference) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks.impureState.ownResult = reference
	rc.resolveImpureValueLocked(ks, impureValueConfirmed)
}

// writingImpureValue is called right before the value of a key of a
// function that is not pure is written to storage.
func (rc *RecursiveComputer[TReference, TMetadata]) writingImpureValue(ks *KeyState[TReference, TMetadata], reference TReference) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks.impureState.ownResult = reference
	ks.impureState.written = true
}

// receiveImpureResult is called when storage has processed a write of
// the value of a key of a function that is not pure. If storage kept a
// value that another build wrote first, subsequent builds obtain that
// one, while this evaluation continues to use its own.
//
// Storage may also keep a list of missing dependencies that was written
// by an evaluation having a different set of dependencies, as described
// at uploadLookupResultChain(). Such entries don't provide another
// value for the key.
//
// This function may be called before or after ProcessNextUploadableKey()
// has finished uploading the key.
func (rc *RecursiveComputer[TReference, TMetadata]) receiveImpureResult(ks *KeyState[TReference, TMetadata], kept TReference, keptIsResult bool, err error) {
	confirmation := impureValueUnconfirmed
	if err != nil {
		impureResultsRejected.Inc()
	} else if !keptIsResult {
		impureResultsDifferentKind.Inc()
	} else {
		rc.lock.RLock()
		own := ks.impureState.ownResult
		rc.lock.RUnlock()
		if bytes.Equal(own.GetRawReference(), kept.GetRawReference()) {
			impureResultsSameReference.Inc()
			confirmation = impureValueConfirmed
		} else {
			impureResultsDifferentReference.Inc()
		}
	}

	rc.lock.Lock()
	defer rc.lock.Unlock()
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
// not pure leave the pending state. Uploads that were held are resumed.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveImpureValueLocked(ks *KeyState[TReference, TMetadata], confirmation impureValueConfirmation) {
	is := ks.impureState
	if is.confirmation != impureValuePending {
		return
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
