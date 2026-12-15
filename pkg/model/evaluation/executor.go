package evaluation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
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
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/object"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"
	"bonanza.build/pkg/storage/tag"
	tag_namespacemapping "bonanza.build/pkg/storage/tag/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ComputerFactory is called into by the executor to obtain an instance
// of Computer whenever an evaluation request is received.
type ComputerFactory[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	NewComputer(
		namespace object.Namespace,
		parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference],
		objectExporter model_core.ObjectExporter[TReference, object.LocalReference],
		chunkingParameters chunking.Parameters,
	) Computer[TReference, TMetadata]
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
	cacheLookupResultIndirectionMaximumAge time.Duration
	maximumHoistedDependenciesCount        uint32
	maximumRestartedKeysRatio              float64
	cacheResultTagMode                     model_tag.ResultTagMode
	valueClassifier                        ValueClassifier[buffered.Reference]
	binaryEncoderFactory                   model_encoding.BinaryEncoderFactory
	clock                                  clock.Clock
	registry                               *reflection.Registry
	fanOutConfiguration                    FanOutConfiguration
	fanOutClient                           remoteexecution.Client[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]]
	taskSessions                           executorTaskSessions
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
	cacheLookupResultIndirectionMaximumAge time.Duration,
	maximumHoistedDependenciesCount uint32,
	maximumRestartedKeysRatio float64,
	cacheResultTagMode model_tag.ResultTagMode,
	valueClassifier ValueClassifier[buffered.Reference],
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	clock clock.Clock,
	registry *reflection.Registry,
	fanOutClient remoteexecution.Client[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]],
) remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]] {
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
		cacheLookupResultIndirectionMaximumAge: cacheLookupResultIndirectionMaximumAge,
		maximumHoistedDependenciesCount:        maximumHoistedDependenciesCount,
		maximumRestartedKeysRatio:              maximumRestartedKeysRatio,
		cacheResultTagMode:                     cacheResultTagMode,
		valueClassifier:                        valueClassifier,
		binaryEncoderFactory:                   binaryEncoderFactory,
		clock:                                  clock,
		registry:                               registry,
		fanOutConfiguration:                    GetFanOutConfigurationFromEnvironment(),
		fanOutClient:                           fanOutClient,
	}
}

func (executor) CheckReadiness(ctx context.Context) error {
	return nil
}

var actionObjectType = util.Must(protorecord.NewKey(model_evaluation_pb.ActionView{}.Type()))

func (e *executor) Execute(ctx context.Context, action *model_executewithstorage.NamespacedAction, executionTimeout time.Duration, executionEvents chan<- *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], time.Duration, remoteworker_pb.CurrentState_Completed_Result, error) {
	// PROTOTYPE: tasks of a build may be executed in the
	// evaluation session that the builder keeps for it.
	if e.fanOutConfiguration.Mode != FanOutOff && e.fanOutConfiguration.Sessions {
		if resultReference, resultCode, ok, err := e.executeInTaskSession(ctx, action); ok {
			if err != nil {
				return nil, 0, 0, err
			}
			return resultReference, 0, resultCode, nil
		}
	}

	// Objects created during evaluation are buffered in memory,
	// and written to storage in the background. If writing fails,
	// evaluation is interrupted and the error is returned.
	objectPool, err := e.newObjectPool()
	if err != nil {
		return nil, 0, 0, err
	}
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

// executorSession contains everything that the executor derives from
// an action, except its requested keys and its fan_out field: the
// object pool, readers and encoders, the action tag key, the values of
// overrides, and a function for creating RecursiveComputers. PROTOTYPE:
// this separation allows the RecursiveComputer of a build to be kept
// across the task runs that a builder executes for it
// (docs/fanout-task-reuse.md §6.2, step 5).
type executorSession struct {
	namespace                  object.Namespace
	objectPool                 *buffered.ObjectPool
	objectManager              model_core.ObjectManager[buffered.Reference, buffered.ReferenceMetadata]
	objectExporter             model_core.ObjectExporter[buffered.Reference, object.LocalReference]
	parsedObjectPoolIngester   *model_parser.ParsedObjectPoolIngester[buffered.Reference]
	deterministicActionEncoder model_encoding.DeterministicBinaryEncoder
	keysReader                 model_parser.MessageObjectReader[buffered.Reference, list_pb.ListView[model_evaluation_pb.KeysView]]
	newRecursiveComputer       func() (*RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata], error)
}

// newExecutorSession derives an executorSession from an action, and
// returns the action's message. Errors that are to be reported in the
// result of the action are returned as a failure. In that case the
// session is only partially initialized, so that the result can be
// stored.
func (e *executor) newExecutorSession(ctx context.Context, action *model_executewithstorage.NamespacedAction, objectPool *buffered.ObjectPool) (*executorSession, model_core.Message[model_evaluation_pb.ActionView, buffered.Reference], *status.Status, error) {
	if action.Type != actionObjectType {
		return nil, model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]{}, nil, status.Error(codes.InvalidArgument, "This worker cannot execute actions of this type")
	}

	instanceName := action.Namespace.InstanceName
	referenceFormat := action.Namespace.ReferenceFormat

	deterministicActionEncoder, err := e.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]{}, nil, util.StatusWrap(err, "Failed to create deterministic action encoder")
	}
	keyedActionEncoder, err := e.binaryEncoderFactory.NewKeyedBinaryEncoder(
		action.Encoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]{}, nil, util.StatusWrap(err, "Failed to create keyed action encoder")
	}

	objectManager := buffered.NewObjectManager(objectPool)
	objectExporter := buffered.ObjectExporter
	session := &executorSession{
		namespace:                  action.Namespace,
		objectPool:                 objectPool,
		objectManager:              objectManager,
		objectExporter:             objectExporter,
		deterministicActionEncoder: deterministicActionEncoder,
	}
	var actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]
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
	actionMessage = model_core.NewSimpleMessage[buffered.Reference](model_evaluation_pb.ActionView{})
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
			return session, actionMessage, status.Convert(err), nil
		}
	}
	chunkingParameters, err := chunking.NewParametersFromView(actionMessage.Message.GetChunkingParameters(), referenceFormat)
	if err != nil {
		return session, actionMessage, status.Convert(util.StatusWrap(err, "Invalid chunking parameters")), nil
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
		return session, actionMessage, status.Convert(err), nil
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
			return session, actionMessage, status.Convert(err), nil
		}
		rawKeyReference := keyReference.GetRawReference()
		if bytes.Compare(previousKeyReferenceWithOverride, rawKeyReference) >= 0 {
			return session, actionMessage, status.New(codes.InvalidArgument, "Overrides are not sorted by key reference, or contain duplicates"), nil
		}
		previousKeyReferenceWithOverride = rawKeyReference
		keyReferencesWithOverridesHasher.Write(rawKeyReference)
	}
	if errIterOverrideKeys != nil {
		return session, actionMessage, status.Convert(errIterOverrideKeys), nil
	}

	cacheTagSignaturePublicKey := e.cacheTagSignaturePrivateKey.Public().(ed25519.PublicKey)
	commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).
		SetSignaturePublicKey(crypto.MarshalPKIXEd25519PublicKey(cacheTagSignaturePublicKey)).
		SetReferenceFormat(referenceFormat.ToProto()).
		SetObjectEncoders(protorecord.NewEmbedded(action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") }))
	// PROTOTYPE: the frontier set shapes every graphlet that is
	// written, so it is part of the tag keys.
	var frontier *Frontier
	if frontierProvider, ok := e.computerFactory.(FrontierProvider); ok {
		frontier = frontierProvider.GetFrontier()
	}
	actionTagKeyData := (&model_evaluation_cache_pb.ActionTagKeyDataBuilder{}).
		SetCommonTagKeyData(commonTagKeyData.Build()).
		SetKeyReferencesWithOverridesHash(keyReferencesWithOverridesHasher.Sum(nil)).
		SetChunkingParameters(protorecord.NewEmbedded(actionMessage.Message.GetChunkingParameters(), func(int) *int { panic("action tag key data cannot contain references") })).
		SetMaximumHoistedDependenciesCount(e.maximumHoistedDependenciesCount).
		SetNeverNestedKeyTypesHash(frontier.GetNeverNestedKeyTypesHash())
	actionTagKeyReference, err := object.NewLocalReferenceFromData(referenceFormat, object.OutgoingReferencesList[object.LocalReference]{}, util.Must(protorecord.Marshal(actionTagKeyData.Build())))
	if err != nil {
		return session, actionMessage, status.Convert(err), nil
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
	// present.
	type overrideValue struct {
		keyReference object.LocalReference
		value        model_core.TopLevelMessage[[]byte, buffered.Reference]
	}
	var overrideValues []overrideValue
	var errIterRegisterOverrides error
	for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterRegisterOverrides) {
		keyReference, err := referenceFormat.NewLocalReference(override.Message.GetKeyReference())
		if err != nil {
			return session, actionMessage, status.Convert(err), nil
		}
		evaluation, err := GraphletGetEvaluation(ctx, graphletReader, model_core.Nested(override, override.Message.GetGraphlet()))
		if err != nil {
			return session, actionMessage, status.Convert(err), nil
		}
		value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		if err != nil {
			return session, actionMessage, status.Convert(err), nil
		}
		overrideValues = append(overrideValues, overrideValue{
			keyReference: keyReference,
			value:        value,
		})
	}
	if errIterRegisterOverrides != nil {
		return session, actionMessage, status.Convert(errIterRegisterOverrides), nil
	}

	// RecursiveComputers are created through a function, so
	// that more than one can be created for an action.
	newRecursiveComputer := func() (*RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata], error) {
		queues := e.evaluationQueuesFactory.NewQueues()
		recursiveComputer := NewRecursiveComputer(
			NewLeakCheckingComputer(
				e.computerFactory.NewComputer(
					action.Namespace,
					parsedObjectPoolIngester,
					objectExporter,
					chunkingParameters,
				),
				e.registry,
				referenceFormat,
			),
			queues,
			referenceFormat,
			chunkingParameters,
			objectManager,
			model_tag.NewBoundStore(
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
				buffered.NewTagBoundUpdater(
					objectPool,
					e.cacheTagSignaturePrivateKey,
					e.clock,
				),
			),
			actionTagKeyReference,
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
			deterministicActionEncoder,
			keyedActionEncoder,
			e.clock,
			e.cacheLookupResultIndirectionMaximumAge,
			int(e.maximumHoistedDependenciesCount),
			e.cacheResultTagMode,
			e.maximumRestartedKeysRatio,
		)
		if e.valueClassifier != nil {
			recursiveComputer.SetValueClassifier(e.valueClassifier)
		}
		recursiveComputer.SetFrontier(frontier)

		// Create KeyState for keys for which overrides
		// are present.
		for _, override := range overrideValues {
			if err := recursiveComputer.OverrideKeyState(override.keyReference, override.value); err != nil {
				return nil, nil, err
			}
		}
		return recursiveComputer, queues, nil
	}
	session.parsedObjectPoolIngester = parsedObjectPoolIngester
	session.keysReader = keysReader
	session.newRecursiveComputer = newRecursiveComputer
	return session, actionMessage, nil, nil
}

func (e *executor) execute(ctx context.Context, action *model_executewithstorage.NamespacedAction, executionEvents chan<- *model_core.Decodable[object.LocalReference], objectPool *buffered.ObjectPool) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, error) {
	session, actionMessage, failure, err := e.newExecutorSession(ctx, action, objectPool)
	if err != nil {
		return nil, 0, err
	}
	referenceFormat := session.namespace.ReferenceFormat
	deterministicActionEncoder := session.deterministicActionEncoder
	objectManager := session.objectManager
	objectExporter := session.objectExporter
	resultMessage := model_core.MustBuildPatchedMessage(func(resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ResultBuilder {
		result := &model_evaluation_pb.ResultBuilder{}
		setFailure := func(s *status.Status) {
			result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).Build())
		}
		if failure != nil {
			setFailure(failure)
			return result
		}
		parsedObjectPoolIngester := session.parsedObjectPoolIngester
		keysReader := session.keysReader
		newRecursiveComputer := session.newRecursiveComputer
		recursiveComputer, queues, err := newRecursiveComputer()
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}

		// Determine which keys are requested. For each of them
		// create a KeyState so that its value will be computed.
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

		var requestedKeyStates []*KeyState[buffered.Reference, buffered.ReferenceMetadata]
		for _, requestedKey := range requestedKeys {
			keyState, err := recursiveComputer.GetOrCreateKeyState(requestedKey)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			requestedKeyStates = append(requestedKeyStates, keyState)
			// PROTOTYPE: the keys an action requests are
			// never delegated. This only affects
			// scheduling, not what is stored.
			recursiveComputer.EvaluateLocally(keyState)
		}

		// PROTOTYPE: fan-out (fanout-design.md §4). The builder
		// that receives the client's action is the coordinator.
		// A builder that receives an action containing fan_out
		// evaluates a task, which never waits for other tasks.
		var coordinator *FanOutCoordinator[buffered.Reference, buffered.ReferenceMetadata]
		var escalatingRouter *EscalatingFanOutRouter
		var inProcessRunner *InProcessFanOutBatchRunner[buffered.Reference, buffered.ReferenceMetadata]
		isFanOutTask := false
		var fanOutTaskFailedKeys map[object.LocalReference]error
		var neededKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference]
		if fanOutConfiguration := e.fanOutConfiguration; fanOutConfiguration.Mode != FanOutOff {
			if fanOut := actionMessage.Message.GetFanOut(); fanOut.IsSet() {
				isFanOutTask = true
				localKeys := map[object.LocalReference]struct{}{}
				for _, requestedKeyReference := range requestedKeyReferences {
					localKeys[requestedKeyReference] = struct{}{}
				}
				for _, localKey := range fanOut.GetLocalKeys().All() {
					keyReference, err := getAnyReference(model_core.Nested(actionMessage, localKey), referenceFormat)
					if err != nil {
						setFailure(status.Convert(err))
						return result
					}
					localKeys[keyReference] = struct{}{}
				}
				fanOutTaskFailedKeys = map[object.LocalReference]error{}
				for _, failedKey := range fanOut.GetFailedKeys().All() {
					keyReference, err := getAnyReference(model_core.Nested(actionMessage, failedKey.GetKey()), referenceFormat)
					if err != nil {
						setFailure(status.Convert(err))
						return result
					}
					fanOutTaskFailedKeys[keyReference] = status.FromProto(failedKey.GetFailure().GetStatus().ToProto()).Err()
				}
				recursiveComputer.SetFanOutRouter(NewLocalKeysFanOutRouter(localKeys))
			} else {
				escalatingRouter = NewEscalatingFanOutRouter(uint64(fanOutConfiguration.Evaluators))
				if fanOutConfiguration.Mode == FanOutForce {
					escalatingRouter.Escalate("Force")
				}
				recursiveComputer.SetFanOutRouter(escalatingRouter)
				// Tasks are submitted to other builders
				// if the builder platform is known.
				// Otherwise, they are evaluated in this
				// process, and their tags are flushed
				// after each task, so that the coordinator
				// and other tasks can resolve them.
				var runner FanOutBatchRunner[buffered.Reference]
				if e.fanOutClient != nil && fanOutConfiguration.BuilderPublicKey != nil {
					runner = newRemoteFanOutBatchRunner(
						e.fanOutClient,
						fanOutConfiguration.BuilderPublicKey,
						action,
						objectManager,
						objectExporter,
						deterministicActionEncoder,
						model_parser.LookupParsedObjectReader(
							parsedObjectPoolIngester,
							model_parser.NewChainedObjectParser(
								model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
								model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.ResultView](),
							),
						),
						actionMessage,
					)
				} else {
					inProcessRunner = &InProcessFanOutBatchRunner[buffered.Reference, buffered.ReferenceMetadata]{
						NewRecursiveComputer: newRecursiveComputer,
						UploadConcurrency:    int(e.uploadConcurrency),
						AfterUpload:          objectPool.FlushTags,
						OnCompletion: func(rc *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]) {
							writeStoredResults(ctx, rc, "task")
						},
					}
					if fanOutConfiguration.Sessions {
						inProcessRunner.Sessions = fanOutConfiguration.Evaluators
						inProcessRunner.OnSessionEnd = func(rc *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]) {
							writeStoredResults(ctx, rc, "task-session")
						}
					}
					runner = inProcessRunner
				}
				coordinator = NewFanOutCoordinator(
					recursiveComputer,
					runner,
					fanOutConfiguration.Evaluators,
					fanOutConfiguration.MaximumBatchSize,
				)
			}
		}

		// Perform the build.
		errComputeAndUpload := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			// Launch a goroutine for reporting progress.
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				for {
					t, tChan := e.clock.NewTimer(2 * time.Second)
					select {
					case <-ctx.Done():
						t.Stop()
						return nil
					case <-tChan:
					}

					progress, err := recursiveComputer.GetProgress(ctx)
					if err != nil {
						return err
					}

					// Store the progress in an object. As
					// objects cannot be empty, don't provide
					// a reference if the progress message is
					// empty (e.g., if all counters are zero).
					var progressReference *model_core.Decodable[object.LocalReference]
					if builtProgress := model_core.BuildPatched(progress); builtProgress.Message.SizeBytes() > 0 {
						createdProgress, err := model_core.MarshalAndEncodeDeterministic(
							builtProgress,
							referenceFormat,
							deterministicActionEncoder,
						)
						if err != nil {
							return err
						}
						capturedProgress, err := createdProgress.Value.Capture(ctx, objectManager)
						if err != nil {
							if ctx.Err() != nil {
								return nil
							}
							return err
						}
						exportedProgressReference, err := objectExporter.ExportReference(ctx, objectManager.ReferenceObject(capturedProgress))
						if err != nil {
							if ctx.Err() != nil {
								return nil
							}
							return err
						}
						decodableProgressReference := model_core.CopyDecodable(createdProgress, exportedProgressReference)
						progressReference = &decodableProgressReference
					}

					select {
					case <-ctx.Done():
					case executionEvents <- progressReference:
					}
				}
			})

			// Launch goroutines for uploading evaluation
			// results, so that subsequent builds can skip
			// evaluation.
			for i := uint32(0); i < e.uploadConcurrency; i++ {
				siblingsGroup.Go(func(ctx context.Context, siblingsGroup, group program.Group) error {
					for {
						if shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx); err != nil {
							return util.StatusWrap(err, "Failed to upload evaluation results")
						} else if !shouldContinue {
							return nil
						}
					}
				})
			}

			return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				// Launch goroutines for performing evaluation.
				queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)

				// PROTOTYPE: sample the number of keys and the
				// size of the heap while evaluating.
				dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					sampleStatisticsDuringAction(ctx, e.clock, time.Second, recursiveComputer)
					return nil
				})

				// Launch goroutines for waiting for build
				// completion. Only return results once the
				// requested keys are settled, so that they
				// are not derived from values that may turn
				// out to have lost a race against values
				// written by other builds.
				switch {
				case coordinator != nil:
					// PROTOTYPE: the coordinator
					// submits tasks for the units on
					// which evaluation waits.
					siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
						err := coordinator.WaitForSettled(ctx, requestedKeyStates)
						var abortedErr AbortedError
						if errors.As(err, &abortedErr) {
							return abortedErr.Err
						}
						return err
					})
					if escalatingRouter != nil && !escalatingRouter.IsEscalated() {
						dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
							monitorEscalation(ctx, e.clock, e.fanOutConfiguration, recursiveComputer, escalatingRouter)
							return nil
						})
					}
				case isFanOutTask:
					// PROTOTYPE: a task ends once its
					// keys have been evaluated and
					// settled, or evaluation waits on
					// units.
					siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
						taskResult, err := runFanOutBatch(ctx, recursiveComputer, requestedKeyStates, fanOutTaskFailedKeys)
						if err != nil {
							var abortedErr AbortedError
							if errors.As(err, &abortedErr) {
								return abortedErr.Err
							}
							return err
						}
						if taskResult.Failure != nil {
							return taskResult.Failure
						}
						neededKeys = taskResult.NeededKeys
						return nil
					})
				default:
					for i, requestedKeyState := range requestedKeyStates {
						siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
							if err := recursiveComputer.WaitForSettled(ctx, requestedKeyState); err != nil {
								var abortedErr AbortedError
								if errors.As(err, &abortedErr) {
									// Evaluation was aborted
									// due to a key other
									// than the requested one.
									return abortedErr.Err
								}
								return NestedError[buffered.Reference, buffered.ReferenceMetadata]{
									KeyState: requestedKeyStates[i],
									Err:      err,
								}
							}
							return nil
						})
					}
				}

				// Once we've gathered all of the values we
				// are waiting for, we may also stop
				// uploading evaluation results.
				//
				// TODO: This nesting of program.RunLocal()
				// feels and calling this method against
				// recursiveComputer feels a bit convoluted.
				// Is there a way to simplify?
				dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					<-ctx.Done()
					recursiveComputer.GracefullyStopUploading()
					return nil
				})
				return nil
			})
		})

		if inProcessRunner != nil {
			inProcessRunner.Close()
		}

		// PROTOTYPE: record what was stored, and what the
		// coordinator did, so that builds can be compared.
		if isFanOutTask {
			writeStoredResults(ctx, recursiveComputer, "task")
		} else {
			writeStoredResults(ctx, recursiveComputer, "action")
		}
		if coordinator != nil {
			statistics := coordinator.GetStatistics()
			log.Printf("Fan-out coordinator: %d units, %d task runs, %d unit runs, escalated: %t", statistics.Tasks, statistics.TaskRuns, statistics.UnitRuns, escalatingRouter.IsEscalated())
		}

		if failure := session.fillResult(ctx, result, resultPatcher, recursiveComputer, requestedKeyStates, neededKeys, recursiveComputer.GetCacheConflicts(), recursiveComputer.GetFlakes(), errComputeAndUpload); failure != nil {
			setFailure(failure)
		}
		return result
	})

	return session.storeResult(ctx, resultMessage)
}

// getAnyReference computes the reference of a key contained in an
// Any message.
func getAnyReference(key model_core.Message[model_core_pb.AnyView, buffered.Reference], referenceFormat object.ReferenceFormat) (object.LocalReference, error) {
	flattenedKey, err := model_core.FlattenAny(key)
	if err != nil {
		return object.LocalReference{}, err
	}
	return model_core.ComputeTopLevelMessageReference(flattenedKey, referenceFormat)
}

// writeStoredResults writes what a RecursiveComputer stored to a new
// file in the directory named by BONANZA_PROTO_FANOUT_DUMP_DIR, if set.
func writeStoredResults(ctx context.Context, rc *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], kind string) {
	directory := os.Getenv("BONANZA_PROTO_FANOUT_DUMP_DIR")
	if directory == "" {
		return
	}
	path := filepath.Join(directory, fmt.Sprintf("%s-%d-%d.txt", kind, os.Getpid(), storedResultsDumps.Add(1)))
	if err := rc.WriteStoredResults(ctx, path); err != nil {
		log.Printf("Failed to write stored results to %#v: %s", path, err)
	}
}

var storedResultsDumps atomic.Uint64

// fillResult adds to the result of an action the units that a task
// needs, the cache conflicts and flakes that were observed, the
// outcomes of the requested keys, and the failure of evaluation, if
// any. Errors that occur doing so are returned, so that they can be
// reported as the failure of the action.
func (s *executorSession) fillResult(
	ctx context.Context,
	result *model_evaluation_pb.ResultBuilder,
	resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata],
	rc *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata],
	requestedKeyStates []*KeyState[buffered.Reference, buffered.ReferenceMetadata],
	neededKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference],
	cacheConflicts []CacheConflict[buffered.Reference, buffered.ReferenceMetadata],
	flakes []Flake[buffered.Reference, buffered.ReferenceMetadata],
	errComputeAndUpload error,
) *status.Status {
	// PROTOTYPE: report the units that a task needs.
	if len(neededKeys) > 0 {
		neededKeyBuilders := make([]protorecord.Built[model_evaluation_pb.Result_NeededKeyView], 0, len(neededKeys))
		for _, key := range neededKeys {
			keyReference, err := model_core.ComputeTopLevelMessageReference(key, s.namespace.ReferenceFormat)
			if err != nil {
				return status.Convert(err)
			}
			neededKeyBuilders = append(neededKeyBuilders, (&model_evaluation_pb.Result_NeededKeyBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(resultPatcher, s.objectManager, key).Build()).
				SetRouteHash(GetRouteHash(keyReference)).
				Build())
		}
		result.SetNeededKeys(protorecord.BuildRepeatedMessage(neededKeyBuilders...))
	}

	if len(cacheConflicts) > 0 {
		builtCacheConflicts := make([]protorecord.Built[model_evaluation_pb.Result_CacheConflictView], 0, len(cacheConflicts))
		for _, cacheConflict := range cacheConflicts {
			key, err := rc.GetKeyStateKeyMessage(ctx, cacheConflict.KeyState)
			if err != nil {
				return status.Convert(err)
			}
			builtCacheConflicts = append(builtCacheConflicts, (&model_evaluation_pb.Result_CacheConflictBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(resultPatcher, s.objectManager, key).Build()).
				SetHasVariableDependencies(cacheConflict.HasVariableDependencies).
				Build())
		}
		result.SetCacheConflicts(protorecord.BuildRepeatedMessage(builtCacheConflicts...))
	}
	if len(flakes) > 0 {
		builtFlakes := make([]protorecord.Built[model_evaluation_pb.Result_FlakeView], 0, len(flakes))
		for _, flake := range flakes {
			key, err := rc.GetKeyStateKeyMessage(ctx, flake.KeyState)
			if err != nil {
				return status.Convert(err)
			}
			builtFlakes = append(builtFlakes, (&model_evaluation_pb.Result_FlakeBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(resultPatcher, s.objectManager, key).Build()).
				SetFailureThenSuccess(flake.FailureThenSuccess).
				Build())
		}
		result.SetFlakes(protorecord.BuildRepeatedMessage(builtFlakes...))
	}

	outcomes, err := rc.GetEvaluations(ctx, requestedKeyStates)
	if err != nil {
		return status.Convert(err)
	}
	if len(outcomes.Message) > 0 {
		createdEvaluations, err := model_core.MarshalAndEncodeDeterministic(
			model_core.NewPatchedMessage[protorecord.PayloadBuilder](
				(&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
					SetElements(btree.BuildAll(outcomes.Message)),
				outcomes.Patcher,
			),
			s.namespace.ReferenceFormat,
			s.deterministicActionEncoder,
		)
		if err != nil {
			return status.Convert(err)
		}
		capturedEvaluations, err := createdEvaluations.Value.Capture(ctx, s.objectManager)
		if err != nil {
			return status.Convert(err)
		}
		result.SetOutcomesReference(resultPatcher.AddDecodableReference(model_core.CopyDecodable(createdEvaluations, capturedEvaluations)).Build())
	}

	if errComputeAndUpload != nil {
		var stackTraceKeys []protorecord.Built[model_core_pb.AnyView]
		for {
			var nestedErr NestedError[buffered.Reference, buffered.ReferenceMetadata]
			if !errors.As(errComputeAndUpload, &nestedErr) {
				break
			}

			key, err := rc.GetKeyStateKeyMessage(ctx, nestedErr.KeyState)
			if err != nil {
				return status.Convert(err)
			}
			stackTraceKeys = append(stackTraceKeys, model_core.EmbedTopLevelAny(resultPatcher, s.objectManager, key).Build())

			errComputeAndUpload = nestedErr.Err
		}

		result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
			SetStackTraceKeys(protorecord.BuildRepeatedMessage(stackTraceKeys...)).
			SetStatus(wellknown.NewStatusBuilderFromProto(status.Convert(errComputeAndUpload).Proto()).Build()).Build())
		result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
			SetStackTraceKeys(protorecord.BuildRepeatedMessage(stackTraceKeys...)).
			SetStatus(wellknown.NewStatusBuilderFromProto(status.Convert(errComputeAndUpload).Proto()).Build()).Build())
	}
	return nil
}

// storeResult stores the result of an action in an object, and waits
// for the tags of evaluation results to be written.
func (s *executorSession) storeResult(ctx context.Context, resultMessage model_core.PatchedMessage[*model_evaluation_pb.ResultBuilder, buffered.ReferenceMetadata]) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, error) {
	// Store the result in an object. As objects cannot be empty,
	// don't return a result reference if the result message is
	// empty (e.g., if evaluation succeeded without yielding any
	// outcomes).
	var resultReference *model_core.Decodable[object.LocalReference]
	if builtResult := model_core.BuildPatched(resultMessage); builtResult.Message.SizeBytes() > 0 {
		createdResult, err := model_core.MarshalAndEncodeDeterministic(
			builtResult,
			s.namespace.ReferenceFormat,
			s.deterministicActionEncoder,
		)
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to create marshal and encode result")
		}
		capturedResult, err := createdResult.Value.Capture(ctx, s.objectManager)
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to capture result")
		}
		exportedResultReference, err := s.objectExporter.ExportReference(ctx, s.objectManager.ReferenceObject(capturedResult))
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to export result")
		}
		decodableResultReference := model_core.CopyDecodable(createdResult, exportedResultReference)
		resultReference = &decodableResultReference
	}

	// Tags are created asynchronously. Wait for them to be written,
	// so that subsequent builds can make use of the cached
	// evaluation results.
	if err := s.objectPool.FlushTags(ctx); err != nil {
		return nil, 0, util.StatusWrap(err, "Failed to write cached evaluation results")
	}

	resultCode := remoteworker_pb.CurrentState_Completed_SUCCEEDED
	if resultMessage.Message.HasFailure() {
		resultCode = remoteworker_pb.CurrentState_Completed_FAILED
	}
	return resultReference, resultCode, nil
}
