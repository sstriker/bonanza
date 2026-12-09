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

func TestRegisteredRepoPlatformHostAccess(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const (
		gitRepository = "@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository"
		httpArchive   = "@@bazel_tools+//tools/build_defs/repo:http.bzl%http_archive"
		httpFile      = "@@bazel_tools+//tools/build_defs/repo:http.bzl%http_file"
	)

	// newBuildSpecificationValue creates the value of
	// BuildSpecification, forbidding host access for the provided
	// repository rules.
	newBuildSpecificationValue := func(identifiers ...string) model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).
				SetRootModuleName("main").
				SetRepoPlatformHostAccessForbiddenRepositoryRuleIdentifiers(protorecord.BuildRepeatedString(identifiers...))
		})
	}
	expectGetBuildSpecificationValue := func(e *MockRegisteredRepoPlatformHostAccessEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{}))
	}
	computeHostAccess := func(e *MockRegisteredRepoPlatformHostAccessEnvironmentForTesting, repositoryRuleIdentifier string) (model_analysis.PatchedRegisteredRepoPlatformHostAccessValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredRepoPlatformHostAccessValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredRepoPlatformHostAccess_KeyView](
				(&model_analysis_pb.RegisteredRepoPlatformHostAccess_KeyBuilder{}).
					SetRepositoryRuleIdentifier(repositoryRuleIdentifier),
			),
			e,
		)
	}
	// requireHostAccess requires that the value states whether host
	// access is forbidden.
	requireHostAccess := func(t *testing.T, forbidden bool, got model_analysis.PatchedRegisteredRepoPlatformHostAccessValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueBuilder{}).SetForbidden(forbidden)
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformHostAccessEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeHostAccess(e, httpArchive)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("NoIdentifiers", func(t *testing.T) {
		// Without --repo_forbid_host_access, all repository
		// rules may access the host.
		e := NewMockRegisteredRepoPlatformHostAccessEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		value, err := computeHostAccess(e, httpArchive)
		require.NoError(t, err)
		requireHostAccess(t, false, value)
	})

	t.Run("Listed", func(t *testing.T) {
		// Identifiers should be found at any position in the
		// list.
		for _, identifier := range []string{gitRepository, httpArchive, httpFile} {
			e := NewMockRegisteredRepoPlatformHostAccessEnvironmentForTesting(ctrl)
			expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue(gitRepository, httpArchive, httpFile))

			value, err := computeHostAccess(e, identifier)
			require.NoError(t, err)
			requireHostAccess(t, true, value)
		}
	})

	t.Run("NotListed", func(t *testing.T) {
		// Identifiers need to match exactly, meaning that
		// entries for other globals in the same file have no
		// effect.
		for _, identifier := range []string{
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%new_git_repository",
			"@@bazel_tools+//tools/build_defs/repo:http.bzl%http_jar",
			"@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule",
		} {
			e := NewMockRegisteredRepoPlatformHostAccessEnvironmentForTesting(ctrl)
			expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue(gitRepository, httpArchive, httpFile))

			value, err := computeHostAccess(e, identifier)
			require.NoError(t, err)
			requireHostAccess(t, false, value)
		}
	})

	t.Run("IndependentOfOtherEntries", func(t *testing.T) {
		// Adding or removing entries for other repository rules
		// should not change the value, so that repos created by
		// a repository rule remain cached when entries of other
		// repository rules change.
		for _, forbidden := range []bool{false, true} {
			var identifiers []string
			if forbidden {
				identifiers = append(identifiers, httpArchive)
			}
			for _, buildSpecificationValue := range []model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{
				newBuildSpecificationValue(identifiers...),
				newBuildSpecificationValue(append([]string{gitRepository}, identifiers...)...),
				newBuildSpecificationValue(append(identifiers, httpFile)...),
				newBuildSpecificationValue(append(append([]string{gitRepository}, identifiers...), httpFile)...),
			} {
				e := NewMockRegisteredRepoPlatformHostAccessEnvironmentForTesting(ctrl)
				expectGetBuildSpecificationValue(e).Return(buildSpecificationValue)

				value, err := computeHostAccess(e, httpArchive)
				require.NoError(t, err)
				requireHostAccess(t, forbidden, value)
			}
		}
	})
}
