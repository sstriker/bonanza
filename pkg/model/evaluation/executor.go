package evaluation

import (
	"context"
	"crypto/ed25519"
	"time"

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
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"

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
	maximumSupersededEvaluationRestarts    uint32
	binaryEncoderFactory                   model_encoding.BinaryEncoderFactory
	clock                                  clock.Clock
	registry                               *reflection.Registry
	fanOutOptions                          *FanOutOptions
	fanOutSessions                         *fanOutSessionCache[*executorSession]
}

// NewExecutor creates a remote worker that is capable of executing
// remote evaluation requests.
//
// Keys whose type is part of impureKeyTypes may yield different values
// if they are evaluated repeatedly. They are always hoisted. If another
// build wrote a value for such a key first, describing a different
// outcome, evaluation is restarted. If maximumSupersededEvaluationRestarts
// is non-zero, it limits the number of times this is done.
//
// If fanOutOptions is set, builds may let other builders evaluate some of
// the keys.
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
	maximumSupersededEvaluationRestarts uint32,
	binaryEncoderFactory model_encoding.BinaryEncoderFactory,
	clock clock.Clock,
	registry *reflection.Registry,
	fanOutOptions *FanOutOptions,
) remoteworker.Executor[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]] {
	var sessionIdleTimeout time.Duration
	var heapBudgetBytes uint64
	if fanOutOptions != nil {
		sessionIdleTimeout = fanOutOptions.SessionIdleTimeout
		heapBudgetBytes = fanOutOptions.HeapBudgetBytes
	}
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
		maximumSupersededEvaluationRestarts:    maximumSupersededEvaluationRestarts,
		binaryEncoderFactory:                   binaryEncoderFactory,
		clock:                                  clock,
		registry:                               registry,
		fanOutOptions:                          fanOutOptions,
		fanOutSessions:                         newFanOutSessionCache[*executorSession](clock, sessionIdleTimeout, heapBudgetBytes, getHeapBytes),
	}
}

func (executor) CheckReadiness(ctx context.Context) error {
	return nil
}

var actionObjectType = util.Must(protorecord.NewKey(model_evaluation_pb.ActionView{}.Type()))

func (e *executor) Execute(ctx context.Context, action *model_executewithstorage.NamespacedAction, executionTimeout time.Duration, executionEvents chan<- *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], time.Duration, remoteworker_pb.CurrentState_Completed_Result, error) {
	s, err := e.newExecutorSession(action)
	if err != nil {
		return nil, 0, 0, err
	}
	actionMessage, errAction := s.readAction(ctx, action)
	fanOut := actionMessage.Message.GetFanOut()
	releaseSession := (*executorSession).close
	if fanOut.IsSet() {
		// If a previous action evaluated keys on behalf of the
		// same build, any keys on which these depend are likely
		// still in memory.
		key, err := s.getFanOutKey(fanOut)
		if err != nil {
			return nil, 0, 0, util.StatusWrap(err, "Failed to determine build of action")
		}
		attempt := fanOut.GetAttempt()
		if existing, ok := e.fanOutSessions.acquire(key, attempt); ok {
			if existing.isSendingObjects() {
				s = existing
			} else {
				existing.close()
			}
		}
		releaseSession = func(s *executorSession) {
			e.fanOutSessions.release(key, attempt, s)
		}
	} else {
		e.fanOutSessions.dropAll()
	}
	if s.sendingObjectsStopped == nil {
		s.startSendingObjects()
	}

	var resultReference *model_core.Decodable[object.LocalReference]
	var resultCode remoteworker_pb.CurrentState_Completed_Result
	if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		// If writing objects fails, evaluation is interrupted and
		// the error is returned.
		dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			return s.waitForSendingObjectsError(ctx)
		})

		var err error
		resultReference, resultCode, err = e.execute(ctx, s, actionMessage, errAction, executionEvents)
		return err
	}); err != nil {
		s.close()
		return nil, 0, 0, err
	}
	if ctx.Err() == nil && s.isLoaded {
		releaseSession(s)
	} else {
		s.close()
	}
	return resultReference, 0, resultCode, nil
}

// execute an action using a session. Any error that occurred while reading
// the action is provided as an argument, as it is part of the result.
func (e *executor) execute(ctx context.Context, s *executorSession, actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference], errAction error, executionEvents chan<- *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, error) {
	var recursiveComputer *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]
	resultMessage := model_core.MustBuildPatchedMessage(func(resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ResultBuilder {
		result := &model_evaluation_pb.ResultBuilder{}
		setFailure := func(s *status.Status) {
			result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).Build())
		}
		if errAction != nil {
			setFailure(status.Convert(errAction))
			return result
		}
		fanOut := actionMessage.Message.GetFanOut()
		if fanOut.IsSet() {
			if err := checkFanOutDeadline(fanOut, e.clock.Now()); err != nil {
				setFailure(status.Convert(err))
				return result
			}
		}
		if !s.isLoaded {
			if err := s.loadAction(ctx, actionMessage); err != nil {
				setFailure(status.Convert(err))
				return result
			}
		}
		requestedKeys, err := s.readRequestedKeys(ctx, actionMessage)
		if err != nil {
			setFailure(status.Convert(err))
			return result
		}

		// Create a RecursiveComputer for every attempt to perform
		// the build. Register the keys that are requested, so that
		// their values will be computed.
		var fanOutBuild *fanOutBuild
		if !fanOut.IsSet() && shouldFanOut(e.fanOutOptions, s.hoistedKeys) {
			fanOutBuild = s.newFanOutBuild(actionMessage)
		}
		attempt := uint32(0)
		var queues RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]
		var requestedKeyStates []*KeyState[buffered.Reference, buffered.ReferenceMetadata]
		newRecursiveComputer := func() (*RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata], error) {
			queues = e.evaluationQueuesFactory.NewQueues()
			if fanOut.IsSet() {
				// Reuse keys that were evaluated by the
				// previous action, unless some of these
				// turned out to be superseded.
				recursiveComputer := s.recursiveComputer
				s.recursiveComputer = nil
				if recursiveComputer == nil || !recursiveComputer.beginRun(queues) {
					var err error
					recursiveComputer, err = s.newRecursiveComputer(queues)
					if err != nil {
						return nil, err
					}
					recursiveComputer.setFanOutRole(fanOutRoleTask)
					recursiveComputer.beginRun(queues)
				}
				var err error
				requestedKeyStates, err = recursiveComputer.requestTaskKeys(requestedKeys)
				return recursiveComputer, err
			}

			recursiveComputer, err := s.newRecursiveComputer(queues)
			if err != nil {
				return nil, err
			}
			if fanOutBuild != nil {
				recursiveComputer.setFanOutCoordinator(
					&remoteFanOutTaskRunner{
						build:   fanOutBuild,
						attempt: attempt,
					},
					fanOutLimits{
						maximumConcurrentTasks: e.fanOutOptions.MaximumConcurrentTasks,
						maximumTaskSize:        e.fanOutOptions.MaximumTaskSize,
						heapBudgetBytes:        e.fanOutOptions.HeapBudgetBytes,
						probeTime:              fanOutProbeTime,
						minimumRetryInterval:   fanOutMinimumRetryInterval,
						maximumRetryInterval:   fanOutMaximumRetryInterval,
					},
				)
				attempt++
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
			s.supersededEvaluationState,
			newRecursiveComputer,
			func(ctx context.Context, recursiveComputer *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]) error {
				defer recursiveComputer.exportKeysCount()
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

							recursiveComputer.exportKeysCount()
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
									s.referenceFormat,
									s.deterministicEncoder,
								)
								if err != nil {
									return err
								}
								capturedProgress, err := createdProgress.Value.Capture(ctx, s.objectManager)
								if err != nil {
									if ctx.Err() != nil {
										return nil
									}
									return err
								}
								exportedProgressReference, err := s.objectExporter.ExportReference(ctx, s.objectManager.ReferenceObject(capturedProgress))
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
			s.objectPool.FlushTags,
			e.maximumSupersededEvaluationRestarts,
		)
		if recursiveComputer == nil {
			setFailure(status.Convert(errComputeAndUpload))
			return result
		}

		if fanOut.IsSet() {
			// Only report what the builder that evaluates
			// the build can't obtain from the cache.
			taskResult, err := recursiveComputer.getTaskResult(ctx, requestedKeyStates, errComputeAndUpload)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			if err := encodeFanOutTaskResult(
				ctx,
				recursiveComputer.btreeOptions,
				s.referenceFormat,
				resultPatcher,
				s.objectManager,
				taskResult,
				result,
			); err != nil {
				setFailure(status.Convert(err))
			}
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
				s.referenceFormat,
				s.deterministicEncoder,
			)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			capturedEvaluations, err := createdEvaluations.Value.Capture(ctx, s.objectManager)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			result.SetOutcomesReference(resultPatcher.AddDecodableReference(model_core.CopyDecodable(createdEvaluations, capturedEvaluations)).Build())
		}

		if errComputeAndUpload != nil {
			failure, err := recursiveComputer.getFailure(ctx, errComputeAndUpload)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			encodeFailure(resultPatcher, s.objectManager, failure, result)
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
			s.referenceFormat,
			s.deterministicEncoder,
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
	if recursiveComputer != nil {
		recursiveComputer.outcomeComparisons.Wait()
		s.recursiveComputer = recursiveComputer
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
// graphlets. As this affects how graphlets are laid out, these types are
// added to the set.
//
// TODO: Let the tool that generates sets of hoisted keys know that keys
// of functions that are not pure are always hoisted, so that it can take
// this into account when picking other keys.
func getCacheGranularities(
	hoistedKeys *HoistedKeys,
	impureKeyTypes []messagetype_pb.TypeView,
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
		effectiveHoistedKeys, err := hoistedKeys.WithKeyTypes(impureKeyTypes, referenceFormat)
		if err != nil {
			return object.LocalReference{}, object.LocalReference{}, util.StatusWrap(err, "Failed to add keys of functions that are not pure to set of hoisted keys")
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
// evaluated are uploaded. The same holds for errStalled, and for any
// failure that occurs while evaluating keys on behalf of another
// builder, as that builder can use the results of the other keys.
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
	var errEvaluation error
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
			if recursiveComputer.fanOutCoordinator != nil {
				// Let other builders evaluate some of the
				// keys as well.
				dependenciesGroup.Go(recursiveComputer.dispatchTasks)
			}

			// Launch goroutines for waiting for build completion.
			for i, requestedKeyState := range requestedKeyStates {
				siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					if err := recursiveComputer.WaitForEvaluation(ctx, requestedKeyState); err == errSuperseded || err == errStalled {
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
		}); err != errSuperseded && err != errStalled && recursiveComputer.fanOutRole != fanOutRoleTask {
			return err
		} else {
			// Don't let this function fail, as that would
			// interrupt the uploading of keys that have
			// been evaluated.
			errEvaluation = err
			return nil
		}
	}); err != nil {
		return err
	}
	return errEvaluation
}
