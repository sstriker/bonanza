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
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.uber.org/mock/gomock"
)

// newTestWorkerResult creates a Result message, as returned by a
// worker, that has the provided exit code and outputs, and fields that
// differ between runs set to values that are specific to the worker
// thread that ran the action.
func newTestWorkerResult(
	exitCode int64,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
	thread string,
	userTime time.Duration,
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
		return (&model_command_pb.ResultBuilder{}).
			SetExitCode(exitCode).
			SetOutputsReference(attachObject(patcher, outputs).Build()).
			SetAuxiliaryMetadata(protorecord.BuildRepeatedMessage(
				wellknown.NewAnyBuilderFromProto(util.Must(anypb.New(durationpb.New(userTime)))).Build(),
			)).
			SetWorkerId(protorecord.BuildRepeatedMessage(
				(&model_command_pb.WorkerIdPropertyBuilder{}).
					SetKey("thread").
					SetValue(thread).
					Build(),
			)).
			SetLogTimings(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogTimingBuilder{}).
					SetTotalDelay(wellknown.NewDurationBuilderFromProto(durationpb.New(userTime)).Build()).
					Build(),
			))
	})
}

// newTestFailedWorkerResult creates a Result message, as returned by a
// worker, for an action that failed with the provided status.
func newTestFailedWorkerResult(
	s *status.Status,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
		return (&model_command_pb.ResultBuilder{}).
			SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).
			SetOutputsReference(attachObject(patcher, outputs).Build())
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

	command := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
		return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory("work")
	})
	action := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(attachObject(patcher, command).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build())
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
	key := newKey(model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR)

	outputs := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.PayloadBuilder {
		return (&model_command_pb.OutputsBuilder{}).
			SetLogs(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogBuilder{}).SetName("stdout").Build(),
			))
	})

	// computeWithTester runs ComputeRawActionResultValue() against
	// the provided BaseComputer. If workerResult is not nil, the
	// action is expected to run, completing with the provided
	// Result.
	// The number of times the last call to computeWithTester()
	// tainted the value of the key.
	var taints int
	computeWithKey := func(t *testing.T, bct *baseComputerTester, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, model_core.CreatedObjectTree], workerResult *model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree] {
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncodersValue).AnyTimes()
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncoders, true).AnyTimes()
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		e.EXPECT().ReportRawActionResultProgress(gomock.Any()).AnyTimes()
		taints = 0
		e.EXPECT().TaintValue().Do(func() { taints++ }).AnyTimes()

		if workerResult != nil {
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
						resultReference := model_core.CopyDecodable(*workerResult, model_core.CreatedObjectTree(workerResult.Value))
						*result = &resultReference
					}
				})
		}

		value, err := bct.computer.ComputeRawActionResultValue(ctx, key, e)
		require.NoError(t, err)
		return model_core.Unpatch(capturer, model_core.BuildPatched(value)).Decay()
	}
	computeWithTester := func(t *testing.T, bct *baseComputerTester, workerResult *model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree] {
		return computeWithKey(t, bct, key, workerResult)
	}

	// computeWithWorkerResult runs ComputeRawActionResultValue()
	// without an action cache, letting the action complete with the
	// provided Result.
	computeWithWorkerResult := func(t *testing.T, workerResult model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree] {
		return computeWithTester(t, bct, &workerResult)
	}

	// readResult returns the Result message that is referenced by a
	// RawActionResult value.
	readResult := func(t *testing.T, value model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree]) model_core.Message[model_command_pb.ResultView, model_core.CreatedObjectTree] {
		result, err := model_parser.Dereference(ctx, actionEncoders.Readers.CommandResult, model_core.Nested(value, value.Message.GetResultReference()))
		require.NoError(t, err)
		return result
	}

	t.Run("WorkerMetadataIsNotStored", func(t *testing.T) {
		// Two runs of the same action that produced the same
		// outcome, but ran on different worker threads and
		// consumed different amounts of resources, should yield
		// the same value. Otherwise everything that depends on
		// the action would need to be recomputed.
		value1 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "1", time.Second))
		value2 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "2", 2*time.Second))

		require.Equal(t, value1.Message.Raw(), value2.Message.Raw())
		result1 := readResult(t, value1)
		result2 := readResult(t, value2)
		reference1, err := model_core.FlattenDecodableReference(model_core.Nested(value1, value1.Message.GetResultReference()))
		require.NoError(t, err)
		reference2, err := model_core.FlattenDecodableReference(model_core.Nested(value2, value2.Message.GetResultReference()))
		require.NoError(t, err)
		require.Equal(t, reference1.Value.GetLocalReference(), reference2.Value.GetLocalReference())
		require.Equal(t, reference1.GetDecodingParameters(), reference2.GetDecodingParameters())

		require.Equal(t, int64(0), result1.Message.GetExitCode())
		require.Empty(t, result1.Message.GetAuxiliaryMetadata().ToSlice())
		require.Empty(t, result1.Message.GetWorkerId().ToSlice())
		require.Empty(t, result1.Message.GetLogTimings().ToSlice())
		require.Empty(t, result2.Message.GetWorkerId().ToSlice())

		outputsReference, err := model_core.FlattenDecodableReference(model_core.Nested(result1, result1.Message.GetOutputsReference()))
		require.NoError(t, err)
		require.Equal(t, outputs.Value.GetLocalReference(), outputsReference.Value.GetLocalReference())
	})

	t.Run("DifferentOutcome", func(t *testing.T) {
		// Results that differ in their outcome must remain
		// distinguishable.
		value1 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "1", time.Second))
		value2 := computeWithWorkerResult(t, newTestWorkerResult(1, outputs, "1", time.Second))

		reference1, err := model_core.FlattenDecodableReference(model_core.Nested(value1, value1.Message.GetResultReference()))
		require.NoError(t, err)
		reference2, err := model_core.FlattenDecodableReference(model_core.Nested(value2, value2.Message.GetResultReference()))
		require.NoError(t, err)
		require.NotEqual(t, reference1.Value.GetLocalReference(), reference2.Value.GetLocalReference())
		require.Equal(t, int64(1), readResult(t, value2).Message.GetExitCode())
	})

	t.Run("FailureDeclarations", func(t *testing.T) {
		// Results of commands that ran to completion with a
		// non-zero exit code are only written to the evaluation
		// cache if the requester treats the exit code as data.
		failure := newTestWorkerResult(1, outputs, "1", time.Second)
		success := newTestWorkerResult(0, outputs, "1", time.Second)
		for _, tc := range []struct {
			failureDeclaration    model_analysis_pb.FailureDeclaration
			expectedFailureTaints int
		}{
			{model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, 1},
			{model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA, 0},
			{model_analysis_pb.FailureDeclaration_TEST, 1},
		} {
			t.Run(tc.failureDeclaration.String(), func(t *testing.T) {
				result := readResult(t, computeWithKey(t, bct, newKey(tc.failureDeclaration), &failure))
				require.Equal(t, int64(1), result.Message.GetExitCode())
				require.Equal(t, tc.expectedFailureTaints, taints)

				computeWithKey(t, bct, newKey(tc.failureDeclaration), &success)
				require.Zero(t, taints)
			})
		}

		t.Run("Unspecified", func(t *testing.T) {
			// Every requester must declare how it treats
			// failures.
			e := NewMockRawActionResultEnvironmentForTesting(ctrl)
			e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
				Return(actionEncodersValue).AnyTimes()
			e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
				Return(actionEncoders, true).AnyTimes()
			_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(model_analysis_pb.FailureDeclaration_FAILURE_DECLARATION_UNSPECIFIED), e)
			require.EqualError(t, err, "invalid failure declaration 0")
		})
	})

	t.Run("FailuresAreValues", func(t *testing.T) {
		// Results of actions are values, regardless of their
		// outcome. Results whose status indicates that the
		// command did not run to completion (e.g., a timeout,
		// or a failure to download inputs or to start the
		// command) are tainted, so that they are not written to
		// the evaluation cache, and subsequent builds run the
		// action again, regardless of the failure declaration.
		// This key declares that failures are errors, meaning
		// that non-zero exit codes are tainted as well.
		for name, tc := range map[string]struct {
			workerResult     model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]
			expectedCode     codes.Code
			expectedExitCode int64
			expectedTaints   int
		}{
			"Success":         {newTestWorkerResult(0, outputs, "1", time.Second), codes.OK, 0, 0},
			"NonZeroExitCode": {newTestWorkerResult(1, outputs, "1", time.Second), codes.OK, 1, 1},
			"Timeout":         {newTestFailedWorkerResult(status.New(codes.DeadlineExceeded, "Command execution timed out"), outputs), codes.DeadlineExceeded, 0, 1},
			"InputsMissing":   {newTestFailedWorkerResult(status.New(codes.NotFound, "Failed to read action"), outputs), codes.NotFound, 0, 1},
			"StartFailure":    {newTestFailedWorkerResult(status.New(codes.InvalidArgument, "Failed to run command: Executable not found"), outputs), codes.InvalidArgument, 0, 1},
		} {
			t.Run(name, func(t *testing.T) {
				result := readResult(t, computeWithWorkerResult(t, tc.workerResult))
				require.Equal(t, tc.expectedCode, status.FromProto(result.Message.GetStatus().ToProto()).Code())
				require.Equal(t, tc.expectedExitCode, result.Message.GetExitCode())
				require.Equal(t, tc.expectedTaints, taints)
			})
		}
	})

	t.Run("ActionCache", func(t *testing.T) {
		// When an action cache is used, the result that is
		// stored in the cache should also only contain the
		// outcome of the action. A cache hit should yield the
		// same value as running the action.
		actionCache := &fakeActionCache{}
		bctWithCache := newBaseComputerTesterWithActionCache(ctrl, actionCache)
		workerResult := newTestWorkerResult(0, outputs, "1", time.Second)
		valueMiss := computeWithTester(t, bctWithCache, &workerResult)
		require.Len(t, actionCache.results, 1)
		valueHit := computeWithTester(t, bctWithCache, nil)
		valueFresh := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "2", 2*time.Second))

		referenceMiss, err := model_core.FlattenDecodableReference(model_core.Nested(valueMiss, valueMiss.Message.GetResultReference()))
		require.NoError(t, err)
		referenceHit, err := model_core.FlattenDecodableReference(model_core.Nested(valueHit, valueHit.Message.GetResultReference()))
		require.NoError(t, err)
		referenceFresh, err := model_core.FlattenDecodableReference(model_core.Nested(valueFresh, valueFresh.Message.GetResultReference()))
		require.NoError(t, err)
		require.Equal(t, referenceMiss.Value.GetLocalReference(), referenceHit.Value.GetLocalReference())
		require.Equal(t, referenceMiss.Value.GetLocalReference(), referenceFresh.Value.GetLocalReference())
		require.Equal(t, referenceMiss.GetDecodingParameters(), referenceHit.GetDecodingParameters())

		for _, cachedResultReference := range actionCache.results {
			require.Equal(t, referenceMiss.Value.GetLocalReference(), cachedResultReference.Value.GetLocalReference())
			cachedResult, err := actionEncoders.Readers.CommandResult.ReadObject(ctx, cachedResultReference)
			require.NoError(t, err)
			require.Empty(t, cachedResult.Message.GetWorkerId().ToSlice())
			require.Empty(t, cachedResult.Message.GetAuxiliaryMetadata().ToSlice())
			require.Empty(t, cachedResult.Message.GetLogTimings().ToSlice())
		}
	})

	t.Run("ActionCacheNeverStoresIncompleteResults", func(t *testing.T) {
		// Results of actions that did not run to completion
		// say more about the worker than about the action.
		// They should be returned to the caller, but not be
		// stored in the action cache, so that running the
		// action again executes it once more.
		for name, tc := range map[string]struct {
			workerResult model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]
			expectedCode codes.Code
		}{
			"Timeout":       {newTestFailedWorkerResult(status.New(codes.DeadlineExceeded, "Command execution timed out"), outputs), codes.DeadlineExceeded},
			"InputsMissing": {newTestFailedWorkerResult(status.New(codes.NotFound, "Failed to read action"), outputs), codes.NotFound},
			"StartFailure":  {newTestFailedWorkerResult(status.New(codes.InvalidArgument, "Failed to run command: Executable not found"), outputs), codes.InvalidArgument},
		} {
			for _, failureDeclaration := range []model_analysis_pb.FailureDeclaration{
				model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR,
				model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA,
				model_analysis_pb.FailureDeclaration_TEST,
			} {
				t.Run(name+"/"+failureDeclaration.String(), func(t *testing.T) {
					actionCache := &fakeActionCache{}
					bctWithCache := newBaseComputerTesterWithActionCache(ctrl, actionCache)
					key := newKey(failureDeclaration)
					value1 := computeWithKey(t, bctWithCache, key, &tc.workerResult)
					require.Empty(t, actionCache.results)
					value2 := computeWithKey(t, bctWithCache, key, &tc.workerResult)
					require.Empty(t, actionCache.results)
					require.Equal(t, value1.Message.Raw(), value2.Message.Raw())
					require.Equal(t, tc.expectedCode, status.FromProto(readResult(t, value1).Message.GetStatus().ToProto()).Code())
				})
			}
		}
	})

	t.Run("ActionCacheCommandFailures", func(t *testing.T) {
		// Results of commands that ran to completion with a
		// non-zero exit code are stored in the action cache,
		// together with the exit code. Whether a recorded
		// failure is returned or the action is run again
		// depends on the failure declaration and on what the
		// client requested.
		failure := newTestWorkerResult(1, outputs, "1", time.Second)
		success := newTestWorkerResult(0, outputs, "2", 2*time.Second)
		getCachedExitCodes := func(actionCache *fakeActionCache) []int64 {
			var exitCodes []int64
			for _, exitCode := range actionCache.exitCodes {
				exitCodes = append(exitCodes, exitCode)
			}
			return exitCodes
		}
		for _, tc := range []struct {
			name               string
			failureDeclaration model_analysis_pb.FailureDeclaration
			cachedFailures     *model_evaluation_pb.Action_CachedFailuresBuilder
			expectRerun        bool
		}{
			// By default, failures of build actions (e.g.,
			// compilation errors) are returned, while
			// failures of tests are run again.
			{"BuildActionDefault", model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, &model_evaluation_pb.Action_CachedFailuresBuilder{}, false},
			{"TestDefault", model_analysis_pb.FailureDeclaration_TEST, &model_evaluation_pb.Action_CachedFailuresBuilder{}, true},
			// The client may override this.
			{"BuildActionRerun", model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetOtherActions(model_evaluation_pb.Action_CachedFailures_RERUN), true},
			{"TestAccept", model_analysis_pb.FailureDeclaration_TEST, (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetTests(model_evaluation_pb.Action_CachedFailures_ACCEPT), false},
			// Overrides apply to their own kind only.
			{"BuildActionTestsRerun", model_analysis_pb.FailureDeclaration_FAILURE_IS_ERROR, (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetTests(model_evaluation_pb.Action_CachedFailures_RERUN), false},
			{"TestOtherActionsAccept", model_analysis_pb.FailureDeclaration_TEST, (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetOtherActions(model_evaluation_pb.Action_CachedFailures_ACCEPT), true},
			// A non-zero exit code is data for these, and is
			// always returned.
			{"ExitCodeIsData", model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA, (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetTests(model_evaluation_pb.Action_CachedFailures_RERUN).SetOtherActions(model_evaluation_pb.Action_CachedFailures_RERUN), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				actionCache := &fakeActionCache{}
				bctWithCache := newBaseComputerTesterWithCachedFailures(ctrl, actionCache, protorecord.ToView(tc.cachedFailures.Build()))
				key := newKey(tc.failureDeclaration)
				valueFailure := computeWithKey(t, bctWithCache, key, &failure)
				require.Equal(t, []int64{1}, getCachedExitCodes(actionCache))

				if !tc.expectRerun {
					// The recorded failure is returned
					// without running the action.
					valueHit := computeWithKey(t, bctWithCache, key, nil)
					require.Equal(t, valueFailure.Message.Raw(), valueHit.Message.Raw())
					return
				}

				// The action is run again. A failure does not
				// replace the recorded one, while a success
				// does. Subsequent runs then obtain the
				// success from the cache.
				computeWithKey(t, bctWithCache, key, &failure)
				require.Equal(t, []int64{1}, getCachedExitCodes(actionCache))
				valueSuccess := computeWithKey(t, bctWithCache, key, &success)
				require.Equal(t, int64(0), readResult(t, valueSuccess).Message.GetExitCode())
				require.Equal(t, []int64{0}, getCachedExitCodes(actionCache))
				valueHit := computeWithKey(t, bctWithCache, key, nil)
				require.Equal(t, valueSuccess.Message.Raw(), valueHit.Message.Raw())
			})
		}
	})
}

// fakeActionCache is a simple in-memory implementation of ActionCache,
// keyed by the reference of the action.
type fakeActionCache struct {
	results   map[object.LocalReference]model_core.Decodable[model_core.CreatedObjectTree]
	exitCodes map[object.LocalReference]int64
}

func (ac *fakeActionCache) GetActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *model_executewithstorage.Action[model_core.CreatedObjectTree], actionAdditionalData *encryptedaction_pb.Action_AdditionalData) (*model_core.Decodable[model_core.CreatedObjectTree], int64, bool, error) {
	resultReference, ok := ac.results[action.Reference.Value.GetLocalReference()]
	if !ok {
		return nil, 0, false, nil
	}
	return &resultReference, ac.exitCodes[action.Reference.Value.GetLocalReference()], true, nil
}

func (ac *fakeActionCache) UpdateActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *model_executewithstorage.Action[model_core.CreatedObjectTree], actionAdditionalData *encryptedaction_pb.Action_AdditionalData, resultReference *model_core.Decodable[model_core.CreatedObjectTree], exitCode int64) error {
	if ac.results == nil {
		ac.results = map[object.LocalReference]model_core.Decodable[model_core.CreatedObjectTree]{}
		ac.exitCodes = map[object.LocalReference]int64{}
	}
	ac.results[action.Reference.Value.GetLocalReference()] = *resultReference
	ac.exitCodes[action.Reference.Value.GetLocalReference()] = exitCode
	return nil
}

var _ model_analysis.RawActionResultEnvironmentForTesting = (*MockRawActionResultEnvironmentForTesting)(nil)
