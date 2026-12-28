package analysis

import (
	"context"
	"fmt"
	"iter"
	"strings"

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
	if host != strings.ToLower(host) {
		return PatchedCredentialHostAccessValue[TMetadata]{}, fmt.Errorf("host %#v is not in lower case", host)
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

// getCredentialHostAccess determines for which of a set of hosts the
// build may obtain credentials, returning these hosts. Whoever calls
// this depends on the access of the build to each of the hosts, so
// that results are only reused by builds having the same access. False
// is returned if the access to any of the hosts is not known yet.
//
// The grant of the build is only returned if the build may obtain
// credentials for at least one of the hosts, as fetchers and workers
// only need it then. Access to a host implies that the build carries
// a grant, as the statement and the grant are paired when the build
// starts.
func (c *baseComputer[TReference, TMetadata]) getCredentialHostAccess(e CredentialHostAccessValueGetter[TReference], hosts iter.Seq[string]) ([]byte, []string, bool) {
	gotAllAccess := true
	var authorizedHosts []string
	for host := range hosts {
		credentialHostAccess := e.GetCredentialHostAccessValue((&model_analysis_pb.CredentialHostAccess_KeyBuilder{}).SetHost(host))
		if !credentialHostAccess.IsSet() {
			gotAllAccess = false
		} else if credentialHostAccess.Message.GetAuthorized() {
			authorizedHosts = append(authorizedHosts, host)
		}
	}
	if !gotAllAccess || len(authorizedHosts) == 0 {
		return nil, authorizedHosts, gotAllAccess
	}
	return c.credentialGrant, authorizedHosts, true
}
