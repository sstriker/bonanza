package analysis_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"iter"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// newTestWorkerResult creates a Result message, as returned by a
// worker, that has the provided exit code and outputs.
func newTestWorkerResult(
	exitCode int64,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
		return (&model_command_pb.ResultBuilder{}).
			SetExitCode(exitCode).
			SetOutputsReference(attachObject(patcher, outputs).Build()).
			Build()
	})
}

func TestComputeRawActionResultValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)

	platformPrivateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPKIXPublicKey, err := x509.MarshalPKIXPublicKey(platformPrivateKey.PublicKey())
	require.NoError(t, err)

	actionEncodersValue := newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
		return (&model_analysis_pb.ActionEncoders_ValueBuilder{}).
			SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]())
	})
	actionEncoders, err := bct.computer.ComputeActionEncodersObject(actionEncodersValue)
	require.NoError(t, err)

	command := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.CommandView] {
		return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory("work").Build()
	})
	action := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ActionView] {
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(attachObject(patcher, command).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build()).
			Build()
	})
	newKey := func(failureDeclaration model_analysis_pb.FailureDeclaration) model_core.Message[model_analysis_pb.RawActionResult_KeyView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RawActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
				SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
					SetPlatformPkixPublicKey(platformPKIXPublicKey).
					SetActionReference(attachObject(patcher, action).Build()).
					Build()).
				SetFailureDeclaration(failureDeclaration)
		})
	}

	outputs := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.OutputsView] {
		return (&model_command_pb.OutputsBuilder{}).
			SetLogs(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogBuilder{}).SetName("stdout").Build(),
			)).
			Build()
	})

	// computeWithFailureDeclaration runs
	// ComputeRawActionResultValue(), letting the action complete
	// with the provided Result, and returns whether the value was
	// tainted. The result is returned, even if it is tainted, so
	// that callers can report it.
	computeWithFailureDeclaration := func(t *testing.T, failureDeclaration model_analysis_pb.FailureDeclaration, workerResult model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) bool {
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		tainted := false
		e.EXPECT().TaintValue().Do(func() { tainted = true }).AnyTimes()
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncodersValue).AnyTimes()
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncoders, true).AnyTimes()
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		e.EXPECT().ReportRawActionResultProgress(gomock.Any()).AnyTimes()

		bct.executionClient.EXPECT().RunAction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(
				ctx context.Context,
				platformECDHPublicKey *ecdh.PublicKey,
				action *model_executewithstorage.Action[model_core.CreatedObjectTree],
				actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
				result **model_core.Decodable[model_core.CreatedObjectTree],
				errOut *error,
			) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]] {
				return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]) bool) {
					resultReference := model_core.CopyDecodable(workerResult, model_core.CreatedObjectTree(workerResult.Value))
					*result = &resultReference
				}
			})

		value, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(failureDeclaration), e)
		require.NoError(t, err)
		require.True(t, model_core.Unpatch(capturer, model_core.BuildPatched(value)).Decay().Message.GetResultReference().IsSet())
		return tainted
	}
	t.Run("Tainting", func(t *testing.T) {
		// Results of commands that did not run to completion
		// are never written to the evaluation cache. Results
		// having a non-zero exit code are only written if the
		// requester reads the exit code as data.
		timedOut := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
			return (&model_command_pb.ResultBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(status.New(codes.DeadlineExceeded, "Execution timeout reached").Proto()).Build()).
				SetOutputsReference(attachObject(patcher, outputs).Build()).
				Build()
		})
		for _, testCase := range []struct {
			failureDeclaration model_analysis_pb.FailureDeclaration
			exitCode0Tainted   bool
			exitCode1Tainted   bool
			timedOutTainted    bool
		}{
			{model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, false, true, true},
			{model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA, false, false, true},
			{model_analysis_pb.FailureDeclaration_TEST, false, true, true},
		} {
			t.Run(testCase.failureDeclaration.String(), func(t *testing.T) {
				tainted := computeWithFailureDeclaration(t, testCase.failureDeclaration, newTestWorkerResult(0, outputs))
				require.Equal(t, testCase.exitCode0Tainted, tainted, "exit code 0")
				tainted = computeWithFailureDeclaration(t, testCase.failureDeclaration, newTestWorkerResult(1, outputs))
				require.Equal(t, testCase.exitCode1Tainted, tainted, "exit code 1")
				tainted = computeWithFailureDeclaration(t, testCase.failureDeclaration, timedOut)
				require.Equal(t, testCase.timedOutTainted, tainted, "timed out")
			})
		}
	})
}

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
	rawActionResultKey := newKey(model_core.NewTopLevelAny((model_analysis_pb.RawActionResult_KeyView{}).Type(), (&model_analysis_pb.RawActionResult_KeyBuilder{}).
		SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA)))
	actionResultKey := newKey(model_core.NewTopLevelAny((model_analysis_pb.ActionResult_KeyView{}).Type(), (&model_analysis_pb.ActionResult_KeyBuilder{}).
		SetFailureDeclaration(model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA)))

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
			require.ErrorContains(t, err, "is not a lower case ASCII host name, or hosts are not sorted and unique")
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
