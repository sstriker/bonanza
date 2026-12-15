package analysis

import (
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"
)

// ClassifyValue determines whether the value of an evaluation key
// records a success or a failure. Results of executing actions are
// failures if their exit code is non-zero. Values of other keys are
// neither.
//
// Successes are preferred over failures that are stored in the cache by
// other builds, as failures may not be reproducible. Only keys for
// which builds that disagree race for the same cache entry need to be
// classified. For actions, this is RawActionResult: its cache entries
// only depend on the action, while those of ActionResult depend on the
// value of RawActionResult, meaning that builds that observed
// different exit codes never race for them. Other key types whose
// values record a success or a failure (e.g., results of tests) can be
// supported by adding them to this function.
func ClassifyValue[TReference object.BasicReference](keyTypeName string, value model_core.TopLevelMessage[[]byte, TReference]) (evaluation.ValueClass, error) {
	switch keyTypeName {
	case keyMessageNameRawActionResult:
		rawActionResult, err := model_core.NewViewUnmarshaler[model_analysis_pb.RawActionResult_ValueView]().Unmarshal(value.Message, value.OutgoingReferences.GetDegree())
		if err != nil {
			return evaluation.ValueClassUnknown, err
		}
		if rawActionResult.GetExitCode() != 0 {
			return evaluation.ValueClassFailure, nil
		}
		return evaluation.ValueClassSuccess, nil
	default:
		return evaluation.ValueClassUnknown, nil
	}
}
