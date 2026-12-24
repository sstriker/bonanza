package analysis_test

import (
	"context"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.uber.org/mock/gomock"
)

// identityTestEnvironment is an environment that returns the object of
// ActionEncoders, and a single value of RawActionResult.
type identityTestEnvironment struct {
	evaluation.Environment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	actionEncoders       any
	rawActionResultValue model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree]
}

func (e *identityTestEnvironment) GetObject(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], model_core.CreatedObjectTree]) (any, bool) {
	return e.actionEncoders, true
}

func (e *identityTestEnvironment) GetValue(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], model_core.CreatedObjectTree], valueUnmarshaler model_core.Unmarshaler[any]) model_core.TopLevelMessage[any, model_core.CreatedObjectTree] {
	value := e.rawActionResultValue
	return model_core.NewTopLevelMessage(util.Must(valueUnmarshaler.Unmarshal(value.Message, value.OutgoingReferences.GetDegree())), value.OutgoingReferences)
}

func (identityTestEnvironment) CaptureExistingObject(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
	return reference
}

func TestComputerGetIdentity(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)
	computer := model_analysis.NewTypedComputer(bct.computer)
	actionEncoders := util.Must(bct.computer.ComputeActionEncodersObject(
		newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
			return (&model_analysis_pb.ActionEncoders_ValueBuilder{}).
				SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]())
		}),
	))

	type result struct {
		code     codes.Code
		exitCode int64
		outputs  string
		worker   string
		duration time.Duration
	}
	newValue := func(r result) model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree] {
		resultObject := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
			builder := (&model_command_pb.ResultBuilder{}).
				SetExitCode(r.exitCode).
				SetWorkerId(protorecord.BuildRepeatedMessage(
					(&model_command_pb.WorkerIdPropertyBuilder{}).
						SetKey("thread").
						SetValue(r.worker).
						Build(),
				)).
				SetLogTimings(protorecord.BuildRepeatedMessage(
					(&model_command_pb.LogTimingBuilder{}).
						SetTotalDelay(wellknown.NewDurationBuilderFromProto(durationpb.New(r.duration)).Build()).
						Build(),
				))
			if r.outputs != "" {
				builder.SetOutputsReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.OutputsView] {
					return (&model_command_pb.OutputsBuilder{}).
						SetLogs(protorecord.BuildRepeatedMessage(
							(&model_command_pb.LogBuilder{}).SetName(r.outputs).Build(),
						)).
						Build()
				})).Build())
			}
			if r.code != codes.OK {
				builder.SetStatus(wellknown.NewStatusBuilderFromProto(status.New(r.code, "Failure on worker "+r.worker).Proto()).Build())
			}
			return builder.Build()
		})
		m := newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_ValueBuilder {
			return (&model_analysis_pb.RawActionResult_ValueBuilder{}).SetResultReference(attachObject(patcher, resultObject).Build())
		})
		return model_core.NewTopLevelMessage(util.Must(protorecord.Marshal(m.Message.Build())), m.OutgoingReferences)
	}
	newKey := func(key protorecord.Built[model_core_pb.TopLevelAnyView]) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree] {
		return model_core.NewTopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree](
			protorecord.ToView(key),
			object.OutgoingReferencesList[model_core.CreatedObjectTree]{},
		)
	}
	rawActionResultKey := newKey(model_core.NewTopLevelAny((model_analysis_pb.RawActionResult_KeyView{}).Type(), &model_analysis_pb.RawActionResult_KeyBuilder{}))
	actionResultKey := newKey(model_core.NewTopLevelAny((model_analysis_pb.ActionResult_KeyView{}).Type(), &model_analysis_pb.ActionResult_KeyBuilder{}))

	// getIdentity returns the identity of a value of
	// RawActionResult in marshaled form, after checking that it is
	// equal to the value of ActionResult that is computed from it.
	getIdentity := func(t *testing.T, r result) (model_core.TopLevelMessage[[]byte, object.LocalReference], bool) {
		value := newValue(r)
		environment := &identityTestEnvironment{
			actionEncoders:       actionEncoders,
			rawActionResultValue: value,
		}
		kind, identity, err := computer.GetIdentity(ctx, rawActionResultKey, value, environment)
		require.NoError(t, err)
		actionResultValue, errActionResult := computer.ComputeValue(ctx, actionResultKey, environment)
		if kind == evaluation.IdentityIsUnknown {
			// ActionResult fails if the identity is unknown.
			require.Error(t, errActionResult)
			return model_core.TopLevelMessage[[]byte, object.LocalReference]{}, false
		}
		require.Equal(t, evaluation.IdentityIsIdentifyingValue, kind)
		require.NoError(t, errActionResult)
		marshaledIdentity, _ := model_core.SortAndSetPayloadReferences(identity)
		marshaledActionResultValue, _ := model_core.SortAndSetPayloadReferences(actionResultValue)
		require.Equal(t, marshaledActionResultValue, marshaledIdentity)
		return marshaledIdentity, true
	}

	success := result{outputs: "stdout", worker: "1", duration: time.Second}
	successIdentity, known := getIdentity(t, success)
	require.True(t, known)

	t.Run("DifferentProvenance", func(t *testing.T) {
		// How the action was executed is not part of the
		// identity.
		identity, known := getIdentity(t, result{outputs: "stdout", worker: "2", duration: 2 * time.Second})
		require.True(t, known)
		require.Equal(t, successIdentity, identity)
	})

	t.Run("DifferentExitCode", func(t *testing.T) {
		identity, known := getIdentity(t, result{exitCode: 1, outputs: "stdout", worker: "1", duration: time.Second})
		require.True(t, known)
		require.NotEqual(t, successIdentity, identity)
	})

	t.Run("DifferentOutputs", func(t *testing.T) {
		identity, known := getIdentity(t, result{outputs: "stderr", worker: "1", duration: time.Second})
		require.True(t, known)
		require.NotEqual(t, successIdentity, identity)
	})

	t.Run("Failure", func(t *testing.T) {
		// If the action did not complete successfully, the
		// identity is unknown.
		_, known := getIdentity(t, result{code: codes.DeadlineExceeded, outputs: "stdout", worker: "1", duration: time.Second})
		require.False(t, known)
	})

	t.Run("HTTPFileContents", func(t *testing.T) {
		// Values of HTTPFileContents identify themselves.
		key := newKey(model_core.NewTopLevelAny((model_analysis_pb.HttpFileContents_KeyView{}).Type(), &model_analysis_pb.HttpFileContents_KeyBuilder{}))
		kind, _, err := computer.GetIdentity(ctx, key, model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree]{}, &identityTestEnvironment{})
		require.NoError(t, err)
		require.Equal(t, evaluation.IdentityIsValue, kind)
		require.True(t, computer.GetKeyProperties(key).IsImpure)
		require.False(t, computer.GetKeyProperties(key).IdentifiesImpure)
	})

	t.Run("Predicates", func(t *testing.T) {
		require.True(t, computer.GetKeyProperties(rawActionResultKey).IsImpure)
		require.False(t, computer.GetKeyProperties(rawActionResultKey).IdentifiesImpure)
		require.False(t, computer.GetKeyProperties(actionResultKey).IsImpure)
		require.True(t, computer.GetKeyProperties(actionResultKey).IdentifiesImpure)
	})
}
