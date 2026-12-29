package command_test

import (
	"context"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var testActionCreator = model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.ActionView](
	object.SHA256V1ReferenceFormat,
	model_encoding.NewChainedDeterministicBinaryEncoder(nil),
)

var testCommandCreator = model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.CommandView](
	object.SHA256V1ReferenceFormat,
	model_encoding.NewChainedDeterministicBinaryEncoder(nil),
)

// newTestAction stores an action whose command has no arguments,
// inputs or outputs, and returns the action and the command.
func newTestAction(t *testing.T, workingDirectory string) (model_core.Decodable[model_core.CreatedObject[model_core.NoopReferenceMetadata]], model_core.Decodable[model_core.CreatedObject[model_core.NoopReferenceMetadata]]) {
	command, err := testCommandCreator.CreateObject(model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
		(&model_command_pb.CommandBuilder{}).
			SetDirectoryCreationParameters((&model_filesystem_pb.DirectoryCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
				SetDirectoriesParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1024).
					SetHorizonSizeBytes(8 * 1024).Build()).Build()).
			SetFileCreationParameters((&model_filesystem_pb.FileCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
				SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1 << 16).
					SetHorizonSizeBytes(1 << 19).Build()).
				SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1 << 12).
					SetHorizonSizeBytes(8 << 12).Build()).Build()).
			SetWorkingDirectory(workingDirectory).
			Build(),
	))
	require.NoError(t, err)
	action, err := testActionCreator.CreateObject(model_core.BuildPatched(model_core.MustBuildPatchedMessage(
		func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) *model_command_pb.ActionBuilder {
			return (&model_command_pb.ActionBuilder{}).
				SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(
					command,
					model_core.MetadataEntry[model_core.NoopReferenceMetadata]{LocalReference: command.Value.GetLocalReference()},
				)).Build())
		},
	)))
	require.NoError(t, err)
	return action, command
}

func TestLocalExecutorExecutionTimings(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	objectDownloader := NewMockDownloaderForTesting(ctrl)
	expectStoredObject := func(o model_core.Decodable[model_core.CreatedObject[model_core.NoopReferenceMetadata]]) {
		objectDownloader.EXPECT().DownloadObject(gomock.Any(), object.GlobalReference{LocalReference: o.Value.GetLocalReference()}).
			Return(o.Value.Contents, nil).AnyTimes()
	}

	// Let every reading of the clock advance it by a second, so
	// that every phase has a non-zero duration.
	var nowSeconds atomic.Int64
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time {
		return time.Unix(1000+nowSeconds.Add(1), 0)
	}).AnyTimes()
	clock.EXPECT().NewContextWithTimeout(gomock.Any(), gomock.Any()).DoAndReturn(
		func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
			return context.WithCancel(parent)
		},
	).AnyTimes()
	timer := NewMockTimer(ctrl)
	timer.EXPECT().Stop().Return(true).AnyTimes()
	clock.EXPECT().NewTimer(gomock.Any()).Return(timer, nil).AnyTimes()

	topLevelDirectory := NewMockTopLevelDirectory(ctrl)
	runner := NewMockRunnerClient(ctrl)
	dagUploader := NewMockUploaderForTesting(ctrl)
	handleAllocator := virtual.NewNFSHandleAllocator(random.NewFastSingleThreadedGenerator())
	defaultAttributesSetter := func(requested virtual.AttributesMask, attributes *virtual.Attributes) {}
	executor := model_command.NewLocalExecutor(
		objectDownloader,
		semaphore.NewWeighted(1),
		/* parsedObjectPool = */ nil,
		dagUploader,
		semaphore.NewWeighted(1),
		topLevelDirectory,
		handleAllocator,
		pool.EmptyFilePool,
		virtual.NewHandleAllocatingSymlinkFactory(
			virtual.NewBaseSymlinkFactory(defaultAttributesSetter),
			handleAllocator.New(),
			path.LocalFormat,
		),
		sort.Sort,
		func(string) bool { return false },
		runner,
		clock,
		func() (uuid.UUID, error) { return uuid.MustParse("6e2f4c1a-0b3d-4c5e-8f7a-9b0c1d2e3f40"), nil },
		/* maximumWritableFileUploadDelay = */ time.Minute,
		/* environmentVariables = */ nil,
		defaultAttributesSetter,
		/* maximumExecutionTimeoutCompensation = */ time.Hour,
		/* workerID = */ nil,
		model_encoding.NewBinaryEncoderFactory(true),
	)

	// execute runs an action and returns the Result it uploaded.
	execute := func(t *testing.T, action model_core.Decodable[model_core.CreatedObject[model_core.NoopReferenceMetadata]]) (model_command_pb.ResultView, time.Duration, remoteworker_pb.CurrentState_Completed_Result) {
		var resultContents *object.Contents
		dagUploader.EXPECT().UploadDAG(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, rootReference object.GlobalReference, rootObjectContentsWalker dag.ObjectContentsWalker) error {
				contents, children, err := rootObjectContentsWalker.GetContents(ctx)
				require.NoError(t, err)
				require.Empty(t, children)
				resultContents = contents
				return nil
			},
		)

		decodableActionReference := model_core.CopyDecodable(action, action.Value.GetLocalReference())
		resultReference, virtualExecutionDuration, resultCode, err := executor.Execute(
			ctx,
			&model_executewithstorage.NamespacedAction{
				Namespace: object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat},
				Action: model_executewithstorage.Action[object.LocalReference]{
					Reference: &decodableActionReference,
					Type:      util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type())),
				},
			},
			time.Hour,
			nil,
		)
		require.NoError(t, err)
		require.Equal(t, resultContents.GetLocalReference(), resultReference.Value)

		result, err := model_core.NewViewUnmarshaler[model_command_pb.ResultView]().Unmarshal(resultContents.GetPayload(), resultContents.GetDegree())
		require.NoError(t, err)
		return result, virtualExecutionDuration, resultCode
	}

	t.Run("Success", func(t *testing.T) {
		action, command := newTestAction(t, "")
		expectStoredObject(action)
		expectStoredObject(command)
		topLevelDirectory.EXPECT().AddChild(gomock.Any(), gomock.Any(), gomock.Any())
		topLevelDirectory.EXPECT().RemoveChild(gomock.Any())
		runner.EXPECT().Run(gomock.Any(), gomock.Any()).Return(&runner_pb.RunResponse{ExitCode: 0}, nil)

		result, virtualExecutionDuration, resultCode := execute(t, action)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.NoError(t, status.ErrorProto(result.GetStatus().ToProto()))

		// The phases should be ordered, and each should take a
		// non-zero amount of time. The virtual execution
		// duration should match the one reported to the
		// scheduler, and lie within the execution phase.
		timings := result.GetExecutionTimings()
		var phaseBoundaries []time.Time
		for _, timestamp := range []interface{ Time() (time.Time, bool) }{
			timings.GetWorkerStartTimestamp(),
			timings.GetExecutionStartTimestamp(),
			timings.GetExecutionCompletedTimestamp(),
			timings.GetOutputsCapturedTimestamp(),
		} {
			boundary, ok := timestamp.Time()
			require.True(t, ok)
			phaseBoundaries = append(phaseBoundaries, boundary)
		}
		for i := 1; i < len(phaseBoundaries); i++ {
			require.True(t, phaseBoundaries[i].After(phaseBoundaries[i-1]), "Phase %d ends before it starts", i)
		}
		require.Equal(t, virtualExecutionDuration, timings.GetVirtualExecutionDuration().ToProto().AsDuration())
		require.Positive(t, virtualExecutionDuration)
		require.LessOrEqual(t, virtualExecutionDuration, phaseBoundaries[2].Sub(phaseBoundaries[1]))
	})

	t.Run("SetupFailed", func(t *testing.T) {
		// If the command can't be read, the command is never
		// run. Only the start of the action should be recorded.
		action, command := newTestAction(t, "missing")
		expectStoredObject(action)
		objectDownloader.EXPECT().DownloadObject(gomock.Any(), object.GlobalReference{LocalReference: command.Value.GetLocalReference()}).
			Return(nil, status.Error(codes.NotFound, "Object not found"))

		result, _, resultCode := execute(t, action)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_FAILED, resultCode)
		require.Equal(t, codes.NotFound, status.FromProto(result.GetStatus().ToProto()).Code())

		timings := result.GetExecutionTimings()
		_, ok := timings.GetWorkerStartTimestamp().Time()
		require.True(t, ok)
		require.False(t, timings.GetExecutionStartTimestamp().IsSet())
		require.False(t, timings.GetExecutionCompletedTimestamp().IsSet())
		require.False(t, timings.GetVirtualExecutionDuration().IsSet())
		require.False(t, timings.GetOutputsCapturedTimestamp().IsSet())
	})
}
