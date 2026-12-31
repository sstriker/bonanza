package command_test

import (
	"errors"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"
)

func TestExpandStringTemplate(t *testing.T) {
	t.Run("Plain", func(t *testing.T) {
		value, err := model_command.ExpandStringTemplate(
			protorecord.ToView(model_command.NewPlainStringTemplate("/usr/bin:/bin")),
			func() (string, error) {
				t.Fatal("Input root path should not be requested for plain strings")
				return "", nil
			},
		)
		require.NoError(t, err)
		require.Equal(t, "/usr/bin:/bin", value)
	})

	t.Run("InputRootAbsolutePath", func(t *testing.T) {
		value, err := model_command.ExpandStringTemplate(
			protorecord.ToView(
				(&model_command_pb.StringTemplateBuilder{}).
					SetPrefix("--root=").
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/bin:").
							Build(),
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/sbin").
							Build(),
					)).
					Build(),
			),
			func() (string, error) { return "/worker/build/root", nil },
		)
		require.NoError(t, err)
		require.Equal(t, "--root=/worker/build/root/bin:/worker/build/root/sbin", value)
	})

	t.Run("InputRootAbsolutePathFailure", func(t *testing.T) {
		_, err := model_command.ExpandStringTemplate(
			protorecord.ToView(
				(&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							Build(),
					)).
					Build(),
			),
			func() (string, error) { return "", errors.New("not available") },
		)
		require.EqualError(t, err, "not available")
	})

	t.Run("TemporaryDirectoryAbsolutePath", func(t *testing.T) {
		_, err := model_command.ExpandStringTemplate(
			protorecord.ToView(
				(&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetTemporaryDirectoryAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							Build(),
					)).
					Build(),
			),
			func() (string, error) {
				t.Fatal("Input root path should not be requested")
				return "", nil
			},
		)
		require.EqualError(t, err, "part at index 0 refers to the temporary directory of an action, which is only known while the action executes")
	})
}
