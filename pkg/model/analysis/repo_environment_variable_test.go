package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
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

func TestRepoEnvironmentVariable(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironmentVariable := func(name, value string) *model_command_pb.EnvironmentVariableBuilder {
		return (&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value))
	}
	newEnvironmentVariablesLeaf := func(environmentVariable *model_command_pb.EnvironmentVariableBuilder) *model_command_pb.EnvironmentVariableListBuilder {
		return (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(environmentVariable.Build())
	}
	// newEnvironmentVariablesParent creates a parent node in a list
	// of environment variables, whose children are stored in a
	// separate object.
	newEnvironmentVariablesParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], environmentVariables ...*model_command_pb.EnvironmentVariableBuilder) *model_command_pb.EnvironmentVariableListBuilder {
		children := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environmentVariables))
		for _, environmentVariable := range environmentVariables {
			children = append(children, newEnvironmentVariablesLeaf(environmentVariable))
		}
		return (&model_command_pb.EnvironmentVariableListBuilder{}).
			SetParent((&model_command_pb.EnvironmentVariableList_ParentBuilder{}).
				SetReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_command_pb.EnvironmentVariableListView]] {
					return (&list_pb.ListBuilder[model_command_pb.EnvironmentVariableListView]{}).SetElements(protorecord.BuildAll[model_command_pb.EnvironmentVariableListView](children)).Build()
				})).Build()).
				SetSummary((&model_command_pb.EnvironmentVariableListSummaryBuilder{}).SetFirstName(environmentVariables[0].GetName()).Build()).Build())
	}
	// newRepoPlatformValue creates the value of RegisteredRepoPlatform
	// for a repo platform having the provided public key and
	// environment variables.
	newRepoPlatformValue := func(execPKIXPublicKey string, environmentVariables func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				setTestMessages(
					(&model_analysis_pb.RepoPlatformBuilder{}).
						SetExecPkixPublicKey([]byte(execPKIXPublicKey)).
						SetOperatingSystem(
							(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
								SetArch("amd64").
								SetName("linux").
								Build(),
						),
					environmentVariables(patcher),
					(*model_analysis_pb.RepoPlatformBuilder).SetEnvironmentVariables,
				).Build(),
			)
		})
	}
	// newLeaves can be provided to newRepoPlatformValue() to create a
	// repo platform whose environment variables are all stored in
	// the RegisteredRepoPlatform value itself.
	newLeaves := func(environmentVariables ...*model_command_pb.EnvironmentVariableBuilder) func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
		return func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			nodes := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environmentVariables))
			for _, environmentVariable := range environmentVariables {
				nodes = append(nodes, newEnvironmentVariablesLeaf(environmentVariable))
			}
			return nodes
		}
	}
	expectGetActionEncodersObject := func(e *MockRepoEnvironmentVariableEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{}))
	}
	expectGetRegisteredRepoPlatformValue := func(e *MockRepoEnvironmentVariableEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("macos")))
	}
	computeEnvironmentVariable := func(e *MockRepoEnvironmentVariableEnvironmentForTesting, name string) (model_analysis.PatchedRepoEnvironmentVariableValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRepoEnvironmentVariableValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoEnvironmentVariable_KeyView](
				(&model_analysis_pb.RepoEnvironmentVariable_KeyBuilder{}).
					SetEnvironmentVariableName(name).
					SetRepoPlatformName("macos"),
			),
			e,
		)
	}
	newStringTemplate := func(value string) *model_command_pb.StringTemplateBuilder {
		return (&model_command_pb.StringTemplateBuilder{}).SetPrefix(value)
	}
	// requireEnvironmentVariable requires that the environment
	// variable has the provided value, or is not set if nil.
	requireEnvironmentVariable := func(t *testing.T, want *model_command_pb.StringTemplateBuilder, got model_analysis.PatchedRepoEnvironmentVariableValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
			return (&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).SetValue(want.Build())
		}, got)
	}

	t.Run("MissingActionEncoders", func(t *testing.T) {
		// All dependencies should be requested before
		// returning, so that they can be computed in parallel.
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(nil, false)
		expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", newLeaves(newEnvironmentVariable("HOME", "/root"))))

		_, err := computeEnvironmentVariable(e, "HOME")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("MissingRepoPlatform", func(t *testing.T) {
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRegisteredRepoPlatformValue(e).Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeEnvironmentVariable(e, "HOME")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Found", func(t *testing.T) {
		// The value of the environment variable should be
		// returned as stored in the repo platform, without
		// expanding the directives contained in it.
		newJavaHome := func() *model_command_pb.StringTemplateBuilder {
			return (&model_command_pb.StringTemplateBuilder{}).
				SetParts(protorecord.BuildRepeatedMessage(
					(&model_command_pb.StringTemplate_PartBuilder{}).
						SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
						SetSuffix("/jdk").
						Build(),
				))
		}
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", newLeaves(
			newEnvironmentVariable("HOME", "/root"),
			(&model_command_pb.EnvironmentVariableBuilder{}).
				SetName("JAVA_HOME").
				SetValue(newJavaHome().Build()),
			newEnvironmentVariable("PATH", "/usr/bin:/bin"),
		)))

		value, err := computeEnvironmentVariable(e, "JAVA_HOME")
		require.NoError(t, err)
		requireEnvironmentVariable(t, newJavaHome(), value)
	})

	t.Run("NotFound", func(t *testing.T) {
		// If the environment variable is absent, an empty value
		// should be returned, regardless of which other
		// environment variables are present. This prevents
		// dependents from being invalidated when those change.
		for _, environmentVariables := range [][]*model_command_pb.EnvironmentVariableBuilder{
			{newEnvironmentVariable("HOME", "/root")},
			{newEnvironmentVariable("JAVA", "/usr/bin/java"), newEnvironmentVariable("PATH", "/usr/bin:/bin")},
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", newLeaves(environmentVariables...)))

			value, err := computeEnvironmentVariable(e, "JAVA_HOME")
			require.NoError(t, err)
			requireEnvironmentVariable(t, nil, value)
		}
	})

	t.Run("EmptyValue", func(t *testing.T) {
		// Environment variables that are set to the empty string
		// should be distinguishable from ones that are not set.
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", newLeaves(
			newEnvironmentVariable("FOO", ""),
		)))

		value, err := computeEnvironmentVariable(e, "FOO")
		require.NoError(t, err)
		requireEnvironmentVariable(t, newStringTemplate(""), value)
		require.True(t, value.Message.HasValue())
	})

	t.Run("Unrelated", func(t *testing.T) {
		// Repo platforms that only differ in their public keys
		// and other environment variables should yield the
		// same value, so that dependents remain cached when
		// those change.
		for _, repoPlatformValue := range []model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{
			newRepoPlatformValue("key1", newLeaves(
				newEnvironmentVariable("HOME", "/root"),
				newEnvironmentVariable("PATH", "/usr/bin:/bin"),
			)),
			newRepoPlatformValue("key2", newLeaves(
				newEnvironmentVariable("HOME", "/root"),
				newEnvironmentVariable("PATH", "/usr/local/bin:/usr/bin:/bin"),
			)),
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRegisteredRepoPlatformValue(e).Return(repoPlatformValue)

			value, err := computeEnvironmentVariable(e, "HOME")
			require.NoError(t, err)
			requireEnvironmentVariable(t, newStringTemplate("/root"), value)
		}
	})

	t.Run("InOtherObjects", func(t *testing.T) {
		// Lists of environment variables that are too large to
		// store in a single object are stored as B-trees, which
		// should be searched using the names of the first
		// environment variables in each object.
		repoPlatformValue := newRepoPlatformValue("key", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			return []*model_command_pb.EnvironmentVariableListBuilder{
				newEnvironmentVariablesParent(
					patcher,
					newEnvironmentVariable("HOME", "/root"),
					newEnvironmentVariable("LANG", "C"),
				),
				newEnvironmentVariablesParent(
					patcher,
					newEnvironmentVariable("PATH", "/usr/bin:/bin"),
					newEnvironmentVariable("TMPDIR", "/tmp"),
				),
			}
		})
		for name, want := range map[string]*model_command_pb.StringTemplateBuilder{
			"HOME":   newStringTemplate("/root"),
			"LANG":   newStringTemplate("C"),
			"PATH":   newStringTemplate("/usr/bin:/bin"),
			"TMPDIR": newStringTemplate("/tmp"),
			"A":      nil,
			"MAIL":   nil,
			"USER":   nil,
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRegisteredRepoPlatformValue(e).Return(repoPlatformValue)

			value, err := computeEnvironmentVariable(e, name)
			require.NoError(t, err)
			requireEnvironmentVariable(t, want, value)
		}
	})
}
