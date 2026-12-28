package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoCredentialHosts(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const gitRepository = "@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository"

	type entry struct {
		rule  string
		hosts []string
	}
	newBuildSpecificationValue := func(defaultHosts []string, entries []entry) model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			built := make([]protorecord.Built[model_analysis_pb.BuildSpecification_Value_RepoCredentialHosts_EntryView], 0, len(entries))
			for _, e := range entries {
				built = append(built, (&model_analysis_pb.BuildSpecification_Value_RepoCredentialHosts_EntryBuilder{}).
					SetRule(e.rule).
					SetHosts(protorecord.BuildRepeatedString(e.hosts...)).
					Build())
			}
			return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoCredentialHosts(
				(&model_analysis_pb.BuildSpecification_Value_RepoCredentialHostsBuilder{}).
					SetDefaultHosts(protorecord.BuildRepeatedString(defaultHosts...)).
					SetEntries(protorecord.BuildRepeatedMessage(built...)).
					Build(),
			)
		})
	}
	compute := func(buildSpecification model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree], identifier string) (model_analysis.PatchedRepoCredentialHostsValue[model_core.CreatedObjectTree], error) {
		e := NewMockRepoCredentialHostsEnvironmentForTesting(ctrl)
		e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{})).Return(buildSpecification)
		return bct.computer.ComputeRepoCredentialHostsValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoCredentialHosts_KeyView](
				(&model_analysis_pb.RepoCredentialHosts_KeyBuilder{}).SetCanonicalStarlarkIdentifier(identifier),
			),
			e,
		)
	}
	requireHosts := func(t *testing.T, want []string, got model_analysis.PatchedRepoCredentialHostsValue[model_core.CreatedObjectTree], err error) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoCredentialHosts_ValueBuilder {
			return (&model_analysis_pb.RepoCredentialHosts_ValueBuilder{}).SetHosts(protorecord.BuildRepeatedString(want...))
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		_, err := compute(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{}, gitRepository)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("NoHosts", func(t *testing.T) {
		// Without any configuration, commands may not obtain
		// credentials for any host.
		value, err := compute(newBuildSpecificationValue(nil, nil), gitRepository)
		requireHosts(t, nil, value, err)
	})

	t.Run("Default", func(t *testing.T) {
		value, err := compute(newBuildSpecificationValue([]string{"github.com"}, []entry{
			{rule: "http_archive", hosts: []string{"pkg.example.org"}},
		}), gitRepository)
		requireHosts(t, []string{"github.com"}, value, err)
	})

	t.Run("Name", func(t *testing.T) {
		// An entry for the name takes precedence over the
		// default. Lists are not merged.
		value, err := compute(newBuildSpecificationValue([]string{"github.com"}, []entry{
			{rule: "git_repository", hosts: []string{"git.example.org"}},
		}), gitRepository)
		requireHosts(t, []string{"git.example.org"}, value, err)
	})

	t.Run("Identifier", func(t *testing.T) {
		// An entry for the identifier takes precedence over one
		// for the name. An empty list gives the rule no hosts.
		value, err := compute(newBuildSpecificationValue([]string{"github.com"}, []entry{
			{rule: gitRepository},
			{rule: "git_repository", hosts: []string{"git.example.org"}},
		}), gitRepository)
		requireHosts(t, nil, value, err)
	})

	t.Run("IdentifierInOtherRepo", func(t *testing.T) {
		// Entries for an identifier don't apply to rules having
		// the same name that are declared by other modules, so
		// that these can't claim the hosts.
		value, err := compute(newBuildSpecificationValue(nil, []entry{
			{rule: gitRepository, hosts: []string{"git.example.org"}},
		}), "@@evil+//tools/build_defs/repo:git.bzl%git_repository")
		requireHosts(t, nil, value, err)
	})

	t.Run("InvalidIdentifier", func(t *testing.T) {
		_, err := compute(newBuildSpecificationValue(nil, nil), "git_repository")
		require.ErrorContains(t, err, "invalid canonical Starlark identifier")
	})
}
