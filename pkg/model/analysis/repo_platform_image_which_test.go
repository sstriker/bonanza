package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformImageWhich(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	types := map[string]model_analysis_pb.RepoPlatformImagePathType_Value_Type{
		"usr/local/bin/gcc": model_analysis_pb.RepoPlatformImagePathType_Value_FILE,
		"usr/bin/gcc":       model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE,
		"opt/bin/gcc":       model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE,
		"usr/lib/gcc":       model_analysis_pb.RepoPlatformImagePathType_Value_DIRECTORY,
	}
	// computeWhich searches for gcc using the provided PATH. The
	// types of paths are provided by the map above. Paths with ".."
	// are resolved through RepoPlatformImagePath, in which "sbin"
	// is a symbolic link to "usr/bin" and "bin/sh" is a file.
	computeWhich := func(t *testing.T, pathValue *string, wantRequested []string) (string, error) {
		e := NewMockRepoPlatformImageWhichEnvironmentForTesting(ctrl)
		environmentVariable := &model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}
		if pathValue != nil {
			environmentVariable.SetValue(model_command.NewPlainStringTemplate(*pathValue))
		}
		e.EXPECT().GetRepoEnvironmentVariableValue(eqKey((&model_analysis_pb.RepoEnvironmentVariable_KeyBuilder{}).SetEnvironmentVariableName("PATH").SetRepoPlatformName("linux"))).
			Return(model_core.NewSimpleMessage[model_core.CreatedObjectTree](testBuilderView[model_analysis_pb.RepoEnvironmentVariable_ValueView](environmentVariable)))
		var requested []string
		e.EXPECT().GetRepoPlatformImagePathTypeValue(gomock.Any()).
			DoAndReturn(func(key *model_analysis_pb.RepoPlatformImagePathType_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformImagePathType_ValueView, model_core.CreatedObjectTree] {
				p := testBuilderView[model_analysis_pb.RepoPlatformImagePathType_KeyView](key).GetPath()
				requested = append(requested, p)
				return model_core.NewSimpleMessage[model_core.CreatedObjectTree](testBuilderView[model_analysis_pb.RepoPlatformImagePathType_ValueView](
					(&model_analysis_pb.RepoPlatformImagePathType_ValueBuilder{}).SetType(types[p]),
				))
			}).AnyTimes()
		e.EXPECT().GetRepoPlatformImagePathValue(eqKey((&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).SetRepoPlatformName("linux").SetPath("sbin"))).
			Return(model_core.NewSimpleMessage[model_core.CreatedObjectTree](testBuilderView[model_analysis_pb.RepoPlatformImagePath_ValueView](
				(&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
					SetRealPath("usr/bin").
					SetSandboxDirectory((&wellknown.EmptyBuilder{}).Build()),
			))).AnyTimes()
		e.EXPECT().GetRepoPlatformImagePathValue(eqKey((&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).SetRepoPlatformName("linux").SetPath("bin/sh"))).
			Return(model_core.NewSimpleMessage[model_core.CreatedObjectTree](testBuilderView[model_analysis_pb.RepoPlatformImagePath_ValueView](
				(&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
					SetRealPath("bin/sh").
					SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).Build()),
			))).AnyTimes()
		v, err := bct.computer.ComputeRepoPlatformImageWhichValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformImageWhich_KeyView](
				(&model_analysis_pb.RepoPlatformImageWhich_KeyBuilder{}).SetRepoPlatformName("linux").SetProgram("gcc"),
			),
			e,
		)
		if err != nil {
			return "", err
		}
		require.Equal(t, wantRequested, requested)
		return model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(v)).Decay().Message.GetPath(), nil
	}
	stringPointer := func(s string) *string { return &s }

	t.Run("FirstExecutableWins", func(t *testing.T) {
		// Non-executable files and directories are skipped.
		// Entries following the first hit are not requested.
		p, err := computeWhich(t, stringPointer("/usr/lib:/usr/local/bin:/usr/bin:/opt/bin"), []string{"usr/lib/gcc", "usr/local/bin/gcc", "usr/bin/gcc"})
		require.NoError(t, err)
		require.Equal(t, "usr/bin/gcc", p)
	})

	t.Run("NotFound", func(t *testing.T) {
		p, err := computeWhich(t, stringPointer("/usr/local/bin:/bin"), []string{"usr/local/bin/gcc", "bin/gcc"})
		require.NoError(t, err)
		require.Equal(t, "", p)
	})

	t.Run("EmptyAndRelativeEntries", func(t *testing.T) {
		// Like Bazel's which(), empty and relative entries are
		// skipped. Trailing and redundant slashes and "."
		// components are dropped.
		p, err := computeWhich(t, stringPointer("::bin:./usr/bin:/usr//./bin/"), []string{"usr/bin/gcc"})
		require.NoError(t, err)
		require.Equal(t, "usr/bin/gcc", p)
	})

	t.Run("DotDotBehindSymbolicLink", func(t *testing.T) {
		// "sbin" resolves to "usr/bin", meaning "/sbin/../bin"
		// refers to "/usr/bin".
		p, err := computeWhich(t, stringPointer("/sbin/../bin"), []string{"usr/bin/gcc"})
		require.NoError(t, err)
		require.Equal(t, "usr/bin/gcc", p)
	})

	t.Run("DotDotBehindFile", func(t *testing.T) {
		// Like on the repo platform, ".." can't follow a
		// file, meaning that "/bin/sh/.." does not exist.
		p, err := computeWhich(t, stringPointer("/bin/sh/..:/opt/bin"), []string{"opt/bin/gcc"})
		require.NoError(t, err)
		require.Equal(t, "opt/bin/gcc", p)
	})

	t.Run("NotSet", func(t *testing.T) {
		_, err := computeWhich(t, nil, nil)
		require.EqualError(t, err, "which(\"gcc\") on repo platform \"linux\": PATH is not set; provide --repo_platform_env=linux=PATH=<value>")
	})

	t.Run("InsideInputRoot", func(t *testing.T) {
		_, err := computeWhich(t, stringPointer("/input_root/tools"), nil)
		require.EqualError(t, err, "which(\"gcc\") on repo platform \"linux\": PATH entry \"/input_root/tools\" is inside the input root; which() searches the image")
	})
}
