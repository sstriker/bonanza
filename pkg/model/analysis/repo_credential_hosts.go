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

	canonicalStarlarkIdentifier, err := label.NewCanonicalStarlarkIdentifier(key.GetCanonicalStarlarkIdentifier())
	if err != nil {
		return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid canonical Starlark identifier: %w", err)
	}

	// The entries are provided by the client, so validate them
	// before using them. As they are provided through flags, the
	// list is short. An entry for the canonical Starlark identifier
	// takes precedence over one for just the name. Lists of hosts
	// are not merged.
	hosts := buildSpecification.Message.GetDefaultRepoCredentialHosts()
	if err := validateCredentialHosts(hosts.Values()); err != nil {
		return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid default repo credential hosts: %w", err)
	}
	var identifierHosts, nameHosts *protorecord.RepeatedString
	previousRule := ""
	for i, entry := range buildSpecification.Message.GetRepoCredentialHosts().All() {
		entryHosts := entry.GetHosts()
		var rule string
		switch entry.WhichRule() {
		case model_analysis_pb.RepoCredentialHostsEntry_CanonicalStarlarkIdentifier_case:
			rule = entry.GetCanonicalStarlarkIdentifier()
			if entryIdentifier, err := label.NewCanonicalStarlarkIdentifier(rule); err != nil || entryIdentifier.String() != rule {
				return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("repo credential hosts entry for %#v does not contain a canonical Starlark identifier in normal form", rule)
			}
			if rule == canonicalStarlarkIdentifier.String() {
				identifierHosts = &entryHosts
			}
		case model_analysis_pb.RepoCredentialHostsEntry_Name_case:
			rule = entry.GetName()
			if _, err := label.NewStarlarkIdentifier(rule); err != nil {
				return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("repo credential hosts entry for %#v does not contain a valid name", rule)
			}
			if rule == canonicalStarlarkIdentifier.GetStarlarkIdentifier().String() {
				nameHosts = &entryHosts
			}
		default:
			return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("repo credential hosts entry at index %d has no rule", i)
		}
		if i > 0 && rule <= previousRule {
			return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("repo credential hosts entry for %#v does not sort after the one for %#v", rule, previousRule)
		}
		previousRule = rule
		if err := validateCredentialHosts(entryHosts.Values()); err != nil {
			return PatchedRepoCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid repo credential hosts for %#v: %w", rule, err)
		}
	}
	if identifierHosts != nil {
		hosts = *identifierHosts
	} else if nameHosts != nil {
		hosts = *nameHosts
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
