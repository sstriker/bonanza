package evaluation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/buffered"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	model_tag_pb "bonanza.build/pkg/proto/model/tag"
	"bonanza.build/pkg/storage/object"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"
	tag_namespacemapping "bonanza.build/pkg/storage/tag/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// overrideValue is the value of a key for which an override is present.
type overrideValue struct {
	keyReference object.LocalReference
	value        model_core.TopLevelMessage[[]byte, buffered.Reference]
}

// executorSession contains everything that the executor derives from an
// action, except for the keys that are requested. If the action evaluates
// keys on behalf of another builder, it is reused by subsequent actions
// that do so for the same build.
type executorSession struct {
	executor        *executor
	action          *model_executewithstorage.NamespacedAction
	referenceFormat object.ReferenceFormat

	objectPool               *buffered.ObjectPool
	objectManager            model_core.ObjectManager[buffered.Reference, buffered.ReferenceMetadata]
	objectExporter           model_core.ObjectExporter[buffered.Reference, object.LocalReference]
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[buffered.Reference]

	deterministicEncoder model_encoding.DeterministicBinaryEncoder
	keyedEncoder         model_encoding.KeyedBinaryEncoder
	keysReader           model_parser.MessageObjectReader[buffered.Reference, list_pb.ListView[model_evaluation_pb.KeysView]]
	graphletReader       model_parser.MessageObjectReader[buffered.Reference, model_evaluation_pb.GraphletView]

	// Cancels the goroutine that writes objects to storage.
	stopSendingObjects context.CancelFunc
	// Closed when that goroutine terminates. Any error with which it
	// failed is stored in sendingObjectsError.
	sendingObjectsStopped chan struct{}
	sendingObjectsError   error

	// Fields below are set by loadAction().
	isLoaded                           bool
	chunkingParameters                 chunking.Parameters
	hoistedKeys                        *HoistedKeys
	valueGranularityTagKeyReference    object.LocalReference
	graphletGranularityTagKeyReference object.LocalReference
	overrideValues                     []overrideValue

	// The RecursiveComputer that was used by the previous action, and
	// the state it shares with ones that replace it.
	recursiveComputer         *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]
	supersededEvaluationState *supersededEvaluationState[buffered.Reference]
}

// newExecutorSession creates an executorSession for an action, without
// reading the action itself.
func (e *executor) newExecutorSession(action *model_executewithstorage.NamespacedAction) (*executorSession, error) {
	if action.Type != actionObjectType {
		return nil, status.Error(codes.InvalidArgument, "This worker cannot execute actions of this type")
	}

	referenceFormat := action.Namespace.ReferenceFormat
	deterministicEncoder, err := e.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to create deterministic action encoder")
	}
	keyedEncoder, err := e.binaryEncoderFactory.NewKeyedBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to create keyed action encoder")
	}

	// Objects created during evaluation are buffered in memory, and
	// written to storage in the background.
	evictionSet, err := eviction.NewSetFromConfiguration[object.LocalReference](e.bufferedObjectsCacheReplacementPolicy)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to create eviction set for buffered objects")
	}
	objectPool := buffered.NewObjectPool(
		e.bufferedObjectsLimit,
		eviction.NewMetricsSet(evictionSet, "BufferedObjectPool"),
	)

	parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester[buffered.Reference](
		e.parsedObjectPool,
		buffered.NewObjectReader(
			model_parser.NewDownloadingObjectReader(
				object_namespacemapping.NewNamespaceAddingDownloader(e.objectDownloader, action.Namespace.InstanceName),
			),
			objectPool,
		),
	)
	return &executorSession{
		executor:        e,
		action:          action,
		referenceFormat: referenceFormat,

		objectPool:               objectPool,
		objectManager:            buffered.NewObjectManager(objectPool),
		objectExporter:           buffered.ObjectExporter,
		parsedObjectPoolIngester: parsedObjectPoolIngester,

		deterministicEncoder: deterministicEncoder,
		keyedEncoder:         keyedEncoder,
		keysReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_pb.KeysView]](),
			),
		),
		graphletReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.GraphletView](),
			),
		),

		supersededEvaluationState: newSupersededEvaluationState[buffered.Reference](),
	}, nil
}

// startSendingObjects starts writing objects to storage. This continues
// until close() is called, as a pool can only do this once. It may thus
// outlive the action for which the session was created.
func (s *executorSession) startSendingObjects() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stopSendingObjects = cancel
	s.sendingObjectsStopped = make(chan struct{})
	go func() {
		s.sendingObjectsError = s.objectPool.SendQueuedObjects(ctx, s.executor.dagUploaderClient, s.action.Namespace)
		close(s.sendingObjectsStopped)
	}()
}

// isSendingObjects returns whether objects are still being written to
// storage. This is not the case if the connection to storage was lost
// while no action was using the session.
func (s *executorSession) isSendingObjects() bool {
	select {
	case <-s.sendingObjectsStopped:
		return false
	default:
		return true
	}
}

// waitForSendingObjectsError blocks until writing objects to storage
// fails, or the context is cancelled.
func (s *executorSession) waitForSendingObjectsError(ctx context.Context) error {
	select {
	case <-s.sendingObjectsStopped:
		return s.sendingObjectsError
	case <-ctx.Done():
		return nil
	}
}

// close stops writing objects to storage. Objects that have not been
// written yet are discarded.
func (s *executorSession) close() {
	s.stopSendingObjects()
	<-s.sendingObjectsStopped
}

// getFanOutKey returns the key under which the session can be stored in
// fanOutSessionCache. Other parameters of the action, such as overrides,
// are identical for all actions that are created by the same build.
func (s *executorSession) getFanOutKey(fanOut model_evaluation_pb.Action_FanOutView) (fanOutSessionKey, error) {
	objectFormat, err := protorecord.Marshal(
		(&model_tag_pb.CommonKeyDataBuilder{}).
			SetReferenceFormat(s.referenceFormat.ToProto()).
			SetObjectEncoders(protorecord.NewEmbedded(s.action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") })).
			Build(),
	)
	if err != nil {
		return fanOutSessionKey{}, err
	}
	return fanOutSessionKey{
		buildID:      string(fanOut.GetBuildId()),
		instanceName: s.action.Namespace.InstanceName.String(),
		objectFormat: string(objectFormat),
	}, nil
}

// readAction reads the message of an action.
func (s *executorSession) readAction(ctx context.Context, action *model_executewithstorage.NamespacedAction) (model_core.Message[model_evaluation_pb.ActionView, buffered.Reference], error) {
	if action.Reference == nil {
		// An action that is not backed by an object is empty.
		return model_core.NewSimpleMessage[buffered.Reference](model_evaluation_pb.ActionView{}), nil
	}
	return model_parser.LookupParsedObjectReader(
		s.parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[buffered.Reference](s.deterministicEncoder),
			model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.ActionView](),
		),
	).ReadObject(
		ctx,
		model_core.CopyDecodable(
			*action.Reference,
			s.objectExporter.ImportReference(action.Reference.Value),
		),
	)
}

// loadAction obtains the parameters, overrides and set of hoisted keys
// of an action.
func (s *executorSession) loadAction(ctx context.Context, actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]) error {
	var err error
	s.chunkingParameters, err = chunking.NewParametersFromView(actionMessage.Message.GetChunkingParameters(), s.referenceFormat)
	if err != nil {
		return util.StatusWrap(err, "Invalid chunking parameters")
	}

	// Keys for which we have overrides in place.
	evaluationsReader := model_parser.LookupParsedObjectReader(
		s.parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[buffered.Reference](s.deterministicEncoder),
			model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_pb.EvaluationsView]](),
		),
	)
	overrides, err := model_parser.DereferenceList(
		ctx,
		evaluationsReader,
		model_core.Nested(actionMessage, actionMessage.Message.GetOverridesReference()),
		/* requireNonEmpty = */ false,
	)
	if err != nil {
		return err
	}

	// Compute a hash of all the keys for which overrides
	// are present, as this determines the shape of the
	// build graph. This hash needs to be included in the
	// hashes of cache tags.
	var errIterOverrideKeys error
	keyReferencesWithOverridesHasher := sha256.New()
	var previousKeyReferenceWithOverride []byte
	for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterOverrideKeys) {
		keyReference, err := s.referenceFormat.NewLocalReference(override.Message.GetKeyReference())
		if err != nil {
			return err
		}
		rawKeyReference := keyReference.GetRawReference()
		if bytes.Compare(previousKeyReferenceWithOverride, rawKeyReference) >= 0 {
			return status.Error(codes.InvalidArgument, "Overrides are not sorted by key reference, or contain duplicates")
		}
		previousKeyReferenceWithOverride = rawKeyReference
		keyReferencesWithOverridesHasher.Write(rawKeyReference)
	}
	if errIterOverrideKeys != nil {
		return errIterOverrideKeys
	}

	// Load the set of keys that should be hoisted. If none
	// is provided, all keys are hoisted.
	if hoistedKeysReference := actionMessage.Message.GetHoistedKeysReference(); hoistedKeysReference.IsSet() {
		hoistedKeysMessage, err := model_parser.Dereference(
			ctx,
			model_parser.LookupParsedObjectReader(
				s.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[buffered.Reference](s.deterministicEncoder),
					model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.HoistedKeysView](),
				),
			),
			model_core.Nested(actionMessage, hoistedKeysReference),
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to read set of hoisted keys")
		}
		s.hoistedKeys, err = NewHoistedKeysFromView(hoistedKeysMessage.Message)
		if err != nil {
			return util.StatusWrap(err, "Invalid set of hoisted keys")
		}
	}

	cacheTagSignaturePublicKey := s.executor.cacheTagSignaturePrivateKey.Public().(ed25519.PublicKey)
	commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).
		SetSignaturePublicKey(crypto.MarshalPKIXEd25519PublicKey(cacheTagSignaturePublicKey)).
		SetReferenceFormat(s.referenceFormat.ToProto()).
		SetObjectEncoders(protorecord.NewEmbedded(s.action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") }))
	actionTagKeyData := (&model_evaluation_cache_pb.ActionTagKeyDataBuilder{}).
		SetCommonTagKeyData(commonTagKeyData.Build()).
		SetKeyReferencesWithOverridesHash(keyReferencesWithOverridesHasher.Sum(nil)).
		SetChunkingParameters(protorecord.NewEmbedded(actionMessage.Message.GetChunkingParameters(), func(int) *int { panic("action tag key data cannot contain references") }))

	s.valueGranularityTagKeyReference, s.graphletGranularityTagKeyReference, err = getCacheGranularities(
		s.hoistedKeys,
		s.executor.impureKeyTypes,
		actionTagKeyData,
		s.referenceFormat,
	)
	if err != nil {
		return err
	}

	// Obtain the values of keys for which overrides are present.
	var errIterRegisterOverrides error
	for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterRegisterOverrides) {
		keyReference, err := s.referenceFormat.NewLocalReference(override.Message.GetKeyReference())
		if err != nil {
			return err
		}
		evaluation, err := GraphletGetEvaluation(ctx, s.graphletReader, model_core.Nested(override, override.Message.GetGraphlet()))
		if err != nil {
			return err
		}
		value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		if err != nil {
			return err
		}
		s.overrideValues = append(s.overrideValues, overrideValue{
			keyReference: keyReference,
			value:        value,
		})
	}
	if errIterRegisterOverrides != nil {
		return errIterRegisterOverrides
	}
	s.isLoaded = true
	return nil
}

// readRequestedKeys returns the keys that an action requests.
func (s *executorSession) readRequestedKeys(ctx context.Context, actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]) ([]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference], error) {
	var errIter error
	var requestedKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference]
	for requestedKeyNode := range btree.AllLeaves(ctx, s.keysReader, model_core.Nested(actionMessage, actionMessage.Message.GetRequestedKeys()), &errIter) {
		requestedKey, err := model_core.FlattenAny(requestedKeyNode)
		if err != nil {
			return nil, err
		}
		requestedKeys = append(requestedKeys, requestedKey)
	}
	return requestedKeys, errIter
}

// newRecursiveComputer creates a RecursiveComputer, having the keys for
// which overrides are present registered.
func (s *executorSession) newRecursiveComputer(queues RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]) (*RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], error) {
	cacheTagSignaturePublicKey := s.executor.cacheTagSignaturePrivateKey.Public().(ed25519.PublicKey)
	recursiveComputer := NewRecursiveComputer(
		NewLeakCheckingComputer(
			s.executor.computerFactory.NewComputer(
				s.action.Namespace,
				s.parsedObjectPoolIngester,
				s.objectExporter,
				s.chunkingParameters,
			),
			s.executor.registry,
			s.referenceFormat,
		),
		queues,
		s.referenceFormat,
		s.chunkingParameters,
		s.objectManager,
		model_tag.NewBoundStore(
			model_tag.NewObjectImportingBoundResolver(
				model_tag.NewStorageBackedBoundResolver(
					tag_namespacemapping.NewNamespaceAddingResolver(
						s.executor.tagResolver,
						object.Namespace{
							InstanceName:    s.action.Namespace.InstanceName,
							ReferenceFormat: s.referenceFormat,
						},
					),
					*(*[ed25519.PublicKeySize]byte)(cacheTagSignaturePublicKey),
				),
				s.objectExporter,
			),
			buffered.NewTagBoundUpdater(
				s.objectPool,
				s.executor.cacheTagSignaturePrivateKey,
				s.executor.clock,
			),
		),
		s.valueGranularityTagKeyReference,
		s.graphletGranularityTagKeyReference,
		s.graphletReader,
		model_parser.LookupParsedObjectReader(
			s.parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](s.keyedEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_cache_pb.LookupResultView](),
			),
		),
		model_parser.LookupParsedObjectReader(
			s.parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](s.deterministicEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_cache_pb.LookupResult_InitialView](),
			),
		),
		s.keysReader,
		s.deterministicEncoder,
		s.keyedEncoder,
		s.executor.clock,
		s.executor.cacheLookupResultIndirectionMaximumAge,
		s.hoistedKeys,
		s.executor.impureKeyTypes,
	)
	for _, override := range s.overrideValues {
		if err := recursiveComputer.OverrideKeyState(override.keyReference, override.value); err != nil {
			return nil, err
		}
	}
	return recursiveComputer, nil
}
