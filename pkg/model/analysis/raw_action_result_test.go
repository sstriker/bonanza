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
	newActionResultKey := func(failureDeclaration model_analysis_pb.FailureDeclaration) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree] {
		return newKey(model_core.NewTopLevelAny(
			(model_analysis_pb.ActionResult_KeyView{}).Type(),
			(&model_analysis_pb.ActionResult_KeyBuilder{}).SetFailureDeclaration(failureDeclaration),
		))
	}
	// Tests are the requesters for which ActionResult yields a
	// value in the most cases, as timeouts are reported as values.
	actionResultKey := newActionResultKey(model_analysis_pb.FailureDeclaration_TEST)

	// getIdentity returns the identity of a value of
	// RawActionResult in marshaled form, after checking that it is
	// equal to the value of ActionResult for tests that is computed
	// from it.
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
			// ActionResult fails for every failure
			// declaration if the identity is unknown.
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

	t.Run("Timeout", func(t *testing.T) {
		// If the action timed out, the identity is the value
		// of ActionResult for tests, which has timed_out set.
		// It differs from that of an action that succeeded.
		timeout := result{code: codes.DeadlineExceeded, outputs: "stdout", worker: "1", duration: time.Second}
		identity, known := getIdentity(t, timeout)
		require.True(t, known)
		require.NotEqual(t, successIdentity, identity)

		// How the action was executed is not part of the
		// identity.
		otherIdentity, known := getIdentity(t, result{code: codes.DeadlineExceeded, outputs: "stdout", worker: "2", duration: 2 * time.Second})
		require.True(t, known)
		require.Equal(t, identity, otherIdentity)

		// Requesters other than tests can't tell a timed out
		// action apart from one that failed, meaning that the
		// only value any ActionResult key yields is the
		// identity.
		environment := &identityTestEnvironment{
			actionEncoders:       actionEncoders,
			rawActionResultValue: newValue(timeout),
		}
		for _, failureDeclaration := range []model_analysis_pb.FailureDeclaration{
			model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR,
			model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA,
		} {
			_, err := computer.ComputeValue(ctx, newActionResultKey(failureDeclaration), environment)
			require.Error(t, err)
		}
	})

	t.Run("Failure", func(t *testing.T) {
		// If the action did not complete successfully for any
		// other reason, the identity is unknown.
		_, known := getIdentity(t, result{code: codes.Internal, outputs: "stdout", worker: "1", duration: time.Second})
		require.False(t, known)
	})

	t.Run("HTTPFileContents", func(t *testing.T) {
		// Values of HTTPFileContents identify themselves.
		key := newKey(model_core.NewTopLevelAny((model_analysis_pb.HttpFileContents_KeyView{}).Type(), &model_analysis_pb.HttpFileContents_KeyBuilder{}))
		kind, _, err := computer.GetIdentity(ctx, key, model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree]{}, &identityTestEnvironment{})
		require.NoError(t, err)
		require.Equal(t, evaluation.IdentityIsValue, kind)
		require.True(t, computer.IsImpure(key))
		require.False(t, computer.IdentifiesImpure(key))
	})

	t.Run("Predicates", func(t *testing.T) {
		require.True(t, computer.IsImpure(rawActionResultKey))
		require.False(t, computer.IdentifiesImpure(rawActionResultKey))
		require.False(t, computer.IsImpure(actionResultKey))
		require.True(t, computer.IdentifiesImpure(actionResultKey))
	})
}

func TestRawActionResultCredentialHosts(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newKey := func(hosts ...string) model_core.Message[model_analysis_pb.RawActionResult_KeyView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RawActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).SetExecuteRequest(
				(&model_analysis_pb.ExecuteRequestBuilder{}).
					SetCredentialHosts(protorecord.BuildRepeatedString(hosts...)).
					Build(),
			)
		})
	}

	t.Run("InvalidHosts", func(t *testing.T) {
		// Hosts must have exactly one encoding, so that
		// equivalent actions have the same key. Such keys are
		// rejected before any dependency is requested.
		for _, hosts := range [][]string{
			{"github.com", "example.com"},
			{"example.com", "example.com"},
			{"GitHub.com"},
			{""},
		} {
			e := NewMockRawActionResultEnvironmentForTesting(ctrl)
			_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(hosts...), e)
			require.ErrorContains(t, err, "is not in lower case, or hosts are not sorted and unique")
		}
	})

	t.Run("NoHosts", func(t *testing.T) {
		// Commands for which no hosts are listed don't depend
		// on the access to any host. All dependencies are
		// requested before returning that some are missing.
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(model_core.Message[model_analysis_pb.ActionEncoders_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).Return(nil, false)
		_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(), e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Hosts", func(t *testing.T) {
		// The access to every listed host is requested,
		// together with all other dependencies.
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		for _, host := range []string{"example.com", "github.com"} {
			e.EXPECT().GetCredentialHostAccessValue(eqKey((&model_analysis_pb.CredentialHostAccess_KeyBuilder{}).SetHost(host))).
				Return(model_core.Message[model_analysis_pb.CredentialHostAccess_ValueView, model_core.CreatedObjectTree]{})
		}
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(model_core.Message[model_analysis_pb.ActionEncoders_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).Return(nil, false)
		_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey("example.com", "github.com"), e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
