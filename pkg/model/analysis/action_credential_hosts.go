package analysis

import (
	"context"
	"fmt"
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

	// The entries are provided by the client, so validate them
	// before build actions look them up.
	previousMnemonic := ""
	for i, entry := range buildSpecification.Message.GetActionCredentialHosts().All() {
		mnemonic := entry.GetMnemonic()
		if mnemonic == "" {
			return PatchedActionCredentialHostsValue[TMetadata]{}, fmt.Errorf("action credential hosts entry at index %d has no mnemonic", i)
		}
		if i > 0 && mnemonic <= previousMnemonic {
			return PatchedActionCredentialHostsValue[TMetadata]{}, fmt.Errorf("action credential hosts entry for %#v does not sort after the one for %#v", mnemonic, previousMnemonic)
		}
		previousMnemonic = mnemonic
		if err := validateCredentialHosts(entry.GetHosts().Values()); err != nil {
			return PatchedActionCredentialHostsValue[TMetadata]{}, fmt.Errorf("invalid action credential hosts for %#v: %w", mnemonic, err)
		}
	}
	entries := model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetActionCredentialHosts()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.ActionCredentialHosts_ValueBuilder{}).SetEntries(entries.Message),
		entries.Patcher,
	), nil
}

// getActionCredentialHosts returns the names of the hosts for which
// the commands of build actions having a given mnemonic may obtain
// credentials.
func getActionCredentialHosts(entries protorecord.RepeatedMessage[model_analysis_pb.ActionCredentialHostsEntryView], mnemonic string) []string {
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
