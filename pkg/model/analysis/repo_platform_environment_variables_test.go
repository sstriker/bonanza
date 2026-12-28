package analysis_test

import (
	"crypto/sha256"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformEnvironmentVariables(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	imageHash := sha256.Sum256([]byte("image"))
	manifestHash := sha256.Sum256([]byte("manifest"))

	// newLeaves creates a list of environment variables stored as
	// leaves, provided as alternating names and values.
	newLeaves := func(environment ...string) []*model_command_pb.EnvironmentVariableListBuilder {
		leaves := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environment)/2)
		for i := 0; i < len(environment); i += 2 {
			leaves = append(leaves, (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(environment[i]).
					SetValue(model_command.NewPlainStringTemplate(environment[i+1])).
					Build(),
			))
		}
		return leaves
	}
	// environmentVariableNodes creates the nodes of a list of
	// environment variables, attaching any objects to the patcher.
	type environmentVariableNodes = func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder
	// inLeaves stores environment variables, provided as
	// alternating names and values, as leaves.
	inLeaves := func(environment ...string) environmentVariableNodes {
		return func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			return newLeaves(environment...)
		}
	}
	// inParents stores lists of environment variables, provided as
	// alternating names and values, in separate objects, each being
	// referenced by a parent node.
	inParents := func(environments ...[]string) environmentVariableNodes {
		return func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			parents := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environments))
			for _, environment := range environments {
				parents = append(parents, (&model_command_pb.EnvironmentVariableListBuilder{}).
					SetParent((&model_command_pb.EnvironmentVariableList_ParentBuilder{}).
						SetReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_command_pb.EnvironmentVariableListView]] {
							return (&list_pb.ListBuilder[model_command_pb.EnvironmentVariableListView]{}).SetElements(protorecord.BuildAll[model_command_pb.EnvironmentVariableListView](newLeaves(environment...))).Build()
						})).Build()).
						SetSummary((&model_command_pb.EnvironmentVariableListSummaryBuilder{}).SetFirstName(environment[0]).Build()).Build()))
			}
			return parents
		}
	}
	// newRepoPlatformValue creates the value of RegisteredRepoPlatform
	// for a repo platform, the environment variables provided through
	// --repo_platform_env and --repo_env being stored in
	// environment_variables and default_environment_variables,
	// respectively.
	newRepoPlatformValue := func(hasImage bool, environment, defaultEnvironment environmentVariableNodes) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			repoPlatform := (&model_analysis_pb.RepoPlatformBuilder{}).
				SetOperatingSystem(
					(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
						SetArch("amd64").
						SetName("linux").
						Build(),
				)
			if hasImage {
				repoPlatform.SetContainerImage(testOCIImageReference(imageHash[:]).Build())
			}
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				setTestMessages(
					setTestMessages(
						repoPlatform,
						environment(patcher),
						(*model_analysis_pb.RepoPlatformBuilder).SetEnvironmentVariables,
					),
					defaultEnvironment(patcher),
					(*model_analysis_pb.RepoPlatformBuilder).SetDefaultEnvironmentVariables,
				).Build(),
			)
		})
	}
	newEnvironment := func(repoPlatformValue model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]) *MockRepoPlatformEnvironmentVariablesEnvironmentForTesting {
		e := NewMockRepoPlatformEnvironmentVariablesEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("linux"))).
			Return(repoPlatformValue)
		return e
	}
	// expectImageConfig expects that the configuration of the image
	// is requested, the image index being resolved using the
	// operating system of the repo platform.
	expectImageConfig := func(e *MockRepoPlatformEnvironmentVariablesEnvironmentForTesting, environment environmentVariableNodes) {
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(bct.newActionEncoders(), true)
		e.EXPECT().GetOciImageManifestValue(eqKey((&model_analysis_pb.OciImageManifest_KeyBuilder{}).
			SetImage(testOCIImageReference(imageHash[:]).Build()).
			SetPlatform((&model_analysis_pb.OciPlatformBuilder{}).SetOs("linux").SetArchitecture("amd64").Build()))).
			Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
				return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build())
			}))
		e.EXPECT().GetOciImageConfigValue(eqKey((&model_analysis_pb.OciImageConfig_KeyBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build()))).
			Return(newBuilderView[model_analysis_pb.OciImageConfig_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageConfig_ValueBuilder {
				return setTestMessages(
					(&model_analysis_pb.OciImageConfig_ValueBuilder{}).SetPlatform(
						(&model_analysis_pb.OciPlatformBuilder{}).SetOs("linux").SetArchitecture("amd64").Build(),
					),
					environment(patcher),
					(*model_analysis_pb.OciImageConfig_ValueBuilder).SetEnvironmentVariables,
				)
			}))
	}
	computeEnvironmentVariables := func(e *MockRepoPlatformEnvironmentVariablesEnvironmentForTesting) (model_analysis.PatchedRepoPlatformEnvironmentVariablesValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRepoPlatformEnvironmentVariablesValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformEnvironmentVariables_KeyView](
				(&model_analysis_pb.RepoPlatformEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName("linux"),
			),
			e,
		)
	}
	// requireEnvironmentVariables requires that the value contains
	// the provided environment variables, provided as alternating
	// names and values.
	requireEnvironmentVariables := func(t *testing.T, got model_analysis.PatchedRepoPlatformEnvironmentVariablesValue[model_core.CreatedObjectTree], environment ...string) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformEnvironmentVariables_ValueBuilder {
			return setTestMessages(
				&model_analysis_pb.RepoPlatformEnvironmentVariables_ValueBuilder{},
				newLeaves(environment...),
				(*model_analysis_pb.RepoPlatformEnvironmentVariables_ValueBuilder).SetEnvironmentVariables,
			)
		}, got)
	}

	t.Run("MissingRepoPlatform", func(t *testing.T) {
		e := newEnvironment(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeEnvironmentVariables(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("WithoutImage", func(t *testing.T) {
		// The environment variables of the repo platform should
		// be returned as is, without requesting anything else.
		e := newEnvironment(newRepoPlatformValue(false, inLeaves("HOME", "/root", "PATH", "/usr/bin:/bin"), inLeaves()))

		value, err := computeEnvironmentVariables(e)
		require.NoError(t, err)
		requireEnvironmentVariables(t, value, "HOME", "/root", "PATH", "/usr/bin:/bin")
	})

	t.Run("MissingImageConfig", func(t *testing.T) {
		e := newEnvironment(newRepoPlatformValue(true, inLeaves("PATH", "/platform/bin"), inLeaves()))
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(bct.newActionEncoders(), true)
		e.EXPECT().GetOciImageManifestValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.OciImageManifest_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeEnvironmentVariables(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Merged", func(t *testing.T) {
		// The environment variables provided through
		// --repo_platform_env, the ones of the image and the
		// ones provided through --repo_env should be merged,
		// sorted by name, in decreasing order of precedence.
		// The client only stores the variables of --repo_env
		// that --repo_platform_env doesn't override.
		e := newEnvironment(newRepoPlatformValue(
			true,
			inLeaves(
				"BAR", "platform",
				"LANG", "C.UTF-8",
				"PATH", "/platform/bin",
				"ZZZ", "platform",
			),
			inLeaves(
				"CCC", "repo_env",
				"HOME", "/repo_env/home",
				"SSL_CERT_FILE", "/repo_env/ca.crt",
				"ZZY", "repo_env",
			),
		))
		expectImageConfig(e, inLeaves(
			"AAA", "image",
			"HOME", "/root",
			"LANG", "C",
			"PATH", "/usr/bin:/bin",
			"SSL_CERT_FILE", "/etc/ssl/certs/ca-certificates.crt",
		))

		value, err := computeEnvironmentVariables(e)
		require.NoError(t, err)
		requireEnvironmentVariables(
			t,
			value,
			"AAA", "image",
			"BAR", "platform",
			"CCC", "repo_env",
			"HOME", "/root",
			"LANG", "C.UTF-8",
			"PATH", "/platform/bin",
			"SSL_CERT_FILE", "/etc/ssl/certs/ca-certificates.crt",
			"ZZY", "repo_env",
			"ZZZ", "platform",
		)
	})

	t.Run("OnlyImage", func(t *testing.T) {
		e := newEnvironment(newRepoPlatformValue(true, inLeaves(), inLeaves()))
		expectImageConfig(e, inLeaves("HOME", "/root", "PATH", "/usr/bin:/bin"))

		value, err := computeEnvironmentVariables(e)
		require.NoError(t, err)
		requireEnvironmentVariables(t, value, "HOME", "/root", "PATH", "/usr/bin:/bin")
	})

	t.Run("OnlyFlags", func(t *testing.T) {
		e := newEnvironment(newRepoPlatformValue(true, inLeaves("HOME", "/root"), inLeaves("PATH", "/usr/bin:/bin")))
		expectImageConfig(e, inLeaves())

		value, err := computeEnvironmentVariables(e)
		require.NoError(t, err)
		requireEnvironmentVariables(t, value, "HOME", "/root", "PATH", "/usr/bin:/bin")
	})

	t.Run("InOtherObjects", func(t *testing.T) {
		// Lists of environment variables that are too large to
		// store in a single object are stored as B-trees. These
		// should be merged one leaf at a time, regardless of the
		// objects in which the leaves are stored.
		e := newEnvironment(newRepoPlatformValue(
			true,
			inParents(
				[]string{"BAR", "platform", "LANG", "C.UTF-8"},
				[]string{"PATH", "/platform/bin", "ZZZ", "platform"},
			),
			inParents(
				[]string{"CCC", "repo_env", "HOME", "/repo_env/home"},
				[]string{"ZZY", "repo_env"},
			),
		))
		expectImageConfig(e, inParents(
			[]string{"AAA", "image", "HOME", "/root"},
			[]string{"LANG", "C", "PATH", "/usr/bin:/bin", "TMPDIR", "/tmp"},
		))

		value, err := computeEnvironmentVariables(e)
		require.NoError(t, err)
		requireEnvironmentVariables(
			t,
			value,
			"AAA", "image",
			"BAR", "platform",
			"CCC", "repo_env",
			"HOME", "/root",
			"LANG", "C.UTF-8",
			"PATH", "/platform/bin",
			"TMPDIR", "/tmp",
			"ZZY", "repo_env",
			"ZZZ", "platform",
		)
	})
}
