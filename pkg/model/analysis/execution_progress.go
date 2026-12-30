package analysis

import (
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/remoteexecution"
)

// newExecutionProgress converts an update on the execution of an action
// to the progress that functions executing actions report.
func newExecutionProgress[TEvent any](update remoteexecution.ExecutionUpdate[TEvent]) *model_analysis_pb.ExecutionProgressBuilder {
	stage := model_analysis_pb.ExecutionProgress_QUEUED
	if update.Stage == remoteexecution.ExecutionStageExecuting {
		stage = model_analysis_pb.ExecutionProgress_EXECUTING
	}
	return (&model_analysis_pb.ExecutionProgressBuilder{}).SetStage(stage)
}
