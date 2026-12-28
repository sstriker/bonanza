package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformImagePathType(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	computeType := func(t *testing.T, value *model_analysis_pb.RepoPlatformImagePath_ValueBuilder) model_analysis_pb.RepoPlatformImagePathType_Value_Type {
		e := NewMockRepoPlatformImagePathTypeEnvironmentForTesting(ctrl)
		e.EXPECT().GetRepoPlatformImagePathValue(eqKey((&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).SetRepoPlatformName("linux").SetPath("usr/bin/gcc"))).
			Return(model_core.NewSimpleMessage[model_core.CreatedObjectTree](testBuilderView[model_analysis_pb.RepoPlatformImagePath_ValueView](value)))
		v, err := bct.computer.ComputeRepoPlatformImagePathTypeValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformImagePathType_KeyView](
				(&model_analysis_pb.RepoPlatformImagePathType_KeyBuilder{}).SetRepoPlatformName("linux").SetPath("usr/bin/gcc"),
			),
			e,
		)
		require.NoError(t, err)
		return model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(v)).Decay().Message.GetType()
	}

	// The type does not depend on the contents of the file, or on
	// the real path.
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetRealPath("usr/lib/gcc/gcc-15").
		SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(true).Build())))
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_EXECUTABLE_FILE, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetRealPath("usr/lib/gcc/gcc-16").
		SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(true).Build())))
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_FILE, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetRealPath("usr/bin/gcc").
		SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).Build())))
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_FILE, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetRealPath("dev/null").
		SetSandboxDevice((&wellknown.EmptyBuilder{}).Build())))
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_DIRECTORY, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetRealPath("tmp").
		SetSandboxDirectory((&wellknown.EmptyBuilder{}).Build())))
	require.Equal(t, model_analysis_pb.RepoPlatformImagePathType_Value_NONEXISTENT, computeType(t, (&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).
		SetNonexistent((&wellknown.EmptyBuilder{}).Build())))
}
