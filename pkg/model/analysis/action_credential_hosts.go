package analysis

import (
	"context"
	"sort"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeActionCredentialHostsValue(ctx context.Context, key model_analysis_pb.ActionCredentialHosts_KeyView, e ActionCredentialHostsEnvironment[TReference, TMetadata]) (PatchedActionCredentialHostsValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedActionCredentialHostsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.ActionCredentialHosts_ValueBuilder{}).
			SetActionCredentialHosts(protorecord.NewEmbedded(buildSpecification.Message.GetActionCredentialHosts(), noReferences)),
	), nil
}

// getActionCredentialHosts returns the names of the hosts for which
// the commands of build actions having a given mnemonic may obtain
// credentials.
func getActionCredentialHosts(actionCredentialHosts model_analysis_pb.BuildSpecification_Value_ActionCredentialHostsView, mnemonic string) []string {
	entries := actionCredentialHosts.GetEntries()
	if index, ok := sort.Find(
		entries.Len(),
		func(i int) int { return strings.Compare(mnemonic, entries.At(i).GetMnemonic()) },
	); ok {
		return entries.At(index).GetHosts().ToSlice()
	}
	return nil
}

// ActionCredentialHostsEnvironmentForTesting is used to generate mocks
// for testing ComputeActionCredentialHostsValue().
type ActionCredentialHostsEnvironmentForTesting ActionCredentialHostsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
