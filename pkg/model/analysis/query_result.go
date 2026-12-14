package analysis

import (
	"context"
	"log"
	"time"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeQueryResultValue(ctx context.Context, key model_analysis_pb.QueryResult_KeyView, e QueryResultEnvironment[TReference, TMetadata]) (PatchedQueryResultValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)

	canonicalQuery, err := parseRootModuleQuery(e, key.GetQuery())
	if err != nil {
		return PatchedQueryResultValue[TMetadata]{}, err
	}

	queryExpansion := e.GetQueryExpansionValue(newQueryExpansionKey(canonicalQuery, key.GetIncludeImplicitDeps()))
	if !queryExpansion.IsSet() || !gotAnalysisEncoders {
		return PatchedQueryResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	// MEASUREMENT ONLY: when the expansion is available to
	// QueryResult, and when QueryResult completes.
	log.Printf("MEASUREMENT ONLY: QueryResult %#v: expansion available at %d", key.GetQuery(), time.Now().UnixNano())
	targets, err := c.buildQueryTargets(
		ctx,
		e,
		analysisEncoders,
		model_core.Nested(queryExpansion, queryExpansion.Message.GetTargetLabels()),
		key.GetDefinitionDetail(),
	)
	if err != nil {
		return PatchedQueryResultValue[TMetadata]{}, err
	}
	value := (&model_analysis_pb.QueryResult_ValueBuilder{}).SetTargets(btree.BuildAll(targets.Message))
	log.Printf("MEASUREMENT ONLY: QueryResult %#v: done at %d", key.GetQuery(), time.Now().UnixNano())
	return model_core.NewPatchedMessage(value, targets.Patcher), nil
}

// QueryResultEnvironmentForTesting is used to generate mocks for
// testing ComputeQueryResultValue().
type QueryResultEnvironmentForTesting QueryResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
