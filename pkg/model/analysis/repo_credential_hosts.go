package analysis

import (
	"context"
	"fmt"
	"sort"
	"strings"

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

	canonicalStarlarkIdentifier, err := label.NewCanonicalStarlarkIdentifier(key.GetCanonicalStarlarkIdentifier())
	if err != nil {
		return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid canonical Starlark identifier: %w", err)
	}

	// An entry for the canonical Starlark identifier takes precedence
	// over one for just the name. Lists of hosts are not merged.
	repoCredentialHosts := buildSpecification.Message.GetRepoCredentialHosts()
	hosts := repoCredentialHosts.GetDefaultHosts()
	entries := repoCredentialHosts.GetEntries()
	for _, rule := range []string{
		canonicalStarlarkIdentifier.String(),
		canonicalStarlarkIdentifier.GetStarlarkIdentifier().String(),
	} {
		if index, ok := sort.Find(
			entries.Len(),
			func(i int) int { return strings.Compare(rule, entries.At(i).GetRule()) },
		); ok {
			hosts = entries.At(index).GetHosts()
			break
		}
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
