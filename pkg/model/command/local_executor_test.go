package command_test

import (
	"bytes"
	"context"
	"os"
	"sort"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
			buildDirectory, _ = child.GetPair()
			return nil
		})
	topLevelDirectory.EXPECT().RemoveChild(gomock.Any())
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
