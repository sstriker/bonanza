package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"hash"
	"io"
	"math"
	"sync/atomic"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type localExecutor struct {
	objectDownloader object.Downloader[object.GlobalReference]
	parsedObjectPool *model_parser.ParsedObjectPool
	dagUploader      dag.Uploader[object.InstanceName, object.GlobalReference]
	fetcher          Fetcher
	filePool         pool.FilePool

	binaryEncoderFactory  model_encoding.BinaryEncoderFactory
	clock                 clock.Clock
	randomNumberGenerator random.ThreadSafeGenerator
}

// NewLocalExecutor creates a remote worker protocol executor that is
// capable of processing "fetch" actions. URLs listed in the action are
// fetched using a HTTP client, and the resulting file is uploaded to
// storage.
func NewLocalExecutor(
	objectDownloader object.Downloader[object.GlobalReference],
	parsedObjectPool *model_parser.ParsedObjectPool,
	dagUploader dag.Uploader[object.InstanceName, object.GlobalReference],
	fetcher Fetcher,
	filePool pool.FilePool,
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	clock clock.Clock,
	randomNumberGenerator random.ThreadSafeGenerator,
) remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]] {
	return &localExecutor{
		objectDownloader: objectDownloader,
		parsedObjectPool: parsedObjectPool,
		dagUploader:      dagUploader,
		fetcher:          fetcher,
		filePool:         filePool,

		binaryEncoderFactory:  binaryEncoderFactory,
		clock:                 clock,
		randomNumberGenerator: randomNumberGenerator,
	}
}

func (localExecutor) CheckReadiness(ctx context.Context) error {
	return nil
}

var actionObjectType = util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type()))

// uploadMessage stores a message in an object, and uploads it to
// storage. As objects cannot be empty, no reference is returned if the
// message is empty.
func uploadMessage[TView any](
	ctx context.Context,
	e *localExecutor,
	namespace object.Namespace,
	creator model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, TView],
	message model_core.PatchedMessage[protorecord.Built[TView], dag.ObjectContentsWalker],
) (*model_core.Decodable[object.LocalReference], error) {
	if message.Message.SizeBytes() == 0 {
		message.Discard()
		return nil, nil
	}
	createdObject, err := creator.CreateObject(message)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to marshal and encode message")
	}
	localReference := createdObject.Value.GetLocalReference()
	if err := e.dagUploader.UploadDAG(
		ctx,
		namespace.WithLocalReference(localReference),
		model_core.NewCreatedObjectContentsWalker(createdObject.Value),
	); err != nil {
		return nil, util.StatusWrap(err, "Failed to upload message")
	}
	decodableReference := model_core.CopyDecodable(createdObject, localReference)
	return &decodableReference, nil
}

// countingReader is a decorator for io.Reader that keeps track of the
// number of bytes read. Errors are reported as being transient, as the
// connection may have been closed prematurely.
type countingReader struct {
	base      io.Reader
	bytesRead *atomic.Uint64
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.base.Read(p)
	r.bytesRead.Add(uint64(n))
	if err != nil && err != io.EOF {
		err = util.StatusWrapWithCode(err, codes.Unavailable, "Failed to read response body")
	}
	return n, err
}

// copyWithProgress copies the contents of a file that is being
// downloaded to a writer. While copying, execution events are
// periodically emitted to report how many bytes have been downloaded.
func (e *localExecutor) copyWithProgress(
	ctx context.Context,
	w io.Writer,
	body io.Reader,
	url string,
	sizeBytes int64,
	namespace object.Namespace,
	eventCreator model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView],
	executionEvents chan<- *model_core.Decodable[object.LocalReference],
) error {
	var bytesRead atomic.Uint64
	reportingCtx, cancelReporting := context.WithCancel(ctx)
	reportingDone := make(chan struct{})
	go func() {
		defer close(reportingDone)
		for {
			t, tChan := e.clock.NewTimer(time.Second)
			select {
			case <-reportingCtx.Done():
				t.Stop()
				return
			case <-tChan:
			}

			event := (&model_fetch_pb.EventBuilder{}).SetUrl(url).SetDownloadedSizeBytes(bytesRead.Load())
			if sizeBytes > 0 {
				event.SetTotalSizeBytes(uint64(sizeBytes))
			}
			eventReference, err := uploadMessage(
				reportingCtx,
				e,
				namespace,
				eventCreator,
				model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](event.Build()),
			)
			if err != nil {
				// Failing to report progress should not
				// cause the download to fail.
				continue
			}
			select {
			case <-reportingCtx.Done():
				return
			case executionEvents <- eventReference:
			}
		}
	}()

	_, err := io.Copy(w, countingReader{base: body, bytesRead: &bytesRead})
	cancelReporting()
	<-reportingDone
	return err
}

// downloadURL makes a single attempt to download a file from a URL,
// storing its contents in a temporary file.
func (e *localExecutor) downloadURL(
	ctx context.Context,
	url string,
	headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView],
	namespace object.Namespace,
	eventCreator model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView],
	executionEvents chan<- *model_core.Decodable[object.LocalReference],
) (filesystem.FileReadWriter, error) {
	body, sizeBytes, err := e.fetcher.Fetch(ctx, url, headers)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	downloadedFile, err := e.filePool.NewFile(pool.ZeroHoleSource, 0)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.Internal, "Failed to create temporary file for download")
	}
	if err := e.copyWithProgress(
		ctx,
		model_filesystem.NewSectionWriter(downloadedFile),
		body,
		url,
		sizeBytes,
		namespace,
		eventCreator,
		executionEvents,
	); err != nil {
		downloadedFile.Close()
		return nil, util.StatusWrap(err, "Failed to copy file contents")
	}
	return downloadedFile, nil
}

// Average amount of time to wait before retrying a download. The delay
// is doubled for every subsequent retry, until the maximum is reached.
const (
	initialRetryDelay = 100 * time.Millisecond
	maximumRetryDelay = 10 * time.Second
)

// download a file from any of its mirror URLs. If all of them fail, the
// URLs whose failures may be transient are attempted again.
func (e *localExecutor) download(
	ctx context.Context,
	target model_fetch_pb.TargetView,
	maximumRetries uint32,
	namespace object.Namespace,
	eventCreator model_core.DeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView],
	executionEvents chan<- *model_core.Decodable[object.LocalReference],
) (filesystem.FileReadWriter, error) {
	urls := target.GetUrls().ToSlice()
	var permanentErrors []error
	retryDelay := initialRetryDelay
	for retries := uint32(0); ; retries++ {
		var retryableURLs []string
		var transientErrors []error
		for _, url := range urls {
			downloadedFile, err := e.downloadURL(ctx, url, target.GetHeaders(), namespace, eventCreator, executionEvents)
			if err == nil {
				return downloadedFile, nil
			}
			wrappedErr := util.StatusWrapfWithCode(err, codes.Internal, "Failed to download file %#v", url)
			switch status.Code(err) {
			case codes.NotFound:
			case codes.Unavailable:
				retryableURLs = append(retryableURLs, url)
				transientErrors = append(transientErrors, wrappedErr)
			default:
				permanentErrors = append(permanentErrors, wrappedErr)
			}
		}
		if len(retryableURLs) == 0 || retries >= maximumRetries {
			if downloadErrors := append(permanentErrors, transientErrors...); len(downloadErrors) > 0 {
				return nil, util.StatusFromMultiple(downloadErrors)
			}
			return nil, status.Error(codes.NotFound, "File not found")
		}
		urls = retryableURLs

		// Like Bazel, apply jitter to the delay to prevent
		// downloads that fail at the same time from being
		// retried at the same time.
		t, tChan := e.clock.NewTimer(retryDelay*3/4 + random.Duration(e.randomNumberGenerator, retryDelay/2))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, util.StatusFromContext(ctx)
		case <-tChan:
		}
		retryDelay = min(retryDelay*2, maximumRetryDelay)
	}
}

func (e *localExecutor) Execute(ctx context.Context, namespacedAction *model_executewithstorage.NamespacedAction, executionTimeout time.Duration, executionEvents chan<- *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], time.Duration, remoteworker_pb.CurrentState_Completed_Result, error) {
	if namespacedAction.Type != actionObjectType {
		return nil, 0, 0, status.Error(codes.InvalidArgument, "This worker cannot execute actions of this type")
	}
	namespace := namespacedAction.Namespace
	referenceFormat := namespace.ReferenceFormat
	actionEncoder, err := e.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		namespacedAction.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, 0, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid action encoders")
	}
	eventCreator := model_core.NewDeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.EventView](referenceFormat, actionEncoder)
	resultCreator := model_core.NewDeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_fetch_pb.ResultView](referenceFormat, actionEncoder)

	parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester(
		e.parsedObjectPool,
		model_parser.NewDownloadingObjectReader(
			object_namespacemapping.NewNamespaceAddingDownloader(e.objectDownloader, namespace.InstanceName),
		),
	)

	var virtualExecutionDuration time.Duration
	result := model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) *model_fetch_pb.ResultBuilder {
		result := &model_fetch_pb.ResultBuilder{}
		actionReader := model_parser.LookupParsedObjectReader[object.LocalReference](
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](actionEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_fetch_pb.ActionView](),
			),
		)
		// An action that is not backed by an object is empty.
		action := model_core.NewSimpleMessage[object.LocalReference](model_fetch_pb.ActionView{})
		if namespacedAction.Reference != nil {
			var err error
			action, err = actionReader.ReadObject(ctx, *namespacedAction.Reference)
			if err != nil {
				result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Convert(util.StatusWrap(err, "Failed to read action")).Proto()).Build())
				return result
			}
		}

		fileCreationParameters, err := model_filesystem.NewFileCreationParameters(action.Message.GetFileCreationParameters(), referenceFormat, e.binaryEncoderFactory)
		if err != nil {
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Convert(util.StatusWrap(err, "Invalid file creation parameters")).Proto()).Build())
			return result
		}

		target := action.Message.GetTarget()
		if !target.IsSet() {
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.New(codes.InvalidArgument, "No target provided").Proto()).Build())
			return result
		}

		downloadedFile, err := e.download(ctx, target, action.Message.GetMaximumRetries(), namespace, eventCreator, executionEvents)
		if err != nil {
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Convert(err).Proto()).Build())
			return result
		}

		var hasher hash.Hash
		if integrity := target.GetIntegrity(); !integrity.IsSet() {
			hasher = sha256.New()
		} else {
			switch integrity.GetHashAlgorithm() {
			case model_fetch_pb.SubresourceIntegrity_SHA256:
				hasher = sha256.New()
			case model_fetch_pb.SubresourceIntegrity_SHA384:
				hasher = sha512.New384()
			case model_fetch_pb.SubresourceIntegrity_SHA512:
				hasher = sha512.New()
			default:
				downloadedFile.Close()
				result.SetFailure(wellknown.NewStatusBuilderFromProto(status.New(codes.Internal, "Unknown subresource integrity hash algorithm").Proto()).Build())
				return result
			}
		}
		if _, err := io.Copy(hasher, io.NewSectionReader(downloadedFile, 0, math.MaxInt64)); err != nil {
			downloadedFile.Close()
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Convert(util.StatusWrapWithCode(err, codes.Internal, "Failed to hash file")).Proto()).Build())
			return result
		}
		hash := hasher.Sum(nil)

		var sha256 []byte
		if integrity := target.GetIntegrity(); !integrity.IsSet() {
			sha256 = hash
		} else if !bytes.Equal(hash, integrity.GetHash()) {
			downloadedFile.Close()
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Newf(codes.InvalidArgument, "File has hash %s, while %s was expected", hex.EncodeToString(hash), hex.EncodeToString(integrity.GetHash())).Proto()).Build())
			return result
		}

		// Compute a Merkle tree of the file and return
		// it. The downloaded file is removed after
		// uploading completes. We don't keep any chunks
		// of data in memory, as we would consume a
		// large amount of memory otherwise.
		fileMerkleTree, err := model_filesystem.CreateChunkDiscardingFileMerkleTree(ctx, fileCreationParameters, downloadedFile)
		if err != nil {
			result.SetFailure(wellknown.NewStatusBuilderFromProto(status.Convert(util.StatusWrapWithCode(err, codes.Internal, "Failed to create file Merkle tree")).Proto()).Build())
			return result
		}
		result.SetSuccess((&model_fetch_pb.Result_SuccessBuilder{}).
			SetContents(fileMerkleTree.Merge(patcher)).
			SetSha256(sha256).Build())
		return result
	})

	// Store the result in an object.
	resultReference, err := uploadMessage(ctx, e, namespace, resultCreator, model_core.BuildPatched(result))
	if err != nil {
		return nil, 0, 0, util.StatusWrap(err, "Failed to store result")
	}

	resultCode := remoteworker_pb.CurrentState_Completed_SUCCEEDED
	if result.Message.HasFailure() {
		resultCode = remoteworker_pb.CurrentState_Completed_FAILED
	}
	return resultReference, virtualExecutionDuration, resultCode, nil
}
