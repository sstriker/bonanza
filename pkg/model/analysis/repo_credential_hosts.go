package analysis

import (
	"context"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRepoCredentialHostsValue(ctx context.Context, key model_analysis_pb.RepoCredentialHosts_KeyView, e RepoCredentialHostsEnvironment[TReference, TMetadata]) (PatchedRepoCredentialHostsValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRepoCredentialHostsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	identifier, err := label.NewCanonicalStarlarkIdentifier(key.GetIdentifier())
	if err != nil {
		return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid identifier: %w", err)
	}

	// Entries are matched in the same way as those of
	// --repo_strategy. Lists of hosts are not merged.
	repoCredentialHosts := buildSpecification.Message.GetRepoCredentialHosts()
	hosts := repoCredentialHosts.GetDefaultHosts()
	entries := repoCredentialHosts.GetEntries()
	if index, ok := findRepoRuleEntry(identifier, entries.Len(), func(i int) string { return entries.At(i).GetRule() }); ok {
		hosts = entries.At(index).GetHosts()
	}

	// Only return the hosts of this module extension or repository
	// rule, so that changes to the entries of others don't cause
	// this value to change.
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoCredentialHosts_ValueBuilder{}).
			SetHosts(protorecord.BuildRepeatedString(hosts.ToSlice()...)),
	), nil
}

// RepoCredentialHostsEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoCredentialHostsValue().
type RepoCredentialHostsEnvironmentForTesting RepoCredentialHostsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
