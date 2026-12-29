package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// newJobserverPart creates a part of a StringTemplate that expands to
// the path of the jobserver FIFO, followed by a suffix.
func newJobserverPart(suffix string) protorecord.Built[model_command_pb.StringTemplate_PartView] {
	return (&model_command_pb.StringTemplate_PartBuilder{}).
		SetJobserverFifoAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
		SetSuffix(suffix).
		Build()
}

// newTemplate creates a StringTemplate from a prefix and parts.
func newTemplate(prefix string, parts ...protorecord.Built[model_command_pb.StringTemplate_PartView]) protorecord.Built[model_command_pb.StringTemplateView] {
	return (&model_command_pb.StringTemplateBuilder{}).
		SetPrefix(prefix).
		SetParts(protorecord.BuildRepeatedMessage(parts...)).
		Build()
}

func marshalEnvironment(environment map[string]protorecord.Built[model_command_pb.StringTemplateView]) map[string][]byte {
	marshaled := map[string][]byte{}
	for name, value := range environment {
		marshaled[name] = util.Must(protorecord.Marshal(value))
	}
	return marshaled
}

func TestNewCommandEnvironment(t *testing.T) {
	noInheritedMakeflags := func() (model_command_pb.StringTemplateView, error) {
		return model_command_pb.StringTemplateView{}, nil
	}

	t.Run("WithoutJobserver", func(t *testing.T) {
		// MAKEFLAGS should be left alone if the action does not
		// declare that it supports the jobserver.
		environment, err := newCommandEnvironment(
			map[string]string{"MAKEFLAGS": "-j8", "PATH": "/bin"},
			map[string]string{"no-remote": ""},
			func() (model_command_pb.StringTemplateView, error) {
				panic("MAKEFLAGS is not needed")
			},
		)
		require.NoError(t, err)
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": model_command.NewPlainStringTemplate("-j8"),
				"PATH":      model_command.NewPlainStringTemplate("/bin"),
			}),
			marshalEnvironment(environment),
		)
	})

	t.Run("CreateMakeflags", func(t *testing.T) {
		environment, err := newCommandEnvironment(
			map[string]string{"PATH": "/bin"},
			map[string]string{"supports-jobserver": "1"},
			noInheritedMakeflags,
		)
		require.NoError(t, err)
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": newTemplate("--jobserver-auth=fifo:", newJobserverPart("")),
				"PATH":      model_command.NewPlainStringTemplate("/bin"),
			}),
			marshalEnvironment(environment),
		)
	})

	t.Run("AppendToMakeflags", func(t *testing.T) {
		environment, err := newCommandEnvironment(
			map[string]string{"MAKEFLAGS": "-k"},
			map[string]string{"supports-jobserver": ""},
			func() (model_command_pb.StringTemplateView, error) {
				panic("MAKEFLAGS is provided explicitly")
			},
		)
		require.NoError(t, err)
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": newTemplate("-k --jobserver-auth=fifo:", newJobserverPart("")),
			}),
			marshalEnvironment(environment),
		)
	})

	t.Run("AppendToInheritedMakeflags", func(t *testing.T) {
		// If MAKEFLAGS is inherited, the option should be
		// appended to it, retaining any directives it contains.
		inherited := newTemplate(
			"-I",
			(&model_command_pb.StringTemplate_PartBuilder{}).
				SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
				SetSuffix("/include").
				Build(),
		)
		environment, err := newCommandEnvironment(
			map[string]string{},
			map[string]string{"supports-jobserver": ""},
			func() (model_command_pb.StringTemplateView, error) {
				return protorecord.ToView(inherited), nil
			},
		)
		require.NoError(t, err)
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": newTemplate(
					"-I",
					(&model_command_pb.StringTemplate_PartBuilder{}).
						SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
						SetSuffix("/include --jobserver-auth=fifo:").
						Build(),
					newJobserverPart(""),
				),
			}),
			marshalEnvironment(environment),
		)
	})
}
