package evaluation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"slices"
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
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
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
	impureKeyTypes                         []messagetype_pb.TypeView
	outcomeKeyTypes                        []messagetype_pb.TypeView
	maximumSupersededEvaluationRestarts    uint32
	binaryEncoderFactory                   model_encoding.BinaryEncoderFactory
	clock                                  clock.Clock
	registry                               *reflection.Registry
}

// NewExecutor creates a remote worker that is capable of executing
// remote evaluation requests.
//
// Keys whose type is part of impureKeyTypes may yield different values
// if they are evaluated repeatedly. Keys whose type is part of
// outcomeKeyTypes reduce such values to their outcome. Both are always
// hoisted. If another build wrote a value for a key of a function that
// is not pure first, describing a different outcome, evaluation is
// restarted. If maximumSupersededEvaluationRestarts is non-zero, it
// limits the number of times this is done.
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
	impureKeyTypes []messagetype_pb.TypeView,
	outcomeKeyTypes []messagetype_pb.TypeView,
	maximumSupersededEvaluationRestarts uint32,
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	clock clock.Clock,
	registry *reflection.Registry,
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
		impureKeyTypes:                         impureKeyTypes,
		outcomeKeyTypes:                        outcomeKeyTypes,
		maximumSupersededEvaluationRestarts:    maximumSupersededEvaluationRestarts,
		binaryEncoderFactory:                   binaryEncoderFactory,
		clock:                                  clock,
		registry:                               registry,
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

	objectManager := buffered.NewObjectManager(objectPool)
	objectExporter := buffered.ObjectExporter
	var recursiveComputer *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]
	resultMessage := model_core.MustBuildPatchedMessage(func(resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ResultBuilder {
		result := &model_evaluation_pb.ResultBuilder{}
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

		// Load the set of keys that should be hoisted. If none
		// is provided, all keys are hoisted.
		var hoistedKeys *HoistedKeys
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

		cacheTagSignaturePublicKey := e.cacheTagSignaturePrivateKey.Public().(ed25519.PublicKey)
		commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).
			SetSignaturePublicKey(crypto.MarshalPKIXEd25519PublicKey(cacheTagSignaturePublicKey)).
			SetReferenceFormat(referenceFormat.ToProto()).
			SetObjectEncoders(protorecord.NewEmbedded(action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") }))
		actionTagKeyData := (&model_evaluation_cache_pb.ActionTagKeyDataBuilder{}).
			SetCommonTagKeyData(commonTagKeyData.Build()).
			SetKeyReferencesWithOverridesHash(keyReferencesWithOverridesHasher.Sum(nil)).
			SetChunkingParameters(protorecord.NewEmbedded(actionMessage.Message.GetChunkingParameters(), func(int) *int { panic("action tag key data cannot contain references") }))

		valueGranularityTagKeyReference, graphletGranularityTagKeyReference, err := getCacheGranularities(
			hoistedKeys,
			slices.Concat(e.impureKeyTypes, e.outcomeKeyTypes),
			actionTagKeyData,
			referenceFormat,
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
		// Obtain the values of keys for which overrides are present.
		type overrideValue struct {
			keyReference object.LocalReference
			value        model_core.TopLevelMessage[[]byte, buffered.Reference]
		}
		var overrideValues []overrideValue
		var errIterRegisterOverrides error
		for override := range btree.AllLeaves(ctx, evaluationsReader, overrides, &errIterRegisterOverrides) {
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
		if errIterRegisterOverrides != nil {
			setFailure(status.Convert(errIterRegisterOverrides))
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
		// the build. Register the keys for which overrides are
		// present and the ones that are requested, so that the
		// values of the latter will be computed.
		var queues RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]
		var requestedKeyStates []*KeyState[buffered.Reference, buffered.ReferenceMetadata]
		newRecursiveComputer := func() (*RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], error) {
			queues = e.evaluationQueuesFactory.NewQueues()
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
				deterministicActionEncoder,
				keyedActionEncoder,
				e.clock,
				e.cacheLookupResultIndirectionMaximumAge,
				hoistedKeys,
				e.impureKeyTypes,
				e.outcomeKeyTypes,
			)
			for _, override := range overrideValues {
				if err := recursiveComputer.OverrideKeyState(override.keyReference, override.value); err != nil {
					return nil, err
				}
			}
			requestedKeyStates = make([]*KeyState[buffered.Reference, buffered.ReferenceMetadata], 0, len(requestedKeys))
			for _, requestedKey := range requestedKeys {
				keyState, err := recursiveComputer.GetOrCreateKeyState(requestedKey)
				if err != nil {
					return nil, err
				}
				requestedKeyStates = append(requestedKeyStates, keyState)
			}
			return recursiveComputer, nil
		}

		// Perform the build, reporting progress periodically.
		var errComputeAndUpload error
		recursiveComputer, errComputeAndUpload = evaluateRestartingIfSuperseded(
			ctx,
			newRecursiveComputer,
			func(ctx context.Context, recursiveComputer *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]) error {
				return evaluateAndUpload(
					ctx,
					recursiveComputer,
					queues,
					requestedKeyStates,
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
					},
				)
			},
			objectPool.FlushTags,
			e.maximumSupersededEvaluationRestarts,
		)
		if recursiveComputer == nil {
			setFailure(status.Convert(errComputeAndUpload))
			return result
		}

		outcomes, err := recursiveComputer.GetEvaluations(ctx, requestedKeyStates)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}
		if len(outcomes.Message) > 0 {
			createdEvaluations, err := model_core.MarshalAndEncodeDeterministic(
				model_core.NewPatchedMessage[protorecord.PayloadBuilder](
					(&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
						SetElements(btree.BuildAll(outcomes.Message)),
					outcomes.Patcher,
				),
				referenceFormat,
				deterministicActionEncoder,
			)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			capturedEvaluations, err := createdEvaluations.Value.Capture(ctx, objectManager)
			if err != nil {
				setFailure(status.Convert(err))
				return result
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
		createdResult, err := model_core.MarshalAndEncodeDeterministic(
			builtResult,
			referenceFormat,
			deterministicActionEncoder,
		)
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to create marshal and encode result")
		}
		capturedResult, err := createdResult.Value.Capture(ctx, objectManager)
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to capture result")
		}
		exportedResultReference, err := objectExporter.ExportReference(ctx, objectManager.ReferenceObject(capturedResult))
		if err != nil {
			return nil, 0, util.StatusWrap(err, "Failed to export result")
		}
		decodableResultReference := model_core.CopyDecodable(createdResult, exportedResultReference)
		resultReference = &decodableResultReference
	}

	// Tags are created asynchronously. Wait for them to be written,
	// so that subsequent builds can make use of the cached
	// evaluation results.
	if err := objectPool.FlushTags(ctx); err != nil {
		return nil, 0, util.StatusWrap(err, "Failed to write cached evaluation results")
	}
	if recursiveComputer != nil {
		recursiveComputer.outcomeComparisons.Wait()
	}

	resultCode := remoteworker_pb.CurrentState_Completed_SUCCEEDED
	if resultMessage.Message.HasFailure() {
		resultCode = remoteworker_pb.CurrentState_Completed_FAILED
	}
	return resultReference, resultCode, nil
}

// getCacheGranularities returns the references of the
// GranularityTagKeyData messages from which tag key hashes of lookups of
// values and graphlets are derived.
//
// Graphlets are only looked up if a set of hoisted keys is provided. The
// message containing the set is built from its parsed form, so that
// different encodings of the same set yield the same tag keys.
//
// RecursiveComputer always hoists keys of functions that are not pure.
// If such a key were nested, graphlets of keys depending on it would
// contain its value without having it as part of their tag keys. Builds
// that obtained different values would then overwrite each other's
// graphlets.
//
// It also always hoists keys of functions that reduce such values to
// their outcome (e.g., ActionResult, as opposed to RawActionResult).
// Otherwise graphlets of keys depending on them would be keyed by
// values that also record how the outcome was obtained (e.g., which
// worker executed an action). Builds that obtained the same outcome
// in different ways would then not share these graphlets.
//
// As this affects how graphlets are laid out, the types of these keys
// (alwaysHoistedKeyTypes) are added to the set.
//
// TODO: Let the tool that generates sets of hoisted keys know which
// keys are always hoisted, so that it can take this into account when
// picking other keys.
func getCacheGranularities(
	hoistedKeys *HoistedKeys,
	alwaysHoistedKeyTypes []messagetype_pb.TypeView,
	actionTagKeyData *model_evaluation_cache_pb.ActionTagKeyDataBuilder,
	referenceFormat object.ReferenceFormat,
) (valueTagKeyReference, graphletTagKeyReference object.LocalReference, err error) {
	computeReference := func(granularityTagKeyData *model_evaluation_cache_pb.GranularityTagKeyDataBuilder) (object.LocalReference, error) {
		return object.NewLocalReferenceFromData(
			referenceFormat,
			object.OutgoingReferencesList[object.LocalReference]{},
			util.Must(protorecord.Marshal(granularityTagKeyData.SetActionTagKeyData(actionTagKeyData.Build()).Build())),
		)
	}
	valueTagKeyReference, err = computeReference(
		(&model_evaluation_cache_pb.GranularityTagKeyDataBuilder{}).
			SetValue((&wellknown.EmptyBuilder{}).Build()),
	)
	if err != nil {
		return object.LocalReference{}, object.LocalReference{}, err
	}
	if hoistedKeys != nil {
		effectiveHoistedKeys, err := hoistedKeys.WithKeyTypes(alwaysHoistedKeyTypes, referenceFormat)
		if err != nil {
			return object.LocalReference{}, object.LocalReference{}, util.StatusWrap(err, "Failed to add keys that are always hoisted to set of hoisted keys")
		}
		graphletTagKeyReference, err = computeReference(
			(&model_evaluation_cache_pb.GranularityTagKeyDataBuilder{}).
				SetGraphlet(effectiveHoistedKeys.ToBuilder().Build()),
		)
		if err != nil {
			return object.LocalReference{}, object.LocalReference{}, err
		}
	}
	return valueTagKeyReference, graphletTagKeyReference, nil
}

// evaluateAndUpload evaluates a set of requested keys using a
// RecursiveComputer. While evaluation is in progress, the results of
// keys that have been evaluated are uploaded by uploadConcurrency
// goroutines, so that subsequent builds can skip evaluation. Once all
// requested keys have been evaluated, the remaining keys are uploaded
// before returning.
//
// If the evaluation is superseded, errSuperseded is returned once keys
// that are being evaluated have completed, and all keys that have been
// evaluated are uploaded.
//
// If reportProgress is not nil, it is run in the background while
// evaluation is in progress. Its context is cancelled when evaluation
// completes.
func evaluateAndUpload[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	recursiveComputer *RecursiveComputer[TReference, TMetadata],
	queues RecursiveComputerEvaluationQueues[TReference, TMetadata],
	requestedKeyStates []*KeyState[TReference, TMetadata],
	uploadConcurrency uint32,
	reportProgress func(ctx context.Context) error,
) error {
	superseded := false
	if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if reportProgress != nil {
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				return reportProgress(ctx)
			})
		}

		// Launch goroutines for uploading evaluation results,
		// so that subsequent builds can skip evaluation.
		for i := uint32(0); i < uploadConcurrency; i++ {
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

		if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			// Launch goroutines for performing evaluation.
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)

			// Launch goroutines for waiting for build completion.
			for i, requestedKeyState := range requestedKeyStates {
				siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					if err := recursiveComputer.WaitForEvaluation(ctx, requestedKeyState); err == errSuperseded {
						return err
					} else if err != nil {
						return NestedError[TReference, TMetadata]{
							KeyState: requestedKeyStates[i],
							Err:      err,
						}
					}
					return nil
				})
			}

			// Once we've gathered all of the values we are
			// waiting for, we may also stop uploading
			// evaluation results.
			//
			// TODO: This nesting of program.RunLocal() feels
			// and calling this method against
			// recursiveComputer feels a bit convoluted. Is
			// there a way to simplify?
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				<-ctx.Done()
				recursiveComputer.GracefullyStopUploading()
				return nil
			})
			return nil
		}); err != errSuperseded {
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
