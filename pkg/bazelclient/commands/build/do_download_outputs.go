package build

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	go_path "path"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// outputsDownloadConcurrency is the maximum number of chunks of a file
// to download in parallel.
const outputsDownloadConcurrency = 16

// DoDownloadOutputs implements the "download-outputs" command. It
// downloads the output files of the top-level targets of a previous
// build from storage, and writes them to a local directory.
//
// The build is identified by the references of its action and result,
// both of which are printed when performing a build. Only storage is
// accessed, meaning that no workers need to be available.
//
// Files are stored at the same paths as in the input roots of actions
// (i.e., bazel-out/${configuration}/bin/external/${repo}/${path}). This
// ensures that relative symbolic links between outputs remain valid,
// and that outputs of different configurations don't collide.
func DoDownloadOutputs(args *arguments.DownloadOutputsCommand, workspacePath path.Parser) {
	commonFlags := &args.CommonFlags
	logger := logging.NewLoggerFromFlags(commonFlags)
	if len(args.Arguments) != 2 {
		logger.Fatal(formatted.Text("The \"download-outputs\" command requires a build in the form \"action:result\", followed by the path of the directory to create"))
	}
	if err := downloadOutputs(
		context.Background(),
		logger,
		newOutcomesLoader(logger, commonFlags, commands.NewCredentialHelperProviderFromFlags(logger, commonFlags, workspacePath)),
		args.Arguments[0],
		args.Arguments[1],
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to download outputs: %s", err))
	}
}

func downloadOutputs(ctx context.Context, logger logging.Logger, outcomesLoader *outcomesLoader, buildArgument, destinationPath string) error {
	build, err := outcomesLoader.parseStoredBuild(buildArgument)
	if err != nil {
		return err
	}
	commonFlags := outcomesLoader.commonFlags
	instanceName, err := object.NewInstanceName(commonFlags.RemoteInstanceName)
	if err != nil {
		return util.StatusWrapf(err, "Invalid --remote_instance_name=%#v", commonFlags.RemoteInstanceName)
	}
	remoteCacheClient, err := outcomesLoader.getRemoteCacheClient()
	if err != nil {
		return util.StatusWrapf(err, "Failed to create gRPC client for --remote_cache=%#v", commonFlags.RemoteCache)
	}
	action, err := readStoredMessage[model_evaluation_pb.ActionView](ctx, outcomesLoader, remoteCacheClient, build.actionReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read action")
	}
	result, err := readStoredMessage[model_evaluation_pb.ResultView](ctx, outcomesLoader, remoteCacheClient, build.resultReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read result")
	}
	if !result.Message.GetOutcomesReference().IsSet() {
		return status.Error(codes.InvalidArgument, "Result does not contain any outcomes")
	}
	outcomesReference, err := model_core.FlattenDecodableReference(model_core.Nested(result, result.Message.GetOutcomesReference()))
	if err != nil {
		return util.StatusWrap(err, "Invalid outcomes reference")
	}

	parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester[object.LocalReference](
		model_parser.NewParsedObjectPool(
			eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](),
			/* maximumCount = */ 1e3,
			/* maximumSizeBytes = */ 1e7,
		),
		model_parser.NewDownloadingObjectReader(
			object_namespacemapping.NewNamespaceAddingDownloader(
				object_grpc.NewDownloader(object_pb.NewDownloaderClient(remoteCacheClient)),
				instanceName,
			),
		),
	)
	d := outputsDownloader{
		logger:          logger,
		referenceFormat: outcomesLoader.referenceFormat,
		outcomesReaders: graphanalysis.NewOutcomesReaders(parsedObjectPoolIngester, outcomesLoader.evaluationEncoder),
		downloadedPaths: map[string]struct{}{},
	}

	// The build specification contains the parameters that were used
	// to create files and directories. Use these, as opposed to
	// deriving them from command line flags, so that outputs can be
	// downloaded regardless of whether compression was enabled.
	buildSpecification, err := d.getBuildSpecification(ctx, action)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain build specification")
	}
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)
	directoryAccessParameters, err := model_filesystem.NewDirectoryAccessParameters(
		buildSpecification.Message.GetDirectoryCreationParameters().GetAccess(),
		d.referenceFormat,
		binaryEncoderFactory,
	)
	if err != nil {
		return util.StatusWrap(err, "Invalid directory access parameters")
	}
	d.directoryReader = model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](directoryAccessParameters.GetEncoder()),
			model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
		),
	)
	d.fileReader, err = model_filesystem.NewFileReaderFromView(
		buildSpecification.Message.GetFileCreationParameters().GetAccess(),
		d.referenceFormat,
		binaryEncoderFactory,
		parsedObjectPoolIngester,
		semaphore.NewWeighted(outputsDownloadConcurrency),
	)
	if err != nil {
		return util.StatusWrap(err, "Invalid file access parameters")
	}

	outcomesList, err := d.outcomesReaders.Evaluations.ReadObject(ctx, outcomesReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read outcomes")
	}
	outputs, err := d.findOutputs(
		ctx,
		model_core.Nested(action, action.Message.GetRequestedKeys()),
		model_core.Nested(outcomesList, outcomesList.Message.GetElements()),
	)
	if err != nil {
		return util.StatusWrap(err, "Failed to find outputs")
	}
	if len(outputs.roots) == 0 && outputs.unavailable == 0 {
		return status.Error(codes.NotFound, "Targets that were built don't have any output files")
	}

	// Refuse to use directories that already exist, so that outputs
	// of different builds can't get mixed up.
	if err := os.Mkdir(destinationPath, 0o777); err != nil {
		return util.StatusWrap(err, "Failed to create directory")
	}
	destination, err := os.OpenRoot(destinationPath)
	if err != nil {
		return util.StatusWrap(err, "Failed to open directory")
	}
	defer destination.Close()
	d.destination = destination
	for _, root := range outputs.roots {
		if err := d.downloadDirectory(ctx, root, "."); err != nil {
			return err
		}
	}
	if outputs.unavailable > 0 {
		return status.Errorf(codes.Unavailable, "%d outputs were not built successfully, and are thus missing", outputs.unavailable)
	}
	return nil
}

type (
	evaluationsList  = model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.EvaluationsView], object.LocalReference]
	directoryEntries = model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], object.LocalReference]
)

// outputsDownloader locates the outputs of a build in its outcomes, and
// writes them to a local directory.
type outputsDownloader struct {
	logger          logging.Logger
	referenceFormat object.ReferenceFormat
	outcomesReaders *graphanalysis.OutcomesReaders[object.LocalReference]
	directoryReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
	fileReader      *model_filesystem.FileReader[object.LocalReference]
	destination     *os.Root

	// Paths of files and symbolic links that have already been
	// written. The same file may be an output of multiple targets,
	// or be the target of symbolic links in multiple outputs.
	downloadedPaths map[string]struct{}
}

// getBuildSpecification extracts the build specification from an
// action. The client provides it to the builder in the form of an
// override.
func (d *outputsDownloader) getBuildSpecification(ctx context.Context, action model_core.Message[model_evaluation_pb.ActionView, object.LocalReference]) (model_core.TopLevelMessage[model_analysis_pb.BuildSpecification_ValueView, object.LocalReference], error) {
	var bad model_core.TopLevelMessage[model_analysis_pb.BuildSpecification_ValueView, object.LocalReference]
	if !action.Message.GetOverridesReference().IsSet() {
		return bad, status.Error(codes.InvalidArgument, "Action does not contain any overrides, meaning it is not that of a build")
	}
	overrides, err := model_parser.Dereference(ctx, d.outcomesReaders.Evaluations, model_core.Nested(action, action.Message.GetOverridesReference()))
	if err != nil {
		return bad, util.StatusWrap(err, "Failed to read overrides")
	}
	keyReference, err := model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			(model_analysis_pb.BuildSpecification_KeyView{}).Type(),
			&model_analysis_pb.BuildSpecification_KeyBuilder{},
		)),
		d.referenceFormat,
	)
	if err != nil {
		return bad, util.StatusWrap(err, "Failed to compute key reference")
	}
	graphlet, err := d.findGraphlet(ctx, []evaluationsList{model_core.Nested(overrides, overrides.Message.GetElements())}, keyReference)
	if err != nil {
		return bad, err
	}
	if !graphlet.IsSet() {
		return bad, status.Error(codes.InvalidArgument, "Action does not contain a build specification")
	}
	value, err := getGraphletValue[model_analysis_pb.BuildSpecification_ValueView](ctx, d, graphlet)
	if err != nil {
		return bad, err
	}
	if value == nil {
		return bad, status.Error(codes.InvalidArgument, "Build specification has no value")
	}
	return *value, nil
}

// findGraphlet looks up the graphlet of a key. Graphlets of keys that
// are not hoisted are nested inside those of the keys depending on them,
// while ones that are hoisted are stored in one of the parents. The
// provided lists of evaluations must therefore be ordered from outermost
// to innermost. If the key is not present in any of them, a message that
// is not set is returned.
func (d *outputsDownloader) findGraphlet(ctx context.Context, scopes []evaluationsList, keyReference object.LocalReference) (model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference], error) {
	var bad model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference]
	rawKeyReference := keyReference.GetRawReference()
	for i := len(scopes) - 1; i >= 0; i-- {
		evaluatedKey, err := btree.Find(
			ctx,
			d.outcomesReaders.Evaluations,
			scopes[i],
			model_evaluation.EvaluationsSummarizer,
			func(leaf model_evaluation_pb.EvaluatedKeyView) int {
				return bytes.Compare(rawKeyReference, leaf.GetKeyReference())
			},
			func(firstKey []byte) int {
				return bytes.Compare(rawKeyReference, firstKey)
			},
		)
		if err != nil {
			return bad, util.StatusWrapf(err, "Failed to look up key with reference %s", keyReference)
		}
		if evaluatedKey.IsSet() {
			return model_core.Nested(evaluatedKey, evaluatedKey.Message.GetGraphlet()), nil
		}
	}
	return bad, nil
}

// getGraphletValue returns the value of the key to which a graphlet
// belongs, or nil if evaluation of the key failed.
func getGraphletValue[TValue model_core.ViewParser[TValue]](ctx context.Context, d *outputsDownloader, graphlet model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference]) (*model_core.TopLevelMessage[TValue, object.LocalReference], error) {
	evaluation, err := spill.Get(ctx, d.outcomesReaders.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetEvaluation)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to get evaluation")
	}
	opaqueValue := evaluation.Message.GetValue()
	if !opaqueValue.IsSet() {
		return nil, nil
	}
	value, err := model_core.UnmarshalOpaque(model_core.Nested(evaluation, opaqueValue), model_core.NewViewUnmarshaler[TValue]())
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to unmarshal value")
	}
	return &value, nil
}

// buildOutputs contains the outputs of the top-level targets of a build.
type buildOutputs struct {
	// Root directories, each containing a single output and any
	// files to which it refers through symbolic links.
	roots []directoryEntries

	// The number of outputs that were requested, but for which no
	// root directory is available, because the build failed.
	unavailable int
}

// walkKeys calls a function for each of the keys in a list that have the
// type of the provided key message.
func walkKeys[TKey interface {
	model_core.ViewParser[TKey]
	Type() protorecord.Built[messagetype.TypeView]
}](
	ctx context.Context,
	d *outputsDownloader,
	keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], object.LocalReference],
	callback func(key TKey, keyReference object.LocalReference) error,
) error {
	var expectedKey TKey
	expectedType := protorecord.ToView(expectedKey.Type()).String()
	var errIter error
	for key := range btree.AllLeaves(ctx, d.outcomesReaders.Keys, keys, &errIter) {
		if key.Message.GetValue().GetType().String() != expectedType {
			continue
		}
		keyAny, err := model_core.FlattenAny(key)
		if err != nil {
			return util.StatusWrap(err, "Failed to flatten key")
		}
		keyReference, err := model_core.ComputeTopLevelMessageReference(keyAny, d.referenceFormat)
		if err != nil {
			return util.StatusWrap(err, "Failed to compute key reference")
		}
		typedKey, err := model_core.NewViewUnmarshaler[TKey]().Unmarshal(keyAny.Message.GetValue(), keyAny.OutgoingReferences.GetDegree())
		if err != nil {
			return util.StatusWrap(err, "Failed to unmarshal key")
		}
		if err := callback(typedKey, keyReference); err != nil {
			return err
		}
	}
	if errIter != nil {
		return util.StatusWrap(errIter, "Failed to iterate keys")
	}
	return nil
}

// walkDependencies calls a function for each of the direct dependencies
// of a key that have the type of the provided key message.
func walkDependencies[TKey interface {
	model_core.ViewParser[TKey]
	Type() protorecord.Built[messagetype.TypeView]
}](
	ctx context.Context,
	d *outputsDownloader,
	graphlet model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference],
	callback func(key TKey, keyReference object.LocalReference) error,
) error {
	evaluation, err := spill.Get(ctx, d.outcomesReaders.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetEvaluation)
	if err != nil {
		return util.StatusWrap(err, "Failed to get evaluation")
	}
	dependencyKeys, err := spill.GetList(ctx, d.outcomesReaders.Evaluation, evaluation, model_evaluation_pb.EvaluationView.GetDirectVariableDependencyKeys)
	if err != nil {
		return util.StatusWrap(err, "Failed to get dependencies")
	}
	return walkKeys(ctx, d, dependencyKeys, callback)
}

// findOutputs returns the outputs of the top-level targets of a build.
// These are the FileRoot values on which TargetCompletion depends, which
// is in turn a dependency of BuildResult. Only the parts of the outcomes
// that contain these keys are loaded, as those of large builds consist of
// hundreds of thousands of keys.
//
// Source files that are listed as outputs of targets are not returned, as
// those are not backed by FileRoot.
func (d *outputsDownloader) findOutputs(
	ctx context.Context,
	requestedKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], object.LocalReference],
	outcomes evaluationsList,
) (*buildOutputs, error) {
	// enter looks up a graphlet, and extends the scopes with the
	// evaluations that are nested inside of it.
	enter := func(scopes []evaluationsList, keyReference object.LocalReference) (model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference], []evaluationsList, error) {
		graphlet, err := d.findGraphlet(ctx, scopes, keyReference)
		if err != nil || !graphlet.IsSet() {
			return graphlet, nil, err
		}
		nested, err := spill.GetList(ctx, d.outcomesReaders.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetDependencyEvaluations)
		if err != nil {
			return graphlet, nil, util.StatusWrap(err, "Failed to get evaluations of dependencies")
		}
		return graphlet, append(scopes[:len(scopes):len(scopes)], nested), nil
	}

	var outputs buildOutputs
	foundBuildResult := false
	outputsSeen := map[object.LocalReference]struct{}{}
	if err := walkKeys(ctx, d, requestedKeys, func(_ model_analysis_pb.BuildResult_KeyView, buildResultReference object.LocalReference) error {
		foundBuildResult = true
		buildResult, buildResultScopes, err := enter([]evaluationsList{outcomes}, buildResultReference)
		if err != nil {
			return err
		}
		if !buildResult.IsSet() {
			return status.Error(codes.NotFound, "Results do not contain the outcome of the build, which may be because the action belongs to a different build")
		}
		return walkDependencies(ctx, d, buildResult, func(target model_analysis_pb.TargetCompletion_KeyView, targetReference object.LocalReference) error {
			targetCompletion, targetScopes, err := enter(buildResultScopes, targetReference)
			if err != nil {
				return util.StatusWrapf(err, "Target %#v", target.GetLabel())
			}
			if !targetCompletion.IsSet() {
				outputs.unavailable++
				return nil
			}
			return walkDependencies(ctx, d, targetCompletion, func(file model_analysis_pb.FileRoot_KeyView, fileReference object.LocalReference) error {
				if file.GetDirectoryLayout() != model_analysis_pb.DirectoryLayout_INPUT_ROOT {
					return nil
				}
				if _, ok := outputsSeen[fileReference]; ok {
					return nil
				}
				outputsSeen[fileReference] = struct{}{}

				fileRoot, err := d.findGraphlet(ctx, targetScopes, fileReference)
				if err != nil {
					return util.StatusWrapf(err, "Output %#v", file.GetFile().GetLabel())
				}
				if !fileRoot.IsSet() {
					outputs.unavailable++
					return nil
				}
				value, err := getGraphletValue[model_analysis_pb.FileRoot_ValueView](ctx, d, fileRoot)
				if err != nil {
					return util.StatusWrapf(err, "Output %#v", file.GetFile().GetLabel())
				}
				if value == nil {
					outputs.unavailable++
					return nil
				}
				outputs.roots = append(outputs.roots, model_core.Nested(value.Decay(), value.Message.GetRootDirectory()))
				return nil
			})
		})
	}); err != nil {
		return nil, err
	}
	if !foundBuildResult {
		return nil, status.Error(codes.InvalidArgument, "Action is not that of a build")
	}
	return &outputs, nil
}

// downloadDirectory writes the contents of a directory to the local file
// system, merging it with any files that are already present. All
// accesses go through os.Root, so that symbolic links that are created
// can't cause files to be written outside the destination directory.
func (d *outputsDownloader) downloadDirectory(ctx context.Context, directory directoryEntries, directoryPath string) error {
	var errIter error
	for node := range model_filesystem.DirectoryAllNodes(ctx, d.directoryReader, directory, &errIter) {
		name, ok := path.NewComponent(node.Message.GetName())
		if !ok {
			return status.Errorf(codes.InvalidArgument, "Directory %#v contains an entry with invalid name %#v", directoryPath, node.Message.GetName())
		}
		childPath := go_path.Join(directoryPath, name.String())
		switch node.Message.WhichKind() {
		case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
			// Handled below.
		case model_filesystem_pb.DirectoryLeaf_Node_File_case:
			if d.isFirstDownload(childPath) {
				if err := d.downloadFile(ctx, model_core.Nested(node, node.Message.GetFile()), childPath); err != nil {
					return util.StatusWrapf(err, "File %#v", childPath)
				}
			}
		case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
			if d.isFirstDownload(childPath) {
				target := node.Message.GetSymlink().GetTarget()
				if err := d.destination.Symlink(target, childPath); err != nil {
					return util.StatusWrapf(err, "Symbolic link %#v", childPath)
				}
				d.logger.Info(formatted.Textf("%s -> %s", childPath, target))
			}
		default:
			return status.Errorf(codes.InvalidArgument, "%#v has an unknown file type", childPath)
		}
	}
	if errIter != nil {
		return util.StatusWrapf(errIter, "Directory %#v", directoryPath)
	}

	for node, contents := range model_filesystem.DirectoryAllChildren(ctx, d.directoryReader, directory, &errIter) {
		// Names have already been validated above.
		childPath := go_path.Join(directoryPath, node.Message.GetName())
		if err := d.destination.Mkdir(childPath, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
			return util.StatusWrapf(err, "Directory %#v", childPath)
		}
		if err := d.downloadDirectory(ctx, contents, childPath); err != nil {
			return err
		}
	}
	if errIter != nil {
		return util.StatusWrapf(errIter, "Directory %#v", directoryPath)
	}
	return nil
}

func (d *outputsDownloader) isFirstDownload(filePath string) bool {
	if _, ok := d.downloadedPaths[filePath]; ok {
		return false
	}
	d.downloadedPaths[filePath] = struct{}{}
	return true
}

func (d *outputsDownloader) downloadFile(ctx context.Context, properties model_core.Message[model_filesystem_pb.FilePropertiesView, object.LocalReference], filePath string) error {
	contents, err := model_filesystem.NewFileContentsEntry(model_core.Nested(properties, properties.Message.GetContents()))
	if err != nil {
		return util.StatusWrap(err, "Invalid contents")
	}
	permissions := os.FileMode(0o666)
	if properties.Message.GetIsExecutable() {
		permissions = 0o777
	}
	f, err := d.destination.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, permissions)
	if err != nil {
		return util.StatusWrap(err, "Failed to create")
	}
	// Chunks are written in arbitrary order, and holes are skipped.
	if err = f.Truncate(int64(contents.GetEndBytes())); err != nil {
		err = util.StatusWrap(err, "Failed to set size")
	} else if err = d.fileReader.FileWriteTo(ctx, contents, f); err != nil {
		err = util.StatusWrap(err, "Failed to download")
	}
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = util.StatusWrap(closeErr, "Failed to close")
	}
	if err != nil {
		// Don't leave files behind that are incomplete.
		d.destination.Remove(filePath)
		return err
	}
	d.logger.Info(formatted.Textf("%s (%d bytes)", filePath, contents.GetEndBytes()))
	return nil
}
