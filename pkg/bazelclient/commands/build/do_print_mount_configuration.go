package build

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strings"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_parser_cfg_pb "bonanza.build/pkg/proto/configuration/model/parser"
	"bonanza.build/pkg/proto/configuration/mount_directory"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	dag_grpc "bonanza.build/pkg/storage/dag/grpc"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	virtual_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/configuration/filesystem/virtual"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	grpc_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/grpc"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

// DoPrintMountConfiguration implements the "print-mount-configuration"
// command. It writes a configuration file for mount_directory to
// standard output, which can be used to access an output of a previous
// build without downloading it in its entirety.
//
// Like "record-build-graphs", the build is identified by the references
// of its action and result. The output must be one that was built at
// the top level (i.e., one that is part of the selected output groups
// of a target matched by the target patterns). Source files cannot be
// mounted, as they are not built.
//
// The resulting configuration contains the keys that are derived from
// --remote_encryption_seed to decrypt directories and files. These do
// not just give access to the output, but to all directories and files
// stored with the same seed. The root directory of the output is
// uploaded to storage as a separate object, which requires write
// access.
func DoPrintMountConfiguration(args *arguments.PrintMountConfigurationCommand, workspacePath, workingDirectoryPath path.Parser) {
	commonFlags := &args.CommonFlags
	logger := logging.NewLoggerFromFlags(commonFlags)
	if len(args.Arguments) != 3 {
		logger.Fatal(formatted.Text("The \"print-mount-configuration\" command requires a build in the form \"action:result\", the canonical label of an output file or directory, and the path at which to create the mount"))
	}
	outcomesLoader := newOutcomesLoader(logger, commonFlags, commands.NewCredentialHelperProviderFromFlags(logger, commonFlags, workspacePath))
	build, err := outcomesLoader.parseStoredBuild(args.Arguments[0])
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid build %#v: %s", args.Arguments[0], err))
	}
	outputLabel, err := label.NewCanonicalLabel(args.Arguments[1])
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid output label %#v: %s", args.Arguments[1], err))
	}
	mountPath, err := resolveMountPath(workingDirectoryPath, path.LocalFormat.NewParser(args.Arguments[2]))
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid mount path %#v: %s", args.Arguments[2], err))
	}
	grpcClientConfiguration, err := commands.NewGRPCClientConfiguration(commonFlags.RemoteCache)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --remote_cache=%#v: %s", commonFlags.RemoteCache, err))
	}
	configuration, outputPath, err := newMountConfiguration(
		context.Background(),
		outcomesLoader,
		build,
		grpcClientConfiguration,
		outputLabel,
		mountPath,
	)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create mount configuration: %s", err))
	}
	data, err := protojson.MarshalOptions{Multiline: true}.Marshal(configuration)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to marshal mount configuration: %s", err))
	}
	if _, err := os.Stdout.Write(append(data, '\n')); err != nil {
		logger.Fatal(formatted.Textf("Failed to write mount configuration: %s", err))
	}
	logger.Info(formatted.Textf("Once mounted, the output can be found at %s", outputPath))
}

// reversibleVoidScopeWalker is a ScopeWalker that accepts both
// relative and absolute paths. Like path.ReversibleVoidComponentWalker,
// it reports all directories as being reversible, so that ".."
// components are removed lexically, like filepath.Abs() does.
type reversibleVoidScopeWalker struct{}

func (reversibleVoidScopeWalker) OnAbsolute() (path.ComponentWalker, error) {
	return path.ReversibleVoidComponentWalker, nil
}

func (reversibleVoidScopeWalker) OnDriveLetter(drive rune) (path.ComponentWalker, error) {
	return path.ReversibleVoidComponentWalker, nil
}

func (reversibleVoidScopeWalker) OnRelative() (path.ComponentWalker, error) {
	return path.ReversibleVoidComponentWalker, nil
}

func (reversibleVoidScopeWalker) OnShare(server, share string) (path.ComponentWalker, error) {
	return path.ReversibleVoidComponentWalker, nil
}

// resolveMountPath resolves the path at which the mount is created
// relative to the working directory, and returns it as a sequence of
// pathname components relative to the root directory.
func resolveMountPath(workingDirectoryPath, mountPath path.Parser) (path.ComponentPath, error) {
	// Resolve the working directory, followed by the mount path.
	// Joining adds a trailing slash to the working directory, so
	// that all of its components are treated as directories.
	workingDirectoryBuilder, scopeWalker := path.EmptyBuilder.Join(path.NewAbsoluteScopeWalker(path.VoidComponentWalker))
	if err := path.Resolve(workingDirectoryPath, scopeWalker); err != nil {
		return nil, util.StatusWrap(err, "Failed to resolve working directory path")
	}
	workingDirectoryBuilder, _ = workingDirectoryBuilder.Join(path.VoidScopeWalker)
	mountPathBuilder, scopeWalker := path.EmptyBuilder.Join(path.NewAbsoluteScopeWalker(path.ReversibleVoidComponentWalker))
	if err := path.Resolve(workingDirectoryBuilder, scopeWalker); err != nil {
		return nil, err
	}
	mountPathBuilder, scopeWalker = mountPathBuilder.Join(reversibleVoidScopeWalker{})
	if err := path.Resolve(mountPath, scopeWalker); err != nil {
		return nil, err
	}

	mountForwardPath, componentWalker := path.ForwardPath{}.Join(path.ReversibleVoidComponentWalker)
	if err := path.Resolve(mountPathBuilder, path.NewAbsoluteScopeWalker(componentWalker)); err != nil {
		return nil, err
	}
	return mountForwardPath.ToComponentPath(), nil
}

// getAbsolutePathString converts a sequence of pathname components
// relative to the root directory to an absolute path string.
func getAbsolutePathString(components path.ComponentPath) (string, error) {
	pathBuilder, scopeWalker := path.RootBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(components, scopeWalker); err != nil {
		return "", err
	}
	return path.LocalFormat.GetString(pathBuilder)
}

func newMountConfiguration(
	ctx context.Context,
	outcomesLoader *outcomesLoader,
	build storedBuild,
	grpcClientConfiguration *grpc_pb.ClientConfiguration,
	outputLabel label.CanonicalLabel,
	mountPath path.ComponentPath,
) (*mount_directory.ApplicationConfiguration, string, error) {
	commonFlags := outcomesLoader.commonFlags
	referenceFormat := outcomesLoader.referenceFormat
	mountPathString, err := getAbsolutePathString(mountPath)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to obtain mount path")
	}
	remoteCacheClient, err := commands.NewGRPCClient(commonFlags.RemoteCache, outcomesLoader.credentialHelpers)
	if err != nil {
		return nil, "", util.StatusWrapf(err, "Failed to create gRPC client for --remote_cache=%#v", commonFlags.RemoteCache)
	}

	// Find the root directory of the output in the build results.
	action, err := readStoredMessage[model_evaluation_pb.ActionView](ctx, outcomesLoader, remoteCacheClient, build.actionReference)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to read action")
	}
	result, err := readStoredMessage[model_evaluation_pb.ResultView](ctx, outcomesLoader, remoteCacheClient, build.resultReference)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to read result")
	}
	outcomesReference, err := getOutcomesReference(result)
	if err != nil {
		return nil, "", err
	}
	readers := graphanalysis.NewOutcomesReaders(
		model_parser.NewParsedObjectPoolIngester[object.LocalReference](
			model_parser.NewParsedObjectPool(
				eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](),
				/* maximumCount = */ 1e4,
				/* maximumSizeBytes = */ 1e8,
			),
			model_parser.NewDownloadingObjectReader(
				object_namespacemapping.NewNamespaceAddingDownloader(
					object_grpc.NewDownloader(object_pb.NewDownloaderClient(remoteCacheClient)),
					outcomesLoader.instanceName,
				),
			),
		),
		outcomesLoader.evaluationEncoder,
	)
	outcomesList, err := readers.Evaluations.ReadObject(ctx, outcomesReference)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to read results")
	}
	output, err := findOutput(
		ctx,
		readers,
		referenceFormat,
		model_core.Nested(action, action.Message.GetRequestedKeys()),
		model_core.Nested(outcomesList, outcomesList.Message.GetElements()),
		outputLabel,
	)
	if err != nil {
		return nil, "", err
	}
	outputPathString, err := getAbsolutePathString(append(mountPath[:len(mountPath):len(mountPath)], output.path...))
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to obtain path of output")
	}

	// The root directory is stored inline in the build results,
	// while mount_directory expects it to be a separate object.
	// Upload it as such. Anything it references already exists.
	directoryEncoders := newEncryptingEncoders(outcomesLoader.keys.directories)
	directoryEncoder, err := model_encoding.NewBinaryEncoderFactory(true).NewDeterministicBinaryEncoder(
		directoryEncoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to create directory encoder")
	}
	createdRootDirectory, err := model_core.NewDeterministicMessageObjectCreator[dag.ObjectContentsWalker, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](
		referenceFormat,
		directoryEncoder,
	).CreateObject(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) protorecord.Built[list_pb.ListView[model_filesystem_pb.DirectoryEntryView]] {
			return (&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
				SetElements(model_core.EmbedView(
					patcher,
					output.rootDirectory,
					func(index int) dag.ObjectContentsWalker { return dag.ExistingObjectContentsWalker },
				)).
				Build()
		}),
	)
	if err != nil {
		return nil, "", util.StatusWrap(err, "Failed to create root directory")
	}
	rootDirectoryReference := createdRootDirectory.Value.GetLocalReference()
	if err := dag_grpc.NewUploader(
		dag_pb.NewUploaderClient(remoteCacheClient),
		semaphore.NewWeighted(1),
		object.Unlimited,
	).UploadDAG(
		ctx,
		outcomesLoader.instanceName.WithLocalReference(rootDirectoryReference),
		model_core.NewCreatedObjectContentsWalker(createdRootDirectory.Value),
	); err != nil {
		return nil, "", util.StatusWrap(err, "Failed to upload root directory")
	}

	// mount_directory is assumed to run on the same operating system.
	// macOS does not support FUSE without installing a kernel
	// extension. Like the demo deployment, use NFSv4 there.
	mount := &virtual_pb.MountConfiguration{MountPath: mountPathString}
	if runtime.GOOS == "darwin" {
		// Place the socket next to the mount, giving it the name
		// of the mount followed by ".sock".
		if len(mountPath) == 0 {
			return nil, "", status.Error(codes.InvalidArgument, "The root directory cannot be used as a mount path, as the name of the socket is derived from the name of the mount")
		}
		socketName := path.MustNewComponent(mountPath[len(mountPath)-1].String() + ".sock")
		socketPathString, err := getAbsolutePathString(append(mountPath[:len(mountPath)-1:len(mountPath)-1], socketName))
		if err != nil {
			return nil, "", util.StatusWrap(err, "Failed to obtain socket path")
		}
		mount.Backend = &virtual_pb.MountConfiguration_Nfsv4{
			Nfsv4: &virtual_pb.NFSv4MountConfiguration{
				OperatingSystem: &virtual_pb.NFSv4MountConfiguration_Darwin{
					Darwin: &virtual_pb.NFSv4DarwinMountConfiguration{
						SocketPath: socketPathString,
					},
				},
				EnforcedLeaseTime:  &durationpb.Duration{Seconds: 120},
				AnnouncedLeaseTime: &durationpb.Duration{Seconds: 60},
			},
		}
	} else {
		// As the contents of the mount never change, it is safe
		// to let the kernel cache attributes and directory
		// entries.
		validity := &durationpb.Duration{Seconds: 300}
		mount.Backend = &virtual_pb.MountConfiguration_Fuse{
			Fuse: &virtual_pb.FUSEMountConfiguration{
				DirectoryEntryValidity: validity,
				InodeAttributeValidity: validity,
			},
		}
	}
	return mount_directory.ApplicationConfiguration_builder{
		Mount: mount,
		ParsedObjectPool: model_parser_cfg_pb.ParsedObjectPool_builder{
			CacheReplacementPolicy: eviction_pb.CacheReplacementPolicy_LEAST_RECENTLY_USED,
			Count:                  1e5,
			SizeBytes:              1e8,
		}.Build(),
		GrpcClient: grpcClientConfiguration,
		Namespace: object.Namespace{
			InstanceName:    outcomesLoader.instanceName,
			ReferenceFormat: referenceFormat,
		}.ToProto(),
		RootDirectoryReference: mount_directory.DecodableReference_builder{
			Reference:          rootDirectoryReference.GetRawReference(),
			DecodingParameters: createdRootDirectory.GetDecodingParameters(),
		}.Build(),
		DirectoryEncoders:        encodersToProto(directoryEncoders),
		SmallFileEncoders:        encodersToProto(newChunkEncoders(commonFlags, outcomesLoader.keys)),
		ConcatenatedFileEncoders: encodersToProto(newEncryptingEncoders(outcomesLoader.keys.fileContentsLists)),
		ObjectStoreConcurrency:   16,
	}.Build(), outputPathString, nil
}

func encodersToProto(encoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]) []*model_encoding_pb.BinaryEncoder {
	out := make([]*model_encoding_pb.BinaryEncoder, 0, encoders.Len())
	for encoder := range encoders.Values() {
		out = append(out, encoder.ToProto())
	}
	return out
}

// builtOutput is an output of a target that was built.
type builtOutput struct {
	// Directory hierarchy containing the output, and any files that
	// can be reached by following symbolic links.
	rootDirectory model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], object.LocalReference]
	// Path of the output, relative to the root directory.
	path path.ComponentPath
}

// findOutput looks up a file or directory having a given canonical label
// among the outputs that a build was requested to create.
func findOutput(
	ctx context.Context,
	readers *graphanalysis.OutcomesReaders[object.LocalReference],
	referenceFormat object.ReferenceFormat,
	requestedKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], object.LocalReference],
	outcomes evaluationsList,
	outputLabel label.CanonicalLabel,
) (*builtOutput, error) {
	f := outputFinder{
		context:         ctx,
		readers:         readers,
		referenceFormat: referenceFormat,
		outputLabel:     outputLabel,
		keysSeen:        map[object.LocalReference]struct{}{},
		labelsSeen:      map[label.CanonicalLabel]struct{}{},
	}
	if err := f.visitKeys([]evaluationsList{outcomes}, requestedKeys); err != nil {
		return nil, err
	}
	switch len(f.outputs) {
	case 0:
		labels := make([]string, 0, len(f.labelsSeen))
		for labelSeen := range f.labelsSeen {
			labels = append(labels, labelSeen.String())
		}
		slices.Sort(labels)
		return nil, status.Errorf(codes.NotFound, "Build has no output %#v. Outputs that were built: [%s]", outputLabel.String(), strings.Join(labels, ", "))
	case 1:
		return &f.outputs[0], nil
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Build has %d outputs %#v, as it was built for multiple configurations", len(f.outputs), outputLabel.String())
	}
}

// outputFinder is the state that is kept by findOutput() while
// traversing the results of a build.
type outputFinder struct {
	context         context.Context
	readers         *graphanalysis.OutcomesReaders[object.LocalReference]
	referenceFormat object.ReferenceFormat
	outputLabel     label.CanonicalLabel

	keysSeen   map[object.LocalReference]struct{}
	labelsSeen map[label.CanonicalLabel]struct{}
	outputs    []builtOutput
}

// visitKeys visits all keys in a list that may lead to outputs. The
// evaluations of keys may either be nested in the graphlet of the key
// depending on it, or be hoisted out of it. The caller therefore needs to
// provide the lists of evaluations of all graphlets in which the keys
// are contained, ordered from outermost to innermost.
func (f *outputFinder) visitKeys(levels []evaluationsList, keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], object.LocalReference]) error {
	var errIter error
	for key := range btree.AllLeaves(f.context, f.readers.Keys, keys, &errIter) {
		keyAny, err := model_core.FlattenAny(key)
		if err != nil {
			return util.StatusWrap(err, "Failed to flatten key")
		}
		if err := f.visitKey(levels, keyAny); err != nil {
			return util.StatusWrapf(err, "Key of type %#v", keyAny.Message.GetType().ShortString())
		}
	}
	if errIter != nil {
		return util.StatusWrap(errIter, "Failed to iterate keys")
	}
	return nil
}

func (f *outputFinder) visitKey(levels []evaluationsList, keyAny model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) error {
	// Only consider file roots on which the completion of targets
	// depends directly. This skips files that are merely used as
	// inputs of actions.
	var file model_core.Message[model_analysis_pb.FileRoot_KeyView, object.LocalReference]
	switch keyAny.Message.GetType().String() {
	case buildResultKeyTypeName, targetCompletionKeyTypeName:
	case fileRootKeyTypeName:
		fileRootKey, err := model_core.NewViewUnmarshaler[model_analysis_pb.FileRoot_KeyView]().
			Unmarshal(keyAny.Message.GetValue(), keyAny.OutgoingReferences.GetDegree())
		if err != nil {
			return err
		}
		// Paths of outputs are computed for the input root
		// layout, so only consider file roots of that layout.
		if fileRootKey.GetDirectoryLayout() != model_analysis_pb.DirectoryLayout_INPUT_ROOT {
			return nil
		}
		fileLabel, err := label.NewCanonicalLabel(fileRootKey.GetFile().GetLabel())
		if err != nil {
			return util.StatusWrapf(err, "Invalid file label %#v", fileRootKey.GetFile().GetLabel())
		}
		f.labelsSeen[fileLabel] = struct{}{}
		if fileLabel != f.outputLabel {
			return nil
		}
		file = model_core.NewMessage(fileRootKey, keyAny.OutgoingReferences)
	default:
		return nil
	}

	keyReference, err := model_core.ComputeTopLevelMessageReference(keyAny, f.referenceFormat)
	if err != nil {
		return util.StatusWrap(err, "Failed to compute reference")
	}
	if _, ok := f.keysSeen[keyReference]; ok {
		return nil
	}
	f.keysSeen[keyReference] = struct{}{}

	// Look up the results of evaluating the key.
	var graphlet model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference]
	for len(levels) > 0 {
		graphlet, err = findGraphlet(f.context, f.readers, levels[len(levels)-1], keyReference)
		if err != nil {
			return util.StatusWrap(err, "Failed to look up evaluation")
		}
		if graphlet.IsSet() {
			break
		}
		levels = levels[:len(levels)-1]
	}
	if !graphlet.IsSet() {
		return status.Error(codes.NotFound, "Build results do not contain an evaluation of this key")
	}
	evaluation, err := model_evaluation.GraphletGetEvaluation(f.context, f.readers.Graphlet, graphlet)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain evaluation")
	}

	if file.IsSet() {
		if !evaluation.Message.GetValue().IsSet() {
			return status.Errorf(codes.FailedPrecondition, "Output %#v failed to build", f.outputLabel.String())
		}
		value, err := model_core.UnmarshalOpaque(
			model_core.Nested(evaluation, evaluation.Message.GetValue()),
			model_core.NewViewUnmarshaler[model_analysis_pb.FileRoot_ValueView](),
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to unmarshal value")
		}
		outputPath, err := model_starlark.FileGetInputRootPath(model_core.Nested(file, file.Message.GetFile()), nil)
		if err != nil {
			return util.StatusWrap(err, "Failed to obtain path of output")
		}
		f.outputs = append(f.outputs, builtOutput{
			rootDirectory: model_core.Nested(value.Decay(), value.Message.GetRootDirectory()),
			path:          outputPath,
		})
		return nil
	}

	nestedEvaluations, err := spill.GetList(f.context, f.readers.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetDependencyEvaluations)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain evaluations of dependencies")
	}
	dependencyKeys, err := spill.GetList(f.context, f.readers.Evaluation, evaluation, model_evaluation_pb.EvaluationView.GetDirectVariableDependencyKeys)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain keys of dependencies")
	}
	return f.visitKeys(append(slices.Clone(levels), nestedEvaluations), dependencyKeys)
}

// keyTypeName returns the name under which a type of key is stored in
// build results.
func keyTypeName[TKey model_core.ViewParser[TKey]]() string {
	var key TKey
	return protorecord.ToView(key.Type()).String()
}

// Names of the types of keys that outputFinder traverses.
var (
	buildResultKeyTypeName      = keyTypeName[model_analysis_pb.BuildResult_KeyView]()
	targetCompletionKeyTypeName = keyTypeName[model_analysis_pb.TargetCompletion_KeyView]()
	fileRootKeyTypeName         = keyTypeName[model_analysis_pb.FileRoot_KeyView]()
)
