package evaluation

import (
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// GetCacheGranularitiesForTesting exposes getCacheGranularities() to
// tests.
var GetCacheGranularitiesForTesting = getCacheGranularities

// WaitForOutcomeComparisonsForTesting waits for all comparisons of
// outcomes that a RecursiveComputer performs in the background.
func WaitForOutcomeComparisonsForTesting[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata]) {
	rc.outcomeComparisons.Wait()
}
