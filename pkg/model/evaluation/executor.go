package evaluation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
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
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/object"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"
	"bonanza.build/pkg/storage/tag"
	tag_namespacemapping "bonanza.build/pkg/storage/tag/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/program"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	executorPrometheusMetrics sync.Once

	evaluationRestartsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "executor_restarts_total",
			Help:      "Number of builds that were performed once more, as they were superseded",
		},
	)
)

// ComputerFactory is called into by the executor to obtain an instance
// of Computer whenever an evaluation request is received.
//
// The values of the keys that the client overrides are provided by
// key reference, so that the factory can validate those that the build
// relies on before any of them are used. Values that depend on
// overrides are reused based on the values of the overrides alone.
type ComputerFactory[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	NewComputer(
		ctx context.Context,
		namespace object.Namespace,
		parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference],
		objectExporter model_core.ObjectExporter[TReference, object.LocalReference],
		chunkingParameters chunking.Parameters,
		credentialGrant []byte,
		overrides map[object.LocalReference]model_core.TopLevelMessage[[]byte, TReference],
	) (Computer[TReference, TMetadata], BackgroundTask, error)
}

// BackgroundTask is returned by ComputerFactory.NewComputer() for work
// that needs to be performed in the background for as long as the
// build runs, such as renewing the build's access to credentials. If
// it returns an error, the build fails with that error. It must return
// once its context is done.
type BackgroundTask func(ctx context.Context) error

// NoBackgroundTask is a BackgroundTask for builds that need no work to
// be performed in the background.
func NoBackgroundTask(ctx context.Context) error {
	return nil
}

type executor struct {
	objectDownloader                       object.Downloader[object.GlobalReference]
	computerFactory                        ComputerFactory[buffered.Reference, *model_core.LeakCheckingReferenceMetadata[buffered.ReferenceMetadata]]
	evaluationQueuesFactory                RecursiveComputerEvaluationQueuesFactory[buffered.Reference, buffered.ReferenceMetadata]
	parsedObjectPool                       *model_parser.ParsedObjectPool
	dagUploaderClient                      dag_pb.UploaderClient
	bufferedObjectsLimit                   object.Limit
	bufferedObjectsCacheReplacementPolicy  eviction_pb.CacheReplacementPolicy
	tagResolver                            tag.Resolver[object.Namespace]
	cacheTagSignaturePrivateKey            ed25519.PrivateKey
	uploadConcurrency                      uint32
	maximumAwaitingUploadKeys              uint64
	maximumResidentKeys                    uint64
	cacheLookupResultIndirectionMaximumAge time.Duration
	minimumCachedGraphletHeight            uint32
	binaryEncoderFactory                   model_encoding.BinaryEncoderFactory
	clock                                  clock.Clock
	registry                               *reflection.Registry
	captureMetadataStackTraces             bool
}

// NewExecutor creates a remote worker that is capable of executing
// remote evaluation requests.
func NewExecutor(
	objectDownloader object.Downloader[object.GlobalReference],
	computerFactory ComputerFactory[buffered.Reference, *model_core.LeakCheckingReferenceMetadata[buffered.ReferenceMetadata]],
	evaluationQueuesFactory RecursiveComputerEvaluationQueuesFactory[buffered.Reference, buffered.ReferenceMetadata],
	parsedObjectPool *model_parser.ParsedObjectPool,
	dagUploaderClient dag_pb.UploaderClient,
	bufferedObjectsLimit object.Limit,
	bufferedObjectsCacheReplacementPolicy eviction_pb.CacheReplacementPolicy,
	tagResolver tag.Resolver[object.Namespace],
	cacheTagSignaturePrivateKey ed25519.PrivateKey,
	uploadConcurrency uint32,
	maximumAwaitingUploadKeys uint64,
	maximumResidentKeys uint64,
	cacheLookupResultIndirectionMaximumAge time.Duration,
	minimumCachedGraphletHeight uint32,
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	clock clock.Clock,
	registry *reflection.Registry,
	captureMetadataStackTraces bool,
) remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]] {
	executorPrometheusMetrics.Do(func() {
		prometheus.MustRegister(evaluationRestartsTotal)
	})

	return &executor{
		objectDownloader:                       objectDownloader,
		computerFactory:                        computerFactory,
		evaluationQueuesFactory:                evaluationQueuesFactory,
		parsedObjectPool:                       parsedObjectPool,
		dagUploaderClient:                      dagUploaderClient,
		bufferedObjectsLimit:                   bufferedObjectsLimit,
		bufferedObjectsCacheReplacementPolicy:  bufferedObjectsCacheReplacementPolicy,
		tagResolver:                            tagResolver,
		cacheTagSignaturePrivateKey:            cacheTagSignaturePrivateKey,
		uploadConcurrency:                      uploadConcurrency,
		maximumAwaitingUploadKeys:              maximumAwaitingUploadKeys,
		maximumResidentKeys:                    maximumResidentKeys,
		cacheLookupResultIndirectionMaximumAge: cacheLookupResultIndirectionMaximumAge,
		minimumCachedGraphletHeight:            minimumCachedGraphletHeight,
		binaryEncoderFactory:                   binaryEncoderFactory,
		clock:                                  clock,
		registry:                               registry,
		captureMetadataStackTraces:             captureMetadataStackTraces,
	}
}

func (executor) CheckReadiness(ctx context.Context) error {
	return nil
}

var actionObjectType = util.Must(protorecord.NewKey(model_evaluation_pb.ActionView{}.Type()))

func (e *executor) Execute(ctx context.Context, action *model_executewithstorage.NamespacedAction, executionTimeout time.Duration, executionEvents chan<- *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], time.Duration, remoteworker_pb.CurrentState_Completed_Result, error) {
	// Objects created during evaluation are buffered in memory,
	// and written to storage in the background. If writing fails,
	// evaluation is interrupted and the error is returned.
	evictionSet, err := eviction.NewSetFromConfiguration[object.LocalReference](e.bufferedObjectsCacheReplacementPolicy)
	if err != nil {
		return nil, 0, 0, util.StatusWrap(err, "Failed to create eviction set for buffered objects")
	}
	objectPool := buffered.NewObjectPool(
		e.bufferedObjectsLimit,
		eviction.NewMetricsSet(evictionSet, "BufferedObjectPool"),
	)
	var resultReference *model_core.Decodable[object.LocalReference]
	var resultCode remoteworker_pb.CurrentState_Completed_Result
	if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			return objectPool.SendQueuedObjects(ctx, e.dagUploaderClient, action.Namespace)
		})

		var err error
		resultReference, resultCode, err = e.execute(ctx, action, executionEvents, objectPool)
		return err
	}); err != nil {
		return nil, 0, 0, err
	}
	return resultReference, 0, resultCode, nil
}

func (e *executor) execute(ctx context.Context, action *model_executewithstorage.NamespacedAction, executionEvents chan<- *model_core.Decodable[object.LocalReference], objectPool *buffered.ObjectPool) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, error) {
	if action.Type != actionObjectType {
		return nil, 0, status.Error(codes.InvalidArgument, "This worker cannot execute actions of this type")
	}

	instanceName := action.Namespace.InstanceName
	referenceFormat := action.Namespace.ReferenceFormat

	deterministicActionEncoder, err := e.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, 0, util.StatusWrap(err, "Failed to create deterministic action encoder")
	}
	keyedActionEncoder, err := e.binaryEncoderFactory.NewKeyedBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, 0, util.StatusWrap(err, "Failed to create keyed action encoder")
	}
	progressCreator := model_core.NewDeterministicMessageObjectCreator[buffered.ReferenceMetadata, model_evaluation_pb.ProgressView](referenceFormat, deterministicActionEncoder)
	evaluationsCreator := model_core.NewDeterministicMessageObjectCreator[buffered.ReferenceMetadata, list_pb.ListView[model_evaluation_pb.EvaluationsView]](referenceFormat, deterministicActionEncoder)
	resultCreator := model_core.NewDeterministicMessageObjectCreator[buffered.ReferenceMetadata, model_evaluation_pb.ResultView](referenceFormat, deterministicActionEncoder)

	objectManager := buffered.NewObjectManager(objectPool)
	objectExporter := buffered.ObjectExporter
	resultMessage := model_core.MustBuildPatchedMessage(func(resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ResultBuilder {
		result := (&model_evaluation_pb.ResultBuilder{}).
			SetMinimumCachedGraphletHeight(e.minimumCachedGraphletHeight)
		setFailure := func(s *status.Status) {
			result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).Build())
		}
		parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester[buffered.Reference](
			e.parsedObjectPool,
			buffered.NewObjectReader(
				model_parser.NewDownloadingObjectReader(
					object_namespacemapping.NewNamespaceAddingDownloader(e.objectDownloader, instanceName),
				),
				objectPool,
			),
		)
		actionReader := model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.ActionView](),
			),
		)
		// An action that is not backed by an object is empty.
		actionMessage := model_core.NewSimpleMessage[buffered.Reference](model_evaluation_pb.ActionView{})
		if action.Reference != nil {
			var err error
			actionMessage, err = actionReader.ReadObject(
				ctx,
				model_core.CopyDecodable(
					*action.Reference,
					objectExporter.ImportReference(action.Reference.Value),
				),
			)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
		}
		chunkingParameters, err := chunking.NewParametersFromView(actionMessage.Message.GetChunkingParameters(), referenceFormat)
		if err != nil {
			setFailure(status.Convert(util.StatusWrap(err, "Invalid chunking parameters")))
			return result
		}

		// Keys for which we have overrides in place.
		evaluationsReader := model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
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
			setFailure(status.Convert(err))
			return result
		}

		// Compute a hash of all the keys for which overrides
		// are present, as this determines the shape of the
		// build graph. This hash needs to be included in the
		// hashes of cache tags.
		var errIterOverrideKeys error
		keyReferencesWithOverridesHasher := sha256.New()
		var previousKeyReferenceWithOverride []byte
		for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterOverrideKeys) {
			keyReference, err := referenceFormat.NewLocalReference(override.Message.GetKeyReference())
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			rawKeyReference := keyReference.GetRawReference()
			if bytes.Compare(previousKeyReferenceWithOverride, rawKeyReference) >= 0 {
				setFailure(status.New(codes.InvalidArgument, "Overrides are not sorted by key reference, or contain duplicates"))
				return result
			}
			previousKeyReferenceWithOverride = rawKeyReference
			keyReferencesWithOverridesHasher.Write(rawKeyReference)
		}
		if errIterOverrideKeys != nil {
			setFailure(status.Convert(errIterOverrideKeys))
			return result
		}

		// Load the set of keys that should be hoisted. Actions
		// leave the reference unset if the set is empty.
		hoistedKeys := NewHoistedKeys(nil)
		if hoistedKeysReference := actionMessage.Message.GetHoistedKeysReference(); hoistedKeysReference.IsSet() {
			hoistedKeysMessage, err := model_parser.Dereference(
				ctx,
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.HoistedKeysView](),
					),
				),
				model_core.Nested(actionMessage, hoistedKeysReference),
			)
			if err != nil {
				setFailure(status.Convert(util.StatusWrap(err, "Failed to read set of hoisted keys")))
				return result
			}
			hoistedKeys, err = NewHoistedKeysFromView(hoistedKeysMessage.Message)
			if err != nil {
				setFailure(status.Convert(util.StatusWrap(err, "Invalid set of hoisted keys")))
				return result
			}
		}

		// Footprints are used if the client asks for them, with
		// at most the number of source keys that builders
		// permit. They are not part of any tag key, so that
		// builds share graphlets and values regardless.
		footprintLimits := FootprintLimits{
			MaximumSourceKeys:  min(actionMessage.Message.GetMaximumFootprintSourceKeys(), MaximumFootprintSourceKeys),
			MaximumValueLeaves: MaximumFootprintValueLeaves,
			MaximumImpureKeys:  MaximumFootprintImpureKeys,
		}

		cacheTagSignaturePublicKey := e.cacheTagSignaturePrivateKey.Public().(ed25519.PublicKey)
		commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).
			SetSignaturePublicKey(crypto.MarshalPKIXEd25519PublicKey(cacheTagSignaturePublicKey)).
			SetReferenceFormat(referenceFormat.ToProto()).
			SetObjectEncoders(protorecord.NewEmbedded(action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") }))
		actionTagKeyData := (&model_evaluation_cache_pb.ActionTagKeyDataBuilder{}).
			SetCommonTagKeyData(commonTagKeyData.Build()).
			SetKeyReferencesWithOverridesHash(keyReferencesWithOverridesHasher.Sum(nil)).
			SetChunkingParameters(protorecord.NewEmbedded(actionMessage.Message.GetChunkingParameters(), func(int) *int { panic("action tag key data cannot contain references") }))

		// Compute the references of the GranularityTagKeyData messages
		// from which tag key hashes of lookups of values and
		// graphlets are derived. The set of hoisted keys is
		// rebuilt from its parsed form, so that different
		// encodings of the same set yield the same tag keys.
		computeGranularityTagKeyReference := func(granularityTagKeyData *model_evaluation_cache_pb.GranularityTagKeyDataBuilder) (object.LocalReference, error) {
			return object.NewLocalReferenceFromData(
				referenceFormat,
				object.OutgoingReferencesList[object.LocalReference]{},
				util.Must(protorecord.Marshal(granularityTagKeyData.SetActionTagKeyData(actionTagKeyData.Build()).Build())),
			)
		}
		valueGranularityTagKeyReference, err := computeGranularityTagKeyReference(
			(&model_evaluation_cache_pb.GranularityTagKeyDataBuilder{}).
				SetValue((&wellknown.EmptyBuilder{}).Build()),
		)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}
		graphletGranularityTagKeyReference, err := computeGranularityTagKeyReference(
			(&model_evaluation_cache_pb.GranularityTagKeyDataBuilder{}).
				SetGraphlet(hoistedKeys.ToBuilder().Build()),
		)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}

		keysReader := model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_pb.KeysView]](),
			),
		)
		graphletReader := model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
				model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.GraphletView](),
			),
		)

		// Obtain the values of the keys for which overrides are
		// present, in the order in which they are stored.
		type overrideValue struct {
			keyReference object.LocalReference
			value        model_core.TopLevelMessage[[]byte, buffered.Reference]
		}
		var overrideValues []overrideValue
		var errIterOverrideValues error
		for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterOverrideValues) {
			keyReference, err := referenceFormat.NewLocalReference(override.Message.GetKeyReference())
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			evaluation, err := GraphletGetEvaluation(ctx, graphletReader, model_core.Nested(override, override.Message.GetGraphlet()))
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			overrideValues = append(overrideValues, overrideValue{
				keyReference: keyReference,
				value:        value,
			})
		}
		if errIterOverrideValues != nil {
			setFailure(status.Convert(errIterOverrideValues))
			return result
		}

		overrideValuesByKeyReference := make(map[object.LocalReference]model_core.TopLevelMessage[[]byte, buffered.Reference], len(overrideValues))
		for _, override := range overrideValues {
			overrideValuesByKeyReference[override.keyReference] = override.value
		}
		computer, backgroundTask, err := e.computerFactory.NewComputer(
			ctx,
			action.Namespace,
			parsedObjectPoolIngester,
			objectExporter,
			chunkingParameters,
			action.CredentialGrant,
			overrideValuesByKeyReference,
		)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}

		// Determine which keys are requested.
		var errIterRequestedKeys error
		var requestedKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference]
		var requestedKeyReferences []object.LocalReference
		for requestedKeyNode := range btree.AllLeaves(ctx, keysReader, model_core.Nested(actionMessage, actionMessage.Message.GetRequestedKeys()), &errIterRequestedKeys) {
			requestedKey, err := model_core.FlattenAny(requestedKeyNode)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			requestedKeys = append(requestedKeys, requestedKey)

			requestedKeyReference, err := model_core.ComputeTopLevelMessageReference(requestedKey, referenceFormat)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			requestedKeyReferences = append(requestedKeyReferences, requestedKeyReference)

		}
		if errIterRequestedKeys != nil {
			setFailure(status.Convert(errIterRequestedKeys))
			return result
		}

		// Create a RecursiveComputer for every attempt to perform
		// the build, all using the same computer. Register the
		// keys for which overrides are present and the ones that
		// are requested, so that the values of the latter will
		// be computed.
		newEvaluationAttempt := func(verifyListedClaims bool) (evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata], error) {
			queues := e.evaluationQueuesFactory.NewQueues()
			recursiveComputer := NewRecursiveComputer(
				NewLeakCheckingComputer(
					computer,
					e.registry,
					referenceFormat,
					e.captureMetadataStackTraces,
				),
				queues,
				referenceFormat,
				chunkingParameters,
				objectManager,
				model_tag.NewBoundStore(
					// Tags that this build updated resolve
					// to their new values, even if storage
					// has not finalized them yet.
					buffered.NewTagBoundResolver(
						model_tag.NewObjectImportingBoundResolver(
							model_tag.NewStorageBackedBoundResolver(
								tag_namespacemapping.NewNamespaceAddingResolver(
									e.tagResolver,
									object.Namespace{
										InstanceName:    instanceName,
										ReferenceFormat: referenceFormat,
									},
								),
								*(*[ed25519.PublicKeySize]byte)(cacheTagSignaturePublicKey),
							),
							objectExporter,
						),
						objectPool,
					),
					buffered.NewTagBoundUpdater(
						objectPool,
						e.cacheTagSignaturePrivateKey,
						e.clock,
					),
				),
				valueGranularityTagKeyReference,
				graphletGranularityTagKeyReference,
				graphletReader,
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](keyedActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_cache_pb.LookupResultView](),
					),
				),
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_cache_pb.LookupResult_InitialView](),
					),
				),
				keysReader,
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]](),
					),
				),
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.EvaluationView](),
					),
				),
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_cache_pb.LookupResult_FootprintHitView](),
					),
				),
				model_parser.LookupParsedObjectReader(
					parsedObjectPoolIngester,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
						model_parser.NewProtoObjectParser[buffered.Reference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]](),
					),
				),
				deterministicActionEncoder,
				keyedActionEncoder,
				e.clock,
				e.cacheLookupResultIndirectionMaximumAge,
				e.minimumCachedGraphletHeight,
				e.maximumAwaitingUploadKeys,
				e.maximumResidentKeys,
				footprintLimits,
				hoistedKeys,
				verifyListedClaims,
			)
			for _, override := range overrideValues {
				if err := recursiveComputer.OverrideKeyState(override.keyReference, override.value); err != nil {
					return evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata]{}, err
				}
			}
			requestedKeyStates := make([]*KeyState[buffered.Reference, buffered.ReferenceMetadata], 0, len(requestedKeys))
			for _, requestedKey := range requestedKeys {
				keyState, err := recursiveComputer.GetOrCreateKeyState(requestedKey)
				if err != nil {
					return evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata]{}, err
				}
				requestedKeyStates = append(requestedKeyStates, keyState)
			}
			return evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata]{
				recursiveComputer:  recursiveComputer,
				queues:             queues,
				requestedKeyStates: requestedKeyStates,
			}, nil
		}

		// Perform the build, reporting progress periodically. If
		// the build is superseded, perform it once more. Work that
		// the computer needs to perform for as long as the build
		// runs is performed across attempts.
		var attempt evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata]
		var errNoAttempt error
		errComputeAndUpload := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				return backgroundTask(ctx)
			})

			var errAttempt error
			attempt, errAttempt, errNoAttempt = evaluateRestartingIfSuperseded(
				ctx,
				newEvaluationAttempt,
				func(ctx context.Context, attempt evaluationAttempt[buffered.Reference, buffered.ReferenceMetadata]) error {
					return evaluateAndUpload(
						ctx,
						attempt,
						e.uploadConcurrency,
						func(ctx context.Context) error {
							for {
								t, tChan := e.clock.NewTimer(2 * time.Second)
								select {
								case <-ctx.Done():
									t.Stop()
									return nil
								case <-tChan:
								}

								progress, err := attempt.recursiveComputer.GetProgress(ctx)
								if err != nil {
									return err
								}

								// Store the progress in an object. As
								// objects cannot be empty, don't provide
								// a reference if the progress message is
								// empty (e.g., if all counters are zero).
								var progressReference *model_core.Decodable[object.LocalReference]
								if builtProgress := model_core.BuildPatched(progress); builtProgress.Message.SizeBytes() > 0 {
									capturedProgress, err := progressCreator.WriteObject(ctx, objectManager, builtProgress)
									if err != nil {
										if ctx.Err() != nil {
											return nil
										}
										return err
									}
									exportedProgressReference, err := objectExporter.ExportReference(ctx, objectManager.ReferenceObject(capturedProgress.Value))
									if err != nil {
										if ctx.Err() != nil {
											return nil
										}
										return err
									}
									decodableProgressReference := model_core.CopyDecodable(capturedProgress, exportedProgressReference)
									progressReference = &decodableProgressReference
								}

								select {
								case <-ctx.Done():
								case executionEvents <- progressReference:
								}
							}
						},
					)
				},
				objectPool.FlushTags,
			)
			if errNoAttempt != nil {
				return errNoAttempt
			}
			return errAttempt
		})
		if errNoAttempt != nil {
			// No attempt can provide outcomes. Report the
			// first error, which is that of the background
			// work if it caused the attempt to fail.
			setFailure(status.Convert(errComputeAndUpload))
			return result
		}

		recursiveComputer := attempt.recursiveComputer
		outcomes, err := recursiveComputer.GetEvaluations(ctx, attempt.requestedKeyStates)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}
		if len(outcomes.Message) > 0 {
			capturedEvaluations, err := evaluationsCreator.WriteObject(
				ctx,
				objectManager,
				model_core.NewPatchedMessage(
					(&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
						SetElements(btree.BuildAll(outcomes.Message)).
						Build(),
					outcomes.Patcher,
				),
			)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			result.SetOutcomesReference(resultPatcher.AddDecodableReference(capturedEvaluations).Build())
		}

		if errComputeAndUpload != nil {
			var stackTraceKeys []protorecord.Built[model_core_pb.AnyView]
			for {
				var nestedErr NestedError[buffered.Reference, buffered.ReferenceMetadata]
				if !errors.As(errComputeAndUpload, &nestedErr) {
					break
				}

				key, err := recursiveComputer.GetKeyStateKeyMessage(ctx, nestedErr.KeyState)
				if err != nil {
					setFailure(status.Convert(err))
					return result
				}
				stackTraceKeys = append(stackTraceKeys, model_core.EmbedTopLevelAny(resultPatcher, objectManager, key).Build())

				errComputeAndUpload = nestedErr.Err
			}

			result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
				SetStackTraceKeys(protorecord.BuildRepeatedMessage(stackTraceKeys...)).
				SetStatus(wellknown.NewStatusBuilderFromProto(status.Convert(errComputeAndUpload).Proto()).Build()).Build())
			return result
		}
		return result
	})

	// Store the result in an object. As objects cannot be empty,
	// don't return a result reference if the result message is
	// empty (e.g., if evaluation succeeded without yielding any
	// outcomes).
	var resultReference *model_core.Decodable[object.LocalReference]
	if builtResult := model_core.BuildPatched(resultMessage); builtResult.Message.SizeBytes() > 0 {
		capturedResult, err := resultCreator.WriteObject(ctx, objectManager, builtResult)
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to marshal, encode and capture result")
		}
		exportedResultReference, err := objectExporter.ExportReference(ctx, objectManager.ReferenceObject(capturedResult.Value))
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to export result")
		}
		decodableResultReference := model_core.CopyDecodable(capturedResult, exportedResultReference)
		resultReference = &decodableResultReference
	}

	// Tags are created asynchronously. Wait for them to be written,
	// so that subsequent builds can make use of the cached
	// evaluation results.
	if err := objectPool.FlushTags(ctx); err != nil {
		return nil, 0, util.StatusWrap(err, "Failed to write cached evaluation results")
	}

	resultCode := remoteworker_pb.CurrentState_Completed_SUCCEEDED
	if resultMessage.Message.HasFailure() {
		resultCode = remoteworker_pb.CurrentState_Completed_FAILED
	}
	return resultReference, resultCode, nil
}

// evaluationAttempt is a RecursiveComputer that performs a build,
// together with the queues that evaluate its keys and the states of
// the keys that are requested.
type evaluationAttempt[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	recursiveComputer  *RecursiveComputer[TReference, TMetadata]
	queues             RecursiveComputerEvaluationQueues[TReference, TMetadata]
	requestedKeyStates []*KeyState[TReference, TMetadata]
}

// evaluateAndUpload evaluates a set of requested keys using a
// RecursiveComputer. While evaluation is in progress, the results of
// keys that have been evaluated are uploaded by uploadConcurrency
// goroutines, so that subsequent builds can skip evaluation. Once all
// requested keys have been evaluated, the remaining keys are uploaded
// before returning.
//
// reportProgress is run in the background while evaluation is in
// progress. Its context is cancelled when evaluation completes.
func evaluateAndUpload[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	attempt evaluationAttempt[TReference, TMetadata],
	uploadConcurrency uint32,
	reportProgress func(ctx context.Context) error,
) error {
	superseded := false
	if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			return reportProgress(ctx)
		})

		// Launch goroutines for uploading evaluation results,
		// so that subsequent builds can skip evaluation.
		for i := uint32(0); i < uploadConcurrency; i++ {
			siblingsGroup.Go(func(ctx context.Context, siblingsGroup, group program.Group) error {
				for {
					if shouldContinue, err := attempt.recursiveComputer.ProcessNextUploadableKey(ctx); err != nil {
						return err
					} else if !shouldContinue {
						return nil
					}
				}
			})
		}

		if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			// Launch goroutines for performing evaluation.
			attempt.queues.ProcessAllEvaluatableKeys(dependenciesGroup, attempt.recursiveComputer)

			// Launch goroutines for waiting for build completion.
			for i, requestedKeyState := range attempt.requestedKeyStates {
				siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					if err := attempt.recursiveComputer.WaitForEvaluation(ctx, requestedKeyState); errors.Is(err, errSuperseded) {
						return err
					} else if err != nil {
						return NestedError[TReference, TMetadata]{
							KeyState: attempt.requestedKeyStates[i],
							Err:      err,
						}
					}
					return nil
				})
			}

			// Once we've gathered all of the values we are
			// waiting for, we may also stop uploading
			// evaluation results. This causes graphlets of
			// all keys that are part of the outcomes to be
			// uploaded.
			//
			// TODO: This nesting of program.RunLocal() feels
			// and calling this method against
			// recursiveComputer feels a bit convoluted. Is
			// there a way to simplify?
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				<-ctx.Done()
				attempt.recursiveComputer.GracefullyStopUploading(attempt.requestedKeyStates)
				return nil
			})
			return nil
		}); !errors.Is(err, errSuperseded) {
			return err
		}
		// Don't let this function fail, as that would interrupt
		// the uploading of keys that have been evaluated.
		superseded = true
		return nil
	}); err != nil {
		return err
	}
	if superseded {
		return errSuperseded
	}
	return nil
}

// evaluateRestartingIfSuperseded performs a build in a new attempt, by
// calling run. If the build is superseded, because storage keeps a
// claim of an impure key with another identity than a listed claim
// that the build used, it is performed once more in another attempt,
// after the tags it wrote have been flushed. Everything that does not
// depend on the claim that superseded it is then a cache hit.
//
// The second attempt binds impure keys to the claims that storage
// keeps, instead of the ones named by lists of graphlets that are hit.
// As only listed claims can supersede a build, it can't be superseded.
//
// The attempt that was performed last is returned, so that the
// outcomes of the build can be obtained, together with the error with
// which it failed, if any. If no attempt can provide outcomes, because
// creating one failed or because the tags of a superseded attempt
// could not be flushed, only err is set.
func evaluateRestartingIfSuperseded[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	newAttempt func(verifyListedClaims bool) (evaluationAttempt[TReference, TMetadata], error),
	run func(ctx context.Context, attempt evaluationAttempt[TReference, TMetadata]) error,
	flushTags func(ctx context.Context) error,
) (attempt evaluationAttempt[TReference, TMetadata], errAttempt, err error) {
	attempt, err = newAttempt(false)
	if err != nil {
		return attempt, nil, err
	}
	if errAttempt = run(ctx, attempt); !errors.Is(errAttempt, errSuperseded) {
		return attempt, errAttempt, nil
	}
	if err := flushTags(ctx); err != nil {
		return evaluationAttempt[TReference, TMetadata]{}, nil, util.StatusWrap(err, "Failed to write cached evaluation results")
	}
	evaluationRestartsTotal.Inc()

	attempt, err = newAttempt(true)
	if err != nil {
		return attempt, nil, err
	}
	return attempt, run(ctx, attempt), nil
}
