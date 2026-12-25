package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformExecPkixPublicKeyValue(ctx context.Context, key model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyView, e RepoPlatformExecPkixPublicKeyEnvironment[TReference, TMetadata]) (PatchedRepoPlatformExecPkixPublicKeyValue[TMetadata], error) {
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !repoPlatform.IsSet() {
		return PatchedRepoPlatformExecPkixPublicKeyValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}).
			SetExecPkixPublicKey(repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()),
	), nil
}

// getRepoPlatformExecPKIXPublicKey returns the PKIX public key of the
// workers of a repo platform, which is needed to run commands on them.
// If the repo platform has no workers, nil is returned. The boolean
// result is false if the public key is not available yet.
func getRepoPlatformExecPKIXPublicKey[TReference any](e RepoPlatformExecPkixPublicKeyValueGetter[TReference], repoPlatformName string) ([]byte, bool) {
	v := e.GetRepoPlatformExecPkixPublicKeyValue((&model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder{}).SetRepoPlatformName(repoPlatformName))
	if !v.IsSet() {
		return nil, false
	}
	if execPKIXPublicKey := v.Message.GetExecPkixPublicKey(); len(execPKIXPublicKey) > 0 {
		return execPKIXPublicKey, true
	}
	return nil, true
}

// RepoPlatformExecPkixPublicKeyEnvironmentForTesting is used to
// generate mocks for testing ComputeRepoPlatformExecPkixPublicKeyValue().
type RepoPlatformExecPkixPublicKeyEnvironmentForTesting RepoPlatformExecPkixPublicKeyEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
