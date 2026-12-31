package command_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/credentials/endpoint"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/jobserver"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_filesystem_virtual "bonanza.build/pkg/model/filesystem/virtual"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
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
	"github.com/buildbarn/go-cdc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"go.uber.org/mock/gomock"
)

// capturingUploader is an uploader of DAGs that stores all objects in a
// map. It requests the contents of every object, just like an uploader
// would if storage does not contain any of them yet.
type capturingUploader struct {
	dag.Uploader[object.InstanceName, object.GlobalReference]
	objects map[object.LocalReference]*object.Contents
}

func (u capturingUploader) UploadDAG(ctx context.Context, rootReference object.GlobalReference, rootObjectContentsWalker dag.ObjectContentsWalker) error {
	walkers := []dag.ObjectContentsWalker{rootObjectContentsWalker}
	for len(walkers) > 0 {
		contents, children, err := walkers[0].GetContents(ctx)
		if err != nil {
			return err
		}
		u.objects[contents.GetLocalReference()] = contents
		walkers = append(walkers[1:], children...)
	}
	return nil
}

func TestLocalExecutorModifiedInputFile(t *testing.T) {
	// If a command modifies an input file, the parts that are left
	// unmodified are not copied to the worker. Uploading the result
	// should be capable of reading them from storage.
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	// Create an action that captures its full input root, which
	// consists of a single file.
	storedObjects := map[object.LocalReference]*object.Contents{}
	capturer := model_core.CreatedObjectCapturerFunc[model_core.NoopReferenceMetadata](
		func(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
			storedObjects[createdObject.GetLocalReference()] = createdObject.Contents
			return model_core.NoopReferenceMetadata{}, nil
		},
	)
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)
	chunkingParameters := (&model_chunking_pb.ParametersBuilder{}).
		SetMinimumSizeBytes(1 << 16).
		SetHorizonSizeBytes(1 << 19).
		Build()
	fileCreationParameters := (&model_filesystem_pb.FileCreationParametersBuilder{}).
		SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
		SetChunkParameters(chunkingParameters).
		SetFileContentsListParameters(chunkingParameters).
		Build()

	originalContents := bytes.Repeat([]byte("Hello"), 1000)
	fileContents, err := model_filesystem.CreateFileMerkleTree(
		ctx,
		util.Must(model_filesystem.NewFileCreationParameters(
			protorecord.ToView(fileCreationParameters),
			object.SHA256V1ReferenceFormat,
			binaryEncoderFactory,
		)),
		cdc.NewBytesPeeker(originalContents),
		model_filesystem.NewSimpleFileMerkleTreeCapturer(capturer),
	)
	require.NoError(t, err)
	inputRoot, err := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](
		object.SHA256V1ReferenceFormat,
		encoder,
	).WriteObject(ctx, capturer, model_core.NewPatchedMessage(
		(&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
			SetElements(protorecord.BuildRepeatedMessage(
				(&model_filesystem_pb.DirectoryEntryBuilder{}).
					SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).
						SetNode((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
							SetName("file").
							SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).
								SetContents(fileContents.Message).Build()).Build()).Build()).Build(),
			)).
			Build(),
		fileContents.Patcher,
	))
	require.NoError(t, err)
	command, err := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.CommandView](
		object.SHA256V1ReferenceFormat,
		encoder,
	).WriteObject(ctx, capturer, model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
		(&model_command_pb.CommandBuilder{}).
			SetDirectoryCreationParameters((&model_filesystem_pb.DirectoryCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
				SetDirectoriesParameters(chunkingParameters).
				Build()).
			SetFileCreationParameters(fileCreationParameters).
			SetOutputPathPattern((&model_core_spill_pb.SpillableBuilder[model_command_pb.CommandView, model_command_pb.PathPatternView]{}).
				SetInline((&model_command_pb.PathPatternBuilder{}).Build()).
				Build()).
			SetNeedsWritableInputFiles(true).
			Build(),
	))
	require.NoError(t, err)
	action, err := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_command_pb.ActionView](
		object.SHA256V1ReferenceFormat,
		encoder,
	).CreateObject(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_command_pb.ActionView] {
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(command).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).
				SetReference(patcher.AddDecodableReference(inputRoot).Build()).
				Build()).
			Build()
	}))
	require.NoError(t, err)
	storedObjects[action.Value.GetLocalReference()] = action.Value.Contents

	namespace := object.Namespace{
		InstanceName:    util.Must(object.NewInstanceName("hello")),
		ReferenceFormat: object.SHA256V1ReferenceFormat,
	}
	objectDownloader := NewMockDownloaderForTesting(ctrl)
	objectDownloader.EXPECT().DownloadObject(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
			contents, ok := storedObjects[reference.LocalReference]
			if !ok {
				return nil, status.Error(codes.NotFound, "Object does not exist")
			}
			return contents, nil
		}).
		AnyTimes()

	// Let the command replace the final byte of the file.
	topLevelDirectory := NewMockTopLevelDirectory(ctrl)
	var buildDirectory virtual.Directory
	topLevelDirectory.EXPECT().AddChild(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, name path.Component, child virtual.DirectoryChild) error {
			// The build directory is attached first,
			// followed by the server logs directory.
			if buildDirectory == nil {
				buildDirectory, _ = child.GetPair()
			}
			return nil
		}).
		Times(2)
	topLevelDirectory.EXPECT().RemoveChild(gomock.Any()).Times(2)
	runner := NewMockRunnerClient(ctrl)
	runner.EXPECT().Run(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, request *runner_pb.RunRequest, opts ...grpc.CallOption) (*runner_pb.RunResponse, error) {
			var attributes virtual.Attributes
			inputRoot, s := buildDirectory.VirtualLookup(ctx, path.MustNewComponent("root"), 0, &attributes)
			require.Equal(t, virtual.StatusOK, s)
			inputRootDirectory, _ := inputRoot.GetPair()
			file, _, _, s := inputRootDirectory.VirtualOpenChild(
				ctx,
				path.MustNewComponent("file"),
				virtual.ShareMaskWrite,
				/* createAttributes = */ nil,
				&virtual.OpenExistingOptions{},
				0,
				&attributes,
			)
			require.Equal(t, virtual.StatusOK, s)
			defer file.VirtualClose(virtual.ShareMaskWrite)
			_, s = file.VirtualWrite(ctx, []byte("!"), uint64(len(originalContents)-1))
			require.Equal(t, virtual.StatusOK, s)
			return &runner_pb.RunResponse{}, nil
		})

	dagUploader := capturingUploader{objects: map[object.LocalReference]*object.Contents{}}
	blockDevice, err := os.CreateTemp(t.TempDir(), "blockdevice")
	require.NoError(t, err)
	defer blockDevice.Close()
	handleAllocator := virtual.NewFUSEHandleAllocator(random.FastThreadSafeGenerator)
	defaultAttributesSetter := func(requested virtual.AttributesMask, attributes *virtual.Attributes) {}
	executor := model_command.NewLocalExecutor(
		objectDownloader,
		/* objectStoreSemaphore = */ semaphore.NewWeighted(1),
		/* parsedObjectPool = */ nil,
		dagUploader,
		/* objectContentsWalkerSemaphore = */ semaphore.NewWeighted(1),
		topLevelDirectory,
		handleAllocator,
		pool.NewBlockDeviceBackedFilePool(blockDevice, pool.NewBitmapSectorAllocator(100), 512),
		virtual.NewHandleAllocatingSymlinkFactory(
			virtual.NewBaseSymlinkFactory(defaultAttributesSetter),
			handleAllocator.New(),
			path.LocalFormat,
		),
		sort.Sort,
		/* hiddenFilesMatcher = */ func(s string) bool { return false },
		runner,
		clock.SystemClock,
		uuid.NewRandom,
		/* maximumWritableFileUploadDelay = */ time.Minute,
		/* environmentVariables = */ nil,
		defaultAttributesSetter,
		/* maximumExecutionTimeoutCompensation = */ time.Minute,
		/* workerID = */ nil,
		binaryEncoderFactory,
		endpoint.UnavailableFactory,
		/* jobserverPool = */ nil,
		/* mountPath = */ "",
	)

	actionReference := model_core.CopyDecodable(action, action.Value.GetLocalReference())
	_, _, result, err := executor.Execute(
		ctx,
		&model_executewithstorage.NamespacedAction{
			Namespace: namespace,
			Action: model_executewithstorage.Action[object.LocalReference]{
				Reference: &actionReference,
				Type:      util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type())),
			},
		},
		/* executionTimeout = */ time.Minute,
		make(chan *model_core.Decodable[object.LocalReference], 1),
	)
	require.NoError(t, err)
	require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, result)

	// The chunk of the modified file should have been uploaded.
	modifiedContents := append(originalContents[:len(originalContents)-1:len(originalContents)-1], '!')
	uploadedModifiedFile := false
	for _, contents := range dagUploader.objects {
		uploadedModifiedFile = uploadedModifiedFile || bytes.Contains(contents.GetPayload(), modifiedContents)
	}
	require.True(t, uploadedModifiedFile)
}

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
		endpoint.UnavailableFactory,
		/* jobserverPool = */ nil,
		/* mountPath = */ "",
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
		topLevelDirectory.EXPECT().AddChild(gomock.Any(), gomock.Any(), gomock.Any()).Times(2)
		topLevelDirectory.EXPECT().RemoveChild(gomock.Any()).Times(2)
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
	topLevelDirectory *model_filesystem_virtual.WorkerTopLevelDirectory
	action            *model_executewithstorage.NamespacedAction
	runner            *fakeRunner
	executor          remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]]
}

func newLocalExecutorTester(t *testing.T, jobserverPool *jobserver.Pool, mountPath string) *localExecutorTester {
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
			clock.SystemClock,
			uuid.NewRandom,
			/* maximumWritableFileUploadDelay = */ time.Minute,
			/* environmentVariables = */ nil,
			defaultAttributesSetter,
			/* maximumExecutionTimeoutCompensation = */ time.Minute,
			/* workerID = */ nil,
			model_encoding.NewBinaryEncoderFactory(true),
			endpoint.UnavailableFactory,
			jobserverPool,
			mountPath,
		),
	}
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
		et := newLocalExecutorTester(t /* jobserverPool = */, nil /* mountPath = */, "")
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
		et := newLocalExecutorTester(t /* jobserverPool = */, nil /* mountPath = */, "")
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
			et := newLocalExecutorTester(t /* jobserverPool = */, nil /* mountPath = */, "")
			et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
				return nil, runErr
			}
			_, _, _, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
			testutil.RequireEqualStatus(t, util.StatusWrap(runErr, "Failed to run command"), err)
		}
	})

	t.Run("Jobserver", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Jobservers are not supported on this platform")
		}

		// All commands should be told how to access the
		// jobserver. As the virtual file system is not mounted,
		// create the file through which it is accessed.
		mountPath := t.TempDir()
		jobserverPath := filepath.Join(mountPath, stableInputRootPathUUID, "jobserver")
		require.NoError(t, os.MkdirAll(jobserverPath, 0o777))
		require.NoError(t, os.WriteFile(filepath.Join(jobserverPath, "fifo"), nil, 0o666))
		et := newLocalExecutorTester(t, jobserver.NewPool(4, time.Second), mountPath)
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			testutil.RequireEqualProto(t, &runner_pb.StringTemplate{
				Prefix: "-j4 --jobserver-auth=fifo:",
				Parts: []*runner_pb.StringTemplate_Part{{
					Directive: &runner_pb.StringTemplate_Part_BuildDirectoryAbsolutePath{
						BuildDirectoryAbsolutePath: &emptypb.Empty{},
					},
					Suffix: "/" + stableInputRootPathUUID + "/jobserver/fifo",
				}},
			}, request.EnvironmentVariables["MAKEFLAGS"])
			return nil, status.Error(codes.InvalidArgument, "Insufficient number of command arguments")
		}
		_, _, resultCode, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_FAILED, resultCode)
	})

	t.Run("JobserverFailureIsNotReportedInResult", func(t *testing.T) {
		// Being unable to access the jobserver is caused by the
		// worker, meaning that it should not end up in the cache.
		et := newLocalExecutorTester(t, jobserver.NewPool(4, time.Second), t.TempDir())
		et.runner.run = func(ctx context.Context, request *runner_pb.RunRequest) (*runner_pb.RunResponse, error) {
			t.Error("Command should not be run")
			return nil, status.Error(codes.Internal, "Unexpected call")
		}
		_, _, _, err := et.executor.Execute(ctx, et.action, time.Hour, nil)
		require.ErrorContains(t, err, "Failed to provide access to jobserver")
	})
}
