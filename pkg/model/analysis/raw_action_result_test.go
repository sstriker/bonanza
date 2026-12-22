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
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.uber.org/mock/gomock"
)

// actionEncodersEnvironment is an environment that is only capable of
// returning the object of ActionEncoders.
type actionEncodersEnvironment struct {
	evaluation.Environment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	actionEncoders any
}

func (e actionEncodersEnvironment) GetObject(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], model_core.CreatedObjectTree]) (any, bool) {
	return e.actionEncoders, true
}

func TestComputerCompareOutcomes(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)
	computer := model_analysis.NewTypedComputer(bct.computer)
	environment := actionEncodersEnvironment{
		actionEncoders: util.Must(bct.computer.ComputeActionEncodersObject(
			newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
				return (&model_analysis_pb.ActionEncoders_ValueBuilder{}).
					SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]())
			}),
		)),
	}

	newOutputs := func(name string) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
		return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
			return (&model_command_pb.OutputsBuilder{}).
				SetLogs(protorecord.BuildRepeatedMessage(
					(&model_command_pb.LogBuilder{}).SetName(name).Build(),
				))
		})
	}
	type result struct {
		code     codes.Code
		exitCode int64
		outputs  string
		worker   string
		duration time.Duration
	}
	newValue := func(r result) model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree] {
		resultObject := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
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
				builder.SetOutputsReference(attachObject(patcher, newOutputs(r.outputs)).Build())
			}
			if r.code != codes.OK {
				builder.SetStatus(wellknown.NewStatusBuilderFromProto(status.New(r.code, "Failure on worker "+r.worker).Proto()).Build())
			}
			return builder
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

	t.Run("RawActionResult", func(t *testing.T) {
		key := newKey(model_core.NewTopLevelAny((model_analysis_pb.RawActionResult_KeyView{}).Type(), &model_analysis_pb.RawActionResult_KeyBuilder{}))
		success := result{outputs: "stdout", worker: "1", duration: time.Second}
		failure := result{code: codes.DeadlineExceeded, outputs: "stdout", worker: "1", duration: time.Second}
		for name, testCase := range map[string]struct {
			a, b result
			// Expected results of comparing a against b,
			// and b against a.
			ownAKeptB, ownBKeptA evaluation.OutcomeComparison
		}{
			"Identical": {
				a:         success,
				b:         success,
				ownAKeptB: evaluation.OutcomeSame, ownBKeptA: evaluation.OutcomeSame,
			},
			"DifferentProvenance": {
				a:         success,
				b:         result{outputs: "stdout", worker: "2", duration: 2 * time.Second},
				ownAKeptB: evaluation.OutcomeSame, ownBKeptA: evaluation.OutcomeSame,
			},
			"DifferentExitCode": {
				a: success,
				b: result{exitCode: 1, outputs: "stdout", worker: "1", duration: time.Second},
			},
			"DifferentOutputs": {
				a: success,
				b: result{outputs: "stderr", worker: "1", duration: time.Second},
			},
			"NoOutputs": {
				a: success,
				b: result{worker: "1", duration: time.Second},
			},
			"DifferentStatusCode": {
				// Successful outcomes are not superseded by
				// failures.
				a:         success,
				b:         failure,
				ownAKeptB: evaluation.OutcomeKeptFailure,
				ownBKeptA: evaluation.OutcomeDifferent,
			},
			"DifferentFailureStatusCode": {
				a: failure,
				b: result{code: codes.Unavailable, outputs: "stdout", worker: "1", duration: time.Second},
			},
			"SameFailureStatusCode": {
				// Results of actions that failed to
				// execute may be incomplete.
				a:         failure,
				b:         result{code: codes.DeadlineExceeded, exitCode: 1, outputs: "stderr", worker: "2", duration: time.Second},
				ownAKeptB: evaluation.OutcomeSame, ownBKeptA: evaluation.OutcomeSame,
			},
		} {
			t.Run(name, func(t *testing.T) {
				a, b := newValue(testCase.a), newValue(testCase.b)
				comparison, err := computer.CompareOutcomes(ctx, key, a, b, environment)
				require.NoError(t, err)
				require.Equal(t, testCase.ownAKeptB, comparison)
				comparison, err = computer.CompareOutcomes(ctx, key, b, a, environment)
				require.NoError(t, err)
				require.Equal(t, testCase.ownBKeptA, comparison)
			})
		}
	})

	t.Run("HTTPFileContents", func(t *testing.T) {
		// Values don't record how the file was obtained. This
		// function is only called if they differ.
		key := newKey(model_core.NewTopLevelAny((model_analysis_pb.HttpFileContents_KeyView{}).Type(), &model_analysis_pb.HttpFileContents_KeyBuilder{}))
		newFile := func(sha256 string) model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree] {
			return model_core.NewTopLevelMessage[[]byte, model_core.CreatedObjectTree](
				util.Must(protorecord.Marshal(
					(&model_analysis_pb.HttpFileContents_ValueBuilder{}).
						SetExists((&model_fetch_pb.Result_SuccessBuilder{}).SetSha256([]byte(sha256)).Build()).
						Build(),
				)),
				object.OutgoingReferencesList[model_core.CreatedObjectTree]{},
			)
		}
		missing := model_core.NewTopLevelMessage[[]byte, model_core.CreatedObjectTree](
			util.Must(protorecord.Marshal((&model_analysis_pb.HttpFileContents_ValueBuilder{}).Build())),
			object.OutgoingReferencesList[model_core.CreatedObjectTree]{},
		)
		for name, testCase := range map[string]struct {
			own, kept model_core.TopLevelMessage[[]byte, model_core.CreatedObjectTree]
			expected  evaluation.OutcomeComparison
		}{
			"DifferentFile": {own: newFile("a"), kept: newFile("b"), expected: evaluation.OutcomeDifferent},
			"KeptMissing":   {own: newFile("a"), kept: missing, expected: evaluation.OutcomeKeptFailure},
			"KeptFile":      {own: missing, kept: newFile("a"), expected: evaluation.OutcomeDifferent},
		} {
			t.Run(name, func(t *testing.T) {
				comparison, err := computer.CompareOutcomes(ctx, key, testCase.own, testCase.kept, environment)
				require.NoError(t, err)
				require.Equal(t, testCase.expected, comparison)
			})
		}
	})
}
