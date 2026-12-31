package build

import (
	"context"
	"encoding/base64"
	"os"
	"slices"
	"time"
	"unicode/utf8"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	"bonanza.build/pkg/model/render"
	browser_pb "bonanza.build/pkg/proto/browser"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_executewithstorage_pb "bonanza.build/pkg/proto/model/executewithstorage"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/dag"
	dag_grpc "bonanza.build/pkg/storage/dag/grpc"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// evaluationRequest contains the parameters of an evaluation that is
// performed by a remote worker, such as bonanza_builder.
type evaluationRequest struct {
	// Name of the command that is being run, which is used in
	// messages that are logged.
	commandName string
	// Message that is logged while uploading the action and the
	// objects it references.
	uploadDescription string

	// The PKIX public key of the workers that should perform the
	// evaluation in base64 encoded form, and the name of the
	// command line flag through which it was provided.
	workerPKIXPublicKey         string
	workerPKIXPublicKeyFlagName string

	remoteCacheClient  grpc.ClientConnInterface
	credentialHelpers  *credentialhelper.Provider
	referenceFormat    object.ReferenceFormat
	evaluationEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	evaluationEncoder  model_encoding.DeterministicBinaryEncoder
	chunkingParameters chunking.Parameters

	// Limit on the parent objects that the storage server may
	// request from us at the same time while uploading the action.
	// The action can only be uploaded if the references of all
	// objects it references fit within this limit, including ones
	// that already exist in storage.
	maximumUnfinalizedParentsLimit object.Limit

	// If set, keys for which the evaluation function should not be
	// invoked, and the values that should be used instead.
	createdOverrides *model_core.Decodable[model_core.CreatedObject[dag.ObjectContentsWalker]]
	// The keys that should be hoisted when storing results. Unless
	// it is empty, the set is uploaded together with the action, so
	// that the worker uses it to determine how results are
	// partitioned into graphlets.
	hoistedKeys *model_evaluation.HoistedKeys
	// The maximum number of source keys of the footprints that the
	// worker uses, or zero if it should not use footprints.
	maximumFootprintSourceKeys uint32
	// The keys that should be evaluated, of which there must be at
	// least one. Objects that are referenced by the keys are
	// uploaded together with the action.
	requestedKeys []model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], dag.ObjectContentsWalker]

	// The maximum amount of time the worker may spend on performing
	// the evaluation.
	executionTimeout time.Duration
	// If set, a grant that allows workers to obtain credentials for
	// hosts on behalf of the evaluation.
	credentialGrant []byte

	// Encoders of objects that may be created as part of the
	// evaluation, which are embedded into links to the Bonanza
	// Browser, so that it can display them.
	linkedEncoders []protorecord.Built[browser_pb.RecentlyObservedEncoderView]
	// Descriptors of the files that declare the types of keys that
	// are evaluated, which are used to display keys.
	keyFileDescriptors []*reflection.FileDescriptor

	// Encoders and parameters for accessing objects created as part
	// of the evaluation, which are made available through the
	// resulting Evaluation. These may be left unset if the
	// evaluation does not use them.
	directoryEncoder     model_encoding.DeterministicBinaryEncoder
	fileAccessParameters *model_filesystem.FileAccessParameters
	analysisEncoder      model_encoding.DeterministicBinaryEncoder
	starlarkValueEncoder model_encoding.DeterministicBinaryEncoder
}

// createHoistedKeysObject creates the object containing a set of keys
// that should be hoisted, which actions reference. An empty set is
// stored as zero bytes, which is not a valid object. Actions thus leave
// the reference unset if the set is empty, and nil is returned.
func createHoistedKeysObject(hoistedKeys *model_evaluation.HoistedKeys, referenceFormat object.ReferenceFormat, encoder model_encoding.DeterministicBinaryEncoder) (*model_core.Decodable[model_core.CreatedObject[dag.ObjectContentsWalker]], error) {
	if hoistedKeys.IsEmpty() {
		return nil, nil
	}
	createdHoistedKeys, err := model_core.NewDeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_evaluation_pb.HoistedKeysView](
		referenceFormat,
		encoder,
	).CreateObject(model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](hoistedKeys.ToBuilder().Build()))
	if err != nil {
		return nil, err
	}
	return &createdHoistedKeys, nil
}

// performEvaluation uploads an evaluation action to storage, lets a
// remote worker execute it while displaying its progress, and returns
// its outcomes. If evaluation fails, the program is terminated.
func performEvaluation(ctx context.Context, logger logging.Logger, commonFlags *arguments.CommonFlags, request *evaluationRequest) *Evaluation {
	commandName := request.commandName
	remoteCacheClient := request.remoteCacheClient
	referenceFormat := request.referenceFormat
	evaluationEncoders := request.evaluationEncoders
	evaluationEncoder := request.evaluationEncoder
	chunkingParameters := request.chunkingParameters
	createdOverrides := request.createdOverrides
	createdHoistedKeys, err := createHoistedKeysObject(request.hoistedKeys, referenceFormat, evaluationEncoder)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create set of hoisted keys: %s", err))
	}

	// Create marshaled copies of the requested keys, as we need to
	// embed those into bonanza_browser URLs to link to the results.
	requestedKeys := make([]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], 0, len(request.requestedKeys))
	marshaledRequestedKeys := make([][]byte, 0, len(request.requestedKeys))
	requestedKeyWalkersByReference := map[object.LocalReference]dag.ObjectContentsWalker{}
	for _, requestedKey := range request.requestedKeys {
		requestedKeyAny, requestedKeyWalkers := model_core.SortAndSetReferences(requestedKey)
		for i, walker := range requestedKeyWalkers {
			requestedKeyWalkersByReference[requestedKeyAny.OutgoingReferences.GetOutgoingReference(i)] = walker
		}
		requestedKeys = append(requestedKeys, requestedKeyAny)
		marshaledRequestedKeys = append(marshaledRequestedKeys, model_core.MarshalTopLevelMessage(requestedKeyAny))
	}
	requestedKeyCapturer := model_core.ExistingObjectCapturerFunc[object.LocalReference, dag.ObjectContentsWalker](func(reference object.LocalReference) dag.ObjectContentsWalker {
		return requestedKeyWalkersByReference[reference]
	})

	instanceName, err := object.NewInstanceName(commonFlags.RemoteInstanceName)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --remote_instance_name=%#v: %s", commonFlags.RemoteInstanceName, err))
	}
	parsedObjectPool := model_parser.NewParsedObjectPool(
		eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](),
		/* maximumCount = */ 1e3,
		/* maximumSizeBytes = */ 1e5,
	)
	parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester[object.LocalReference](
		parsedObjectPool,
		model_parser.NewDownloadingObjectReader(
			object_namespacemapping.NewNamespaceAddingDownloader(
				object_grpc.NewDownloader(object_pb.NewDownloaderClient(remoteCacheClient)),
				instanceName,
			),
		),
	)

	// Construct an Action message.
	actionMessage, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) (*model_evaluation_pb.ActionBuilder, error) {
		requestedKeyNodes := make([]protorecord.Built[model_evaluation_pb.KeysView], 0, len(requestedKeys))
		for _, requestedKey := range requestedKeys {
			requestedKeyNodes = append(requestedKeyNodes, (&model_evaluation_pb.KeysBuilder{}).
				SetLeaf(model_core.EmbedTopLevelAny(patcher, requestedKeyCapturer, requestedKey).Build()).
				Build())
		}

		// Keep these parameters constant, so that the
		// graphlets that are returned remain comparable
		// across evaluations.
		action := (&model_evaluation_pb.ActionBuilder{}).
			SetRequestedKeys(protorecord.BuildRepeatedMessage(requestedKeyNodes...)).
			SetChunkingParameters(chunkingParameters.ToProto()).
			SetMaximumFootprintSourceKeys(request.maximumFootprintSourceKeys)
		if createdOverrides != nil {
			overridesReference, err := patcher.CaptureAndAddDecodableReference(ctx, *createdOverrides, model_core.WalkableCreatedObjectCapturer)
			if err != nil {
				return nil, err
			}
			action.SetOverridesReference(overridesReference.Build())
		}
		if createdHoistedKeys != nil {
			hoistedKeysReference, err := patcher.CaptureAndAddDecodableReference(ctx, *createdHoistedKeys, model_core.WalkableCreatedObjectCapturer)
			if err != nil {
				return nil, err
			}
			action.SetHoistedKeysReference(hoistedKeysReference.Build())
		}
		return action, nil
	})
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create action message: %s", err))
	}
	createdAction, err := model_core.NewDeterministicMessageObjectCreator[dag.ObjectContentsWalker, model_evaluation_pb.ActionView](
		referenceFormat,
		evaluationEncoder,
	).CreateObject(model_core.BuildPatched(actionMessage))
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create action object: %s", err))
	}

	logger.Info(formatted.Text(request.uploadDescription))
	actionReference := createdAction.Value.GetLocalReference()
	actionGlobalReference := instanceName.WithLocalReference(actionReference)
	dagUploader := dag_grpc.NewUploader(
		dag_pb.NewUploaderClient(remoteCacheClient),
		semaphore.NewWeighted(10),
		request.maximumUnfinalizedParentsLimit,
	)
	if err := dagUploader.UploadDAG(
		ctx,
		actionGlobalReference,
		model_core.NewCreatedObjectContentsWalker(createdAction.Value),
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to upload action: %s", err))
	}

	clientPrivateKeyData, err := os.ReadFile(commonFlags.RemoteExecutorClientPrivateKey)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to read --remote_executor_client_private_key=%#v: %s", commonFlags.RemoteExecutorClientPrivateKey, err))
	}
	clientPrivateKey, err := crypto.ParsePEMWithPKCS8ECDHPrivateKey(clientPrivateKeyData)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse --remote_executor_client_private_key=%#v: %s", commonFlags.RemoteExecutorClientPrivateKey, err))
	}

	clientCertificateChainData, err := os.ReadFile(commonFlags.RemoteExecutorClientCertificateChain)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to read --remote_executor_client_certificate_chain=%#v: %s", commonFlags.RemoteExecutorClientCertificateChain, err))
	}
	clientCertificateChain, err := crypto.ParsePEMWithCertificateChain(clientCertificateChainData)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse --remote_executor_client_certificate_chain=%#v: %s", commonFlags.RemoteExecutorClientCertificateChain, err))
	}

	remoteExecutorClient, err := commands.NewGRPCClient(commonFlags.RemoteExecutor, request.credentialHelpers)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create gRPC client for --remote_executor=%#v: %s", commonFlags.RemoteExecutor, err))
	}
	workerClient := model_executewithstorage.NewNamespaceAddingClient(
		model_executewithstorage.NewClient(
			remoteexecution.NewProtoClient[*model_executewithstorage_pb.ActionBuilder, model_executewithstorage_pb.EventView, model_executewithstorage_pb.ResultView](
				remoteexecution.NewRemoteClient(
					remoteexecution_pb.NewExecutionClient(remoteExecutorClient),
					clientPrivateKey,
					clientCertificateChain,
					clock.SystemClock,
				),
				(model_executewithstorage_pb.ActionView{}).Type(),
			),
		),
		object.Namespace{
			InstanceName:    instanceName,
			ReferenceFormat: referenceFormat,
		},
	)

	workerPKIXPublicKey, err := base64.StdEncoding.DecodeString(request.workerPKIXPublicKey)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to base64 decode --%s: %s", request.workerPKIXPublicKeyFlagName, err))
	}
	workerECDHPublicKey, err := crypto.ParsePKIXECDHPublicKey(workerPKIXPublicKey)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse --%s: %s", request.workerPKIXPublicKeyFlagName, err))
	}

	decodableActionReference := model_core.CopyDecodable(createdAction, actionReference)
	actionReferenceStr := model_core.DecodableLocalReferenceToString(decodableActionReference)
	actionLink := formatted.Text(actionReferenceStr)
	// Embed all encoders that are used by the build into links to
	// the Bonanza Browser, so that it can display any of the objects
	// created by the build.
	browser := newBrowserLinker(
		commonFlags.BrowserUrl,
		(&browser_pb.LinkedEncodersBuilder{}).
			SetEncoders(protorecord.BuildRepeatedMessage(
				append(
					[]protorecord.Built[browser_pb.RecentlyObservedEncoderView]{
						newLinkedEncoder("executewithstorage.Action", "action_encoders", evaluationEncoders),
					},
					request.linkedEncoders...,
				)...,
			)),
	)
	objectPathPrefix := []string{
		"object",
		instanceName.AsURLSafeComponent(),
		referenceFormat.ToProto().String(),
	}
	evaluationActionType := model_evaluation_pb.ActionView{}.Type()
	if actionURL, ok := browser.getURL(
		slices.Concat(
			objectPathPrefix,
			[]string{actionReferenceStr, messagetype_pb.Name(evaluationActionType)},
		)...,
	); ok {
		actionLink = formatted.Link(actionURL, actionLink)
	}

	// Evaluation keys, and the progress reported while
	// evaluating them, are displayed in a generic way.
	keyRegistry := util.Must(reflection.NewRegistry(request.keyFileDescriptors...))
	messageFormatter := messageFormatter{
		renderer: render.Renderer{
			Pretty:          commonFlags.MessageFormat == arguments.MessageFormat_Pretty,
			ReferenceFormat: &referenceFormat,
			Registry:        keyRegistry,
		},
		browser:          browser,
		objectPathPrefix: objectPathPrefix,
	}

	logger.Info(formatted.Join(formatted.Text("Performing "+commandName+" "), actionLink))
	var resultReference *model_core.Decodable[object.LocalReference]
	var errEvaluation error
	namespace := object.Namespace{
		InstanceName:    instanceName,
		ReferenceFormat: referenceFormat,
	}
	progressReader := model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](evaluationEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.ProgressView](),
		),
	)
	progressLinesWritten := 0
	for update := range workerClient.RunAction(
		context.Background(),
		workerECDHPublicKey,
		&model_executewithstorage.Action[object.LocalReference]{
			Reference: &decodableActionReference,
			Encoders:  evaluationEncoders,
			Type:      util.Must(protorecord.NewKey(evaluationActionType)),

			CredentialGrant: request.credentialGrant,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			ExecutionTimeout: durationpb.New(request.executionTimeout),
		}.Build(),
		&resultReference,
		&errEvaluation,
	) {
		if update.Stage == remoteexecution.ExecutionStageSchedulerUnavailable {
			// Report this above the progress lines, as
			// those are replaced on every update.
			logger.RemovePreviousLines(progressLinesWritten)
			progressLinesWritten = 0
			logger.Info(formatted.Text("Scheduler is unavailable, retrying"))
		}
		if !update.HasEvent {
			continue
		}

		// The worker does not provide a progress reference if the
		// progress message is empty.
		progressReference := update.Event
		progress := model_core.NewSimpleMessage[object.LocalReference](model_evaluation_pb.ProgressView{})
		if progressReference != nil {
			var err error
			progress, err = progressReader.ReadObject(context.Background(), *progressReference)
			if err != nil {
				if status.Code(err) == codes.Unavailable {
					// Storage may be unavailable
					// for the same reason as the
					// scheduler. Display the next
					// progress message instead.
					continue
				}
				logger.Fatal(formatted.Textf("Failed to read progress message: %s", err))
			}
		}
		logger.RemovePreviousLines(progressLinesWritten)
		progressLinesWritten = 0

		logger.Info(formatted.Textf(
			"🚧 %d   🚦 %d   🚗💨 %d   🏁 %d   📤 %d   🌍 %d",
			progress.Message.GetBlockedKeysCount(),
			progress.Message.GetEvaluatableKeysCount(),
			uint64(progress.Message.GetOldestEvaluatingKeys().Len())+progress.Message.GetAdditionalEvaluatingKeysCount(),
			progress.Message.GetEvaluatedKeysCount(),
			progress.Message.GetUploadingKeysCount(),
			progress.Message.GetCompletedKeysCount(),
		))
		progressLinesWritten++

		// Determine how many currently evaluating keys we want
		// to display in the terminal. If we can't display all
		// of them (or if the server wasn't able to fit all of
		// them in the progress event), we'll display the number
		// not shown at the bottom of the screen.
		evaluatingKeysToDisplay := progress.Message.GetOldestEvaluatingKeys()
		additionalEvaluatingKeysCount := progress.Message.GetAdditionalEvaluatingKeysCount()
		// Progress messages are written to stderr, prefixed
		// with the logger's prefix for informational messages.
		// Prevent lines from wrapping, as that would cause
		// them to be removed incorrectly.
		terminalColumns, terminalLines, err := term.GetSize(int(os.Stderr.Fd()))
		if err != nil {
			terminalColumns, terminalLines = 80, 24
		}
		messageColumns := max(terminalColumns-utf8.RuneCountInString(logging.InfoPrefix), 0)
		maximumEvaluatingKeysToDisplay := terminalLines - progressLinesWritten - 1
		if additionalEvaluatingKeysCount > 0 || evaluatingKeysToDisplay.Len() > maximumEvaluatingKeysToDisplay {
			maximumEvaluatingKeysToDisplay--
		}
		if maximumEvaluatingKeysToDisplay < 0 {
			maximumEvaluatingKeysToDisplay = 0
		}
		evaluatingKeysToDisplayCount := evaluatingKeysToDisplay.Len()
		if evaluatingKeysToDisplayCount > maximumEvaluatingKeysToDisplay {
			additionalEvaluatingKeysCount += uint64(evaluatingKeysToDisplayCount) - uint64(maximumEvaluatingKeysToDisplay)
			evaluatingKeysToDisplayCount = maximumEvaluatingKeysToDisplay
		}

		longestType := 0
		for evaluatingKey := range progress.Message.GetOldestEvaluatingKeys().Values() {
			if l := len(getAbbreviatedTypeName(evaluatingKey.GetKey().GetValue().GetType().String())); longestType < l {
				longestType = l
			}
		}

		for i, evaluatingKey := range evaluatingKeysToDisplay.All() {
			if i >= evaluatingKeysToDisplayCount {
				break
			}
			logger.Info(
				formatted.Truncate(
					messageColumns,
					formatEvaluatingKeyProgress(
						formatKey(
							namespace,
							model_core.Nested(progress, evaluatingKey.GetKey()),
							&messageFormatter,
							browser,
							/* outcomesReference = */ nil,
							longestType,
						),
						evaluatingKey.GetKey().GetValue().GetType().String(),
						evaluatingKey.GetProgress(),
						&messageFormatter,
						messageColumns,
					),
				),
			)
			progressLinesWritten++
		}

		if additionalEvaluatingKeysCount > 0 {
			logger.Info(formatted.Textf("  ... and %d more", additionalEvaluatingKeysCount))
			progressLinesWritten++
		}
	}
	if errEvaluation != nil {
		logger.Fatal(formatted.Textf("Failed to perform %s: %s", commandName, errEvaluation))
	}
	logger.RemovePreviousLines(progressLinesWritten)

	resultReader := model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](evaluationEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.ResultView](),
		),
	)

	// The worker does not return a result reference if the result
	// message is empty.
	result := model_core.NewSimpleMessage[object.LocalReference](model_evaluation_pb.ResultView{})
	if resultReference != nil {
		var err error
		result, err = resultReader.ReadObject(context.Background(), *resultReference)
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to read result message: %s", err))
		}
	}

	var outcomesReference *model_core.Decodable[object.LocalReference]
	if rm := result.Message.GetOutcomesReference(); rm.IsSet() {
		r, err := model_core.FlattenDecodableReference(model_core.Nested(result, rm))
		if err != nil {
			logger.Fatal(formatted.Textf("Invalid evaluations reference: %s", err))
		}
		outcomesReference = &r
	}

	evaluation := &Evaluation{
		namespace:                namespace,
		browser:                  browser,
		referenceFormat:          referenceFormat,
		parsedObjectPoolIngester: parsedObjectPoolIngester,
		fileChunkReaderSemaphore: semaphore.NewWeighted(fileChunkReaderConcurrency),
		evaluationEncoder:        evaluationEncoder,
		directoryEncoder:         request.directoryEncoder,
		fileAccessParameters:     request.fileAccessParameters,
		analysisEncoder:          request.analysisEncoder,
		starlarkValueEncoder:     request.starlarkValueEncoder,
		requestedKeys:            requestedKeys,
		marshaledRequestedKeys:   marshaledRequestedKeys,
		outcomesReference:        outcomesReference,
		resultReference:          resultReference,
	}

	if f := result.Message.GetFailure(); f.IsSet() {
		// Even if evaluation failed, there may be outcomes of
		// keys that were evaluated. Allow these to be inspected.
		for i := range requestedKeys {
			if resultsLink, ok := evaluation.GetResultsLink(i); ok {
				logger.Info(formatted.Join(formatted.Text("Got partial results "), resultsLink))
			}
		}
		printStackTrace(namespace, model_core.Nested(result, f.GetStackTraceKeys()), logger, &messageFormatter, browser, outcomesReference)
		logger.Fatal(formatted.Textf("Failed to perform %s: %s", commandName, status.FromProto(f.GetStatus().ToProto())))
	}
	return evaluation
}
