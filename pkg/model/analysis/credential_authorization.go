package analysis

import (
	"context"
	"errors"

	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ComputeCredentialAuthorizationValue is only called if the client did
// not provide the credential authorization of the build as an
// override. Clients provide it in every build, empty if the build has
// no grant, so that builds with and without a grant override the same
// keys.
func (baseComputer[TReference, TMetadata]) ComputeCredentialAuthorizationValue(ctx context.Context, key model_analysis_pb.CredentialAuthorization_KeyView, e CredentialAuthorizationEnvironment[TReference, TMetadata]) (PatchedCredentialAuthorizationValue[TMetadata], error) {
	return PatchedCredentialAuthorizationValue[TMetadata]{}, errors.New("the client did not provide the credential authorization of the build as an override")
}

// getCredentialAuthorizationOverride returns the statement of which
// hosts the build may obtain credentials for, and its signature, as
// provided by the client as the override of CredentialAuthorization.
// Both are empty if the build has no grant.
func getCredentialAuthorizationOverride[TReference any](referenceFormat object.ReferenceFormat, overrides map[object.LocalReference]model_core.TopLevelMessage[[]byte, TReference]) ([]byte, []byte, error) {
	keyReference, err := model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			model_analysis_pb.CredentialAuthorization_KeyView{}.Type(),
			&model_analysis_pb.CredentialAuthorization_KeyBuilder{},
		)),
		referenceFormat,
	)
	if err != nil {
		return nil, nil, err
	}
	value, ok := overrides[keyReference]
	if !ok {
		return nil, nil, status.Error(codes.InvalidArgument, "The client did not provide the credential authorization of the build as an override")
	}
	view, err := model_core.NewViewUnmarshaler[model_analysis_pb.CredentialAuthorization_ValueView]().Unmarshal(value.Message, value.OutgoingReferences.GetDegree())
	if err != nil {
		return nil, nil, err
	}
	return view.GetAuthorization(), view.GetSignature(), nil
}
