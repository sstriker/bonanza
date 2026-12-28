package analysis

import (
	"context"
	"fmt"

	"bonanza.build/pkg/credentials"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeCredentialHostAccessValue(ctx context.Context, key model_analysis_pb.CredentialHostAccess_KeyView, e CredentialHostAccessEnvironment[TReference, TMetadata]) (PatchedCredentialHostAccessValue[TMetadata], error) {
	credentialAuthorization := e.GetCredentialAuthorizationValue(&model_analysis_pb.CredentialAuthorization_KeyBuilder{})
	if !credentialAuthorization.IsSet() {
		return PatchedCredentialHostAccessValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	host := key.GetHost()
	if canonicalHost, ok := credentials.CanonicalHost(host); !ok || canonicalHost != host {
		return PatchedCredentialHostAccessValue[TMetadata]{}, fmt.Errorf("host %#v is not a lower case ASCII host name", host)
	}

	// The statement was validated when the build started.
	message, err := credentials.ParseAuthorization(credentialAuthorization.Message.GetAuthorization())
	if err != nil {
		return PatchedCredentialHostAccessValue[TMetadata]{}, err
	}
	authorized := credentials.AuthorizationListsHost(message, host)
	if authorized {
		if err := c.buildAuthorization.Err(); err != nil {
			return PatchedCredentialHostAccessValue[TMetadata]{}, err
		}
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.CredentialHostAccess_ValueBuilder{}).SetAuthorized(authorized),
	), nil
}
