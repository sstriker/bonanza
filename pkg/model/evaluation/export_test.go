package evaluation

import (
	"crypto/sha256"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// GraphletDependenciesHashForTesting returns the dependencies hash
// under which the graphlet of a key is stored if all of its variable
// dependencies are part of the initial lookup result. It may only be
// called after the key has been evaluated, and before its results are
// uploaded.
func GraphletDependenciesHashForTesting(rc *RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], keyReference object.LocalReference) ([sha256.Size]byte, bool) {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	ks, ok := rc.keys[keyReference]
	if !ok {
		return [sha256.Size]byte{}, false
	}
	dependencies := ks.valueState.getHoistedDependencies()
	if len(dependencies) == 0 {
		return [sha256.Size]byte{}, false
	}
	return computeDependenciesHash(dependencies), true
}

// SetCheckInvariantsForTesting enables checks of the invariants of
// publication order and settlement, causing violations to panic.
func SetCheckInvariantsForTesting(enabled bool) {
	checkInvariants = enabled
}

// GetMetricsForTesting returns the current values of the counters
// that are maintained by RecursiveComputer, keyed by a label that
// identifies them.
func GetMetricsForTesting() map[string]float64 {
	return map[string]float64{
		"result_updates_stored":                   testutil.ToFloat64(resultTagUpdatesStored),
		"result_updates_kept_same_reference":      testutil.ToFloat64(resultTagUpdatesKeptSameReference),
		"result_updates_kept_different_reference": testutil.ToFloat64(resultTagUpdatesKeptDifferentReference),
		"result_updates_not_reported":             testutil.ToFloat64(resultTagUpdatesNotReported),
		"result_updates_replaced":                 testutil.ToFloat64(resultTagUpdatesReplaced),
		"adoptions_evaluation_cache":              testutil.ToFloat64(evaluationAdoptionsEvaluationCache),
		"restarted_keys":                          testutil.ToFloat64(evaluationRestartedKeysTotal),
		"restart_aborts_adopted_twice":            testutil.ToFloat64(evaluationRestartAbortsAdoptedTwice),
		"restart_aborts_restart_limit":            testutil.ToFloat64(evaluationRestartAbortsRestartLimit),
	}
}

// SetCoverDeepEntriesOfUnitsForTesting controls whether deep entries
// refer to the deep entries of units below them. Tests disable it as a
// negative control of lease coverage. The previous value is returned.
func SetCoverDeepEntriesOfUnitsForTesting(cover bool) bool {
	previous := coverDeepEntriesOfUnits
	coverDeepEntriesOfUnits = cover
	return previous
}
