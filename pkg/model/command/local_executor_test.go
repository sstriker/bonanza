package command_test

import (
	"context"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_filesystem_virtual "bonanza.build/pkg/model/filesystem/virtual"
	model_parser "bonanza.build/pkg/model/parser"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	pool_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/configuration/filesystem"
	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	blockdevice_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const stableInputRootPathUUID = "0ff0e1b0-4c9d-4c8b-9d5e-0d3a3f0f6b0c"

// fakeStorage is a simple object store that keeps all objects in
// memory.
type fakeStorage struct {
	dag.Uploader[object.InstanceName, object.GlobalReference]

	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
}

func (s *fakeStorage) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if contents, ok := s.objects[reference.LocalReference]; ok {
		return contents, nil
	}
	return nil, status.Error(codes.NotFound, "Object not found")
}

func (s *fakeStorage) UploadDAG(ctx context.Context, rootReference object.GlobalReference, rootObjectContentsWalker dag.ObjectContentsWalker) error {
	contents, children, err := rootObjectContentsWalker.GetContents(ctx)
	if err != nil {
		return err
	}
	for _, child := range children {
		child.Discard()
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.objects[rootReference.LocalReference] = contents
	return nil
}

// fakeRunner is a runner whose behavior is determined by a callback.
type fakeRunner struct {
	runner_pb.RunnerClient

	run func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error)
}

func (r *fakeRunner) Run(ctx context.Context, request *runner_pb.RunRequest, opts ...grpc.CallOption) (*runner_pb.RunResponse, error) {
	return r.run(ctx, request)
}

// localExecutorTester allows running a single action that requires a
// stable input root path using a fake runner.
type localExecutorTester struct {
	storage           *fakeStorage
	commandReference  object.LocalReference
	topLevelDirectory *model_filesystem_virtual.WorkerTopLevelDirectory
	action            *model_executewithstorage.NamespacedAction
	runner            *fakeRunner
	executor          remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]]
}

func newLocalExecutorTester(t *testing.T, clock clock.Clock) *localExecutorTester {
	// Create an action that has a command, but no input root.
	storage := &fakeStorage{objects: map[object.LocalReference]*object.Contents{}}
	referenceFormat := object.SHA256V1ReferenceFormat
	encoder := util.Must(model_encoding.NewBinaryEncoderFactory(true).NewDeterministicBinaryEncoder(
		protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]{},
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	))
	chunkingParameters := (&model_chunking_pb.ParametersBuilder{}).
		SetMinimumSizeBytes(1 << 12).
		SetHorizonSizeBytes(8 << 12).
		Build()
	command := util.Must(model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.CommandView](referenceFormat, encoder).CreateObject(
		model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
			(&model_command_pb.CommandBuilder{}).
				SetDirectoryCreationParameters((&model_filesystem_pb.DirectoryCreationParametersBuilder{}).
					SetAccess((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
					SetDirectoriesParameters(chunkingParameters).
					Build()).
				SetFileCreationParameters((&model_filesystem_pb.FileCreationParametersBuilder{}).
					SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
					SetChunkParameters(chunkingParameters).
					SetFileContentsListParameters(chunkingParameters).
					Build()).
				SetStableInputRootPathUuid(stableInputRootPathUUID).
				Build(),
		),
	))
	storage.objects[command.Value.GetLocalReference()] = command.Value.Contents
	action := util.Must(model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.ActionView](referenceFormat, encoder).CreateObject(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_command_pb.ActionView] {
			return (&model_command_pb.ActionBuilder{}).
				SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(
					command,
					model_core.MetadataEntry[model_core.NoopReferenceMetadata]{LocalReference: command.Value.GetLocalReference()},
				)).Build()).
				Build()
		}),
	))
	storage.objects[action.Value.GetLocalReference()] = action.Value.Contents
	actionReference := model_core.CopyDecodable(action, action.Value.GetLocalReference())

	filePool, err := pool.NewFilePoolFromConfiguration(&pool_pb.FilePoolConfiguration{
		Backend: &pool_pb.FilePoolConfiguration_BlockDevice{
			BlockDevice: &blockdevice_pb.Configuration{
				Source: &blockdevice_pb.Configuration_File{
					File: &blockdevice_pb.FileConfiguration{
						Path:      filepath.Join(t.TempDir(), "file_pool"),
						SizeBytes: 1 << 20,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	defaultAttributesSetter := func(requested virtual.AttributesMask, attributes *virtual.Attributes) {}
	handleAllocator := virtual.NewFUSEHandleAllocator(random.CryptoThreadSafeGenerator)
	topLevelDirectory := model_filesystem_virtual.NewWorkerTopLevelDirectory(handleAllocator.New())
	runner := &fakeRunner{}
	return &localExecutorTester{
		storage:           storage,
		commandReference:  command.Value.GetLocalReference(),
		topLevelDirectory: topLevelDirectory,
		action: &model_executewithstorage.NamespacedAction{
			Namespace: object.Namespace{ReferenceFormat: referenceFormat},
			Action: model_executewithstorage.Action[object.LocalReference]{
				Reference: &actionReference,
				Type:      util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type())),
			},
		},
		runner: runner,
		executor: model_command.NewLocalExecutor(
			storage,
			semaphore.NewWeighted(1),
			model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1000, 1<<20),
			storage,
			semaphore.NewWeighted(1),
			topLevelDirectory,
			handleAllocator,
			filePool,
			virtual.NewHandleAllocatingSymlinkFactory(
				virtual.NewBaseSymlinkFactory(defaultAttributesSetter),
				handleAllocator.New(),
				path.UNIXFormat,
			),
			sort.Sort,
			/* hiddenFilesMatcher = */ func(string) bool { return false },
			runner,
			clock,
			uuid.NewRandom,
			/* maximumWritableFileUploadDelay = */ time.Minute,
			/* environmentVariables = */ nil,
			defaultAttributesSetter,
			/* maximumExecutionTimeoutCompensation = */ time.Minute,
			/* workerID = */ nil,
			model_encoding.NewBinaryEncoderFactory(true),
			/* jobserverPool = */ nil,
			/* mountPath = */ "",
			/* credentialEndpointFactory = */ nil,
		),
	}
}

// getResult returns the Result message that the executor stored in
// storage.
func (et *localExecutorTester) getResult(t *testing.T, resultReference *model_core.Decodable[object.LocalReference]) model_command_pb.ResultView {
	require.NotNil(t, resultReference)
	et.storage.lock.Lock()
	resultContents, ok := et.storage.objects[resultReference.Value]
	et.storage.lock.Unlock()
	require.True(t, ok, "Result was not uploaded")
	result, err := model_core.NewViewUnmarshaler[model_command_pb.ResultView]().Unmarshal(resultContents.GetPayload(), resultContents.GetDegree())
	require.NoError(t, err)
	return result
}

// lookupTopLevel returns whether a directory is present in the
// top-level directory.
func (et *localExecutorTester) lookupTopLevel(name string) (virtual.Directory, bool) {
	var attributes virtual.Attributes
	child, s := et.topLevelDirectory.VirtualLookup(context.Background(), path.MustNewComponent(name), 0, &attributes)
	if s != virtual.StatusOK {
		return nil, false
	}
	directory, _ := child.GetPair()
	return directory, true
}

func TestLocalExecutor(t *testing.T) {
	ctx := context.Background()

	t.Run("CancelationWaitsForCommand", func(t *testing.T) {
		// When an action is canceled, the call to the runner
		// returns immediately, even though the command is still
		// running. Because the build directory may be reused by
		// the next action, it must remain attached until the
		// command has terminated.
		et := newLocalExecutorTester(t, clock.SystemClock)
		executeCtx, cancel := context.WithCancel(ctx)
		var logsDirectoryName string
		var stdout virtual.Leaf
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			require.Equal(t, stableInputRootPathUUID+"/root", request.InputRootDirectory)

			// Logs should not be stored under the stable
			// name, so that the runner can't create them in
			// the build directory of another action.
			logsDirectoryName = request.ServerLogsDirectory
			require.NotContains(t, logsDirectoryName, stableInputRootPathUUID)
			require.Equal(t, logsDirectoryName+"/stdout", request.StdoutPath)
			require.Equal(t, logsDirectoryName+"/stderr", request.StderrPath)

			logsDirectory, ok := et.lookupTopLevel(logsDirectoryName)
			require.True(t, ok)
			var attributes virtual.Attributes
			var s virtual.Status
			stdout, _, _, s = logsDirectory.VirtualOpenChild(
				ctx,
				path.MustNewComponent("stdout"),
				virtual.ShareMaskWrite,
				(&virtual.Attributes{}).SetPermissions(virtual.PermissionsRead|virtual.PermissionsWrite),
				/* existingOptions = */ nil,
				/* requested = */ 0,
				&attributes,
			)
			require.Equal(t, virtual.StatusOK, s)

			cancel()
			return nil, status.Error(codes.Canceled, "context canceled")
		}

		done := make(chan error, 1)
		go func() {
			_, _, _, err := et.executor.Execute(executeCtx, et.action, time.Hour, nil)
			done <- err
		}()

		select {
		case <-done:
			t.Fatal("Execution completed while the command was still running")
		case <-time.After(100 * time.Millisecond):
		}
		_, ok := et.lookupTopLevel(stableInputRootPathUUID)
		require.True(t, ok)
		_, ok = et.lookupTopLevel(logsDirectoryName)
		require.False(t, ok, "Runner is still able to create logs, and thereby launch the command")

		stdout.VirtualClose(virtual.ShareMaskWrite)
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), <-done)
		_, ok = et.lookupTopLevel(stableInputRootPathUUID)
		require.False(t, ok)
	})

	t.Run("InvalidCommandIsReportedInResult", func(t *testing.T) {
		// Errors that are caused by the action should be part of
		// its result, so that they are cached.
		et := newLocalExecutorTester(t, clock.SystemClock)
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "Insufficient number of command arguments")
		}
		result, _, resultCode, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_FAILED, resultCode)
	})

	t.Run("WorkerErrorIsNotReportedInResult", func(t *testing.T) {
		// Errors that are caused by the worker should not end
		// up in the cache. The action may succeed if it is run
		// again.
		for _, runErr := range []error{
			status.Error(codes.Unknown, "Failed to open stdout path: file exists"),
			status.Error(codes.Internal, "Failed to start process: too many open files"),
			status.Error(codes.Unavailable, "connection refused"),
			status.Error(codes.ResourceExhausted, "No free sectors available"),
		} {
			et := newLocalExecutorTester(t, clock.SystemClock)
			et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
				return nil, runErr
			}
			_, _, _, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
			testutil.RequireEqualStatus(t, util.StatusWrap(runErr, "Failed to run command"), err)
		}
	})
}

func TestLocalExecutorExecutionTimings(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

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

	t.Run("Success", func(t *testing.T) {
		et := newLocalExecutorTester(t, clock)
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			return &runner_pb.RunResponse{ExitCode: 0}, nil
		}

		resultReference, virtualExecutionDuration, resultCode, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		result := et.getResult(t, resultReference)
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
		et := newLocalExecutorTester(t, clock)
		delete(et.storage.objects, et.commandReference)
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			t.Fatal("Command should not be run")
			return nil, nil
		}

		resultReference, _, resultCode, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_FAILED, resultCode)
		result := et.getResult(t, resultReference)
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
