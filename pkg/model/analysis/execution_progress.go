package analysis

import (
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/remoteexecution"
)

// newExecutionProgress converts an update on the execution of an action
// to the progress that functions executing actions report. The number of
// retries is increased if the update reports that the action is going to
// be retried.
func newExecutionProgress[TEvent any](update remoteexecution.ExecutionUpdate[TEvent], retriesCount *uint32) *model_analysis_pb.ExecutionProgressBuilder {
	stage := model_analysis_pb.ExecutionProgress_QUEUED
	if update.Stage == remoteexecution.ExecutionStageExecuting {
		stage = model_analysis_pb.ExecutionProgress_EXECUTING
	}
	if update.SchedulerErr != nil {
		*retriesCount++
	}
	return (&model_analysis_pb.ExecutionProgressBuilder{}).
		SetStage(stage).
		SetRetriesCount(*retriesCount)
}
