package evaluation

import (
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/buffered"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	model_tag_pb "bonanza.build/pkg/proto/model/tag"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/storage/object"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/status"
)

// PROTOTYPE: evaluation sessions in the executor
// (docs/fanout-task-reuse.md on
// sstriker/20261215-fanout-task-reuse-design, §6.2, step 6).
//
// If BONANZA_PROTO_FANOUT_SESSIONS is set, a builder keeps the session
// of the last task it executed: everything that it derived from the
// task's action, except its requested keys and fan_out, including the
// object pool and its upload stream, and the RecursiveComputer with
// goroutines evaluating and uploading its keys. A task whose action
// only differs from it in requested keys and fan_out runs in that
// session (see fanout_session.go and fanout_run.go for what a run
// does). Every run ends once the RecursiveComputer is quiescent and
// tags have been flushed, so that the coordinator and other builders
// can resolve what it stored.
//
// A session is soft state, which nothing else refers to. It is
// dropped if a run fails, is given units that failed elsewhere, ends
// with an error or is cancelled, if the heap exceeds
// BONANZA_PROTO_FANOUT_SESSION_HEAP_BUDGET at the end of a run, if no
// task runs in it for BONANZA_PROTO_FANOUT_SESSION_IDLE_TIMEOUT, or if
// a task of another build arrives. The next run then starts from
// storage, as without sessions.

var (
	errNotATask = errors.New("action is not a task")

	executorSessionsPrometheusMetrics sync.Once

	fanOutSessionsDroppedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "fanout_sessions_dropped_total",
			Help:      "Number of evaluation sessions of fan-out tasks that builders dropped, by reason.",
		},
		[]string{"reason"},
	)
)

// executorTaskSession is the session of a build that a builder keeps
// across the task runs it executes for that build.
type executorTaskSession struct {
	identity [sha256.Size]byte
	session  *executorSession
	fanOut   *fanOutSession[buffered.Reference, buffered.ReferenceMetadata]

	// The context of the session, which is cancelled when the
	// session is dropped. Sending objects of the session's object
	// pool stops when it is cancelled, after which poolDone is
	// closed.
	ctx      context.Context
	cancel   context.CancelFunc
	poolDone chan struct{}

	// The number of runs performed, and the number of cache
	// conflicts and flakes that were reported in results.
	runs                   uint64
	cacheConflictsReported int
	flakesReported         int
}

// executorTaskSessions holds the session that a builder keeps. As a
// builder executes one action at a time, there is at most one.
type executorTaskSessions struct {
	lock    sync.Mutex
	current *executorTaskSession
}

// newObjectPool creates an object pool in which objects that are
// created during evaluation are buffered.
func (e *executor) newObjectPool() (*buffered.ObjectPool, error) {
	evictionSet, err := eviction.NewSetFromConfiguration[object.LocalReference](e.bufferedObjectsCacheReplacementPolicy)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to create eviction set for buffered objects")
	}
	return buffered.NewObjectPool(
		e.bufferedObjectsLimit,
		eviction.NewMetricsSet(evictionSet, "BufferedObjectPool"),
	), nil
}

// readActionMessage reads the message of an action, without deriving
// anything else from it.
func (e *executor) readActionMessage(ctx context.Context, action *model_executewithstorage.NamespacedAction, objectPool *buffered.ObjectPool) (model_core.Message[model_evaluation_pb.ActionView, buffered.Reference], error) {
	if action.Type != actionObjectType || action.Reference == nil {
		return model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]{}, errNotATask
	}
	deterministicActionEncoder, err := e.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		action.Encoders,
		uint32(action.Namespace.ReferenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]{}, err
	}
	actionReader := model_parser.LookupParsedObjectReader(
		model_parser.NewParsedObjectPoolIngester[buffered.Reference](
			e.parsedObjectPool,
			buffered.NewObjectReader(
				model_parser.NewDownloadingObjectReader(
					object_namespacemapping.NewNamespaceAddingDownloader(e.objectDownloader, action.Namespace.InstanceName),
				),
				objectPool,
			),
		),
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[buffered.Reference](deterministicActionEncoder),
			model_parser.NewProtoObjectParser[buffered.Reference, model_evaluation_pb.ActionView](),
		),
	)
	return actionReader.ReadObject(
		ctx,
		model_core.CopyDecodable(
			*action.Reference,
			buffered.ObjectExporter.ImportReference(action.Reference.Value),
		),
	)
}

// getActionIdentity computes the identity of the session of an action:
// a hash of everything in the action except its requested keys and
// fan_out. The overrides are identified by the reference of their
// list, which covers both their keys and their values.
func getActionIdentity(action *model_executewithstorage.NamespacedAction, actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]) ([sha256.Size]byte, error) {
	var identity [sha256.Size]byte
	data, err := protorecord.Marshal(
		(&model_evaluation_cache_pb.ActionTagKeyDataBuilder{}).
			SetCommonTagKeyData((&model_tag_pb.CommonKeyDataBuilder{}).
				SetReferenceFormat(action.Namespace.ReferenceFormat.ToProto()).
				SetObjectEncoders(protorecord.NewEmbedded(action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") })).
				Build()).
			SetChunkingParameters(protorecord.NewEmbedded(actionMessage.Message.GetChunkingParameters(), func(int) *int { panic("chunking parameters cannot contain references") })).
			Build(),
	)
	if err != nil {
		return identity, err
	}
	hasher := sha256.New()
	hasher.Write([]byte(action.Namespace.InstanceName.String()))
	hasher.Write([]byte{0})
	hasher.Write(data)
	if overrides := actionMessage.Message.GetOverridesReference(); overrides.IsSet() {
		overridesReference, err := model_core.FlattenDecodableReference(model_core.Nested(actionMessage, overrides))
		if err != nil {
			return identity, err
		}
		hasher.Write(overridesReference.Value.GetRawReference())
		hasher.Write(overridesReference.GetDecodingParameters())
	}
	copy(identity[:], hasher.Sum(nil))
	return identity, nil
}

// executeInTaskSession executes an action in the session that the
// builder keeps, if the action is a task. It returns false if the
// action is not a task, or if no session can be used for it, in which
// case the action is executed as usual.
func (e *executor) executeInTaskSession(ctx context.Context, action *model_executewithstorage.NamespacedAction) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, bool, error) {
	executorSessionsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(fanOutSessionsDroppedTotal)
	})
	ts := &e.taskSessions
	ts.lock.Lock()
	defer ts.lock.Unlock()

	s := ts.current
	if s != nil {
		select {
		case <-s.fanOut.done:
			// The goroutines of the session terminated.
			e.dropTaskSessionLocked("Terminated")
			s = nil
		case <-s.poolDone:
			// Sending objects to storage failed.
			e.dropTaskSessionLocked("ObjectPool")
			s = nil
		default:
		}
	}

	// Read the action to determine whether it is a task, and to
	// which session it belongs. Objects buffered by the pool of the
	// current session can be read through it.
	var readPool *buffered.ObjectPool
	if s != nil && s.session.namespace == action.Namespace {
		readPool = s.session.objectPool
	} else {
		var err error
		if readPool, err = e.newObjectPool(); err != nil {
			return nil, 0, false, nil
		}
	}
	actionMessage, err := e.readActionMessage(ctx, action, readPool)
	if err != nil || !actionMessage.Message.GetFanOut().IsSet() {
		// Not a task, or an action whose errors are reported
		// as usual.
		return nil, 0, false, nil
	}
	identity, err := getActionIdentity(action, actionMessage)
	if err != nil {
		return nil, 0, false, nil
	}

	if s == nil || s.identity != identity {
		if s != nil {
			e.dropTaskSessionLocked("OtherBuild")
		}
		if s, err = e.newTaskSession(action, identity); err != nil {
			return nil, 0, false, nil
		}
		ts.current = s
		if actionMessage, err = e.readActionMessage(ctx, action, s.session.objectPool); err != nil {
			e.dropTaskSessionLocked("ReadAction")
			return nil, 0, false, nil
		}
	}

	resultReference, resultCode, keep, err := e.runTaskInSession(ctx, s, actionMessage)
	if err != nil || !keep {
		e.dropTaskSessionLocked("Run")
	} else if budget := e.fanOutConfiguration.SessionHeapBudget; budget > 0 && readHeapObjectsBytes() > budget {
		e.dropTaskSessionLocked("HeapBudget")
	} else {
		s.runs++
		e.scheduleTaskSessionIdleTimeout(s, s.runs)
	}
	return resultReference, resultCode, true, err
}

// newTaskSession creates a session for the build of a task. Its
// object pool sends objects to storage, and its RecursiveComputer
// evaluates and uploads keys, until the session is dropped.
func (e *executor) newTaskSession(action *model_executewithstorage.NamespacedAction, identity [sha256.Size]byte) (*executorTaskSession, error) {
	objectPool, err := e.newObjectPool()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &executorTaskSession{
		identity: identity,
		ctx:      ctx,
		cancel:   cancel,
		poolDone: make(chan struct{}),
	}
	go func() {
		if err := objectPool.SendQueuedObjects(ctx, e.dagUploaderClient, action.Namespace); err != nil {
			log.Printf("Evaluation session: failed to send objects: %s", err)
		}
		close(s.poolDone)
	}()
	session, _, failure, err := e.newExecutorSession(ctx, action, objectPool)
	if err == nil && failure != nil {
		err = failure.Err()
	}
	if err == nil {
		var rc *RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]
		var queues RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]
		if rc, queues, err = session.newRecursiveComputer(); err == nil {
			s.session = session
			s.fanOut = startFanOutSession(ctx, rc, queues, int(e.uploadConcurrency))
			return s, nil
		}
	}
	cancel()
	<-s.poolDone
	return nil, err
}

// dropTaskSessionLocked drops the session that the builder keeps.
func (e *executor) dropTaskSessionLocked(reason string) {
	s := e.taskSessions.current
	if s == nil {
		return
	}
	e.taskSessions.current = nil
	writeStoredResults(context.Background(), s.fanOut.rc, "task-session")
	s.fanOut.stop()
	s.cancel()
	<-s.poolDone
	fanOutSessionsDroppedTotal.WithLabelValues(reason).Inc()
}

// scheduleTaskSessionIdleTimeout drops a session if no further run
// is performed in it within the idle timeout.
func (e *executor) scheduleTaskSessionIdleTimeout(s *executorTaskSession, runs uint64) {
	go func() {
		t, tChan := e.clock.NewTimer(e.fanOutConfiguration.SessionIdleTimeout)
		select {
		case <-tChan:
			e.taskSessions.lock.Lock()
			if e.taskSessions.current == s && s.runs == runs {
				e.dropTaskSessionLocked("IdleTimeout")
			}
			e.taskSessions.lock.Unlock()
		case <-s.ctx.Done():
			t.Stop()
		}
	}()
}

// runTaskInSession performs a task run in a session, and stores its
// result. It returns whether the session can be kept.
func (*executor) runTaskInSession(ctx context.Context, s *executorTaskSession, actionMessage model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]) (*model_core.Decodable[object.LocalReference], remoteworker_pb.CurrentState_Completed_Result, bool, error) {
	session := s.session
	rc := s.fanOut.rc
	referenceFormat := session.namespace.ReferenceFormat
	keep := true
	resultMessage := model_core.MustBuildPatchedMessage(func(resultPatcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) *model_evaluation_pb.ResultBuilder {
		result := &model_evaluation_pb.ResultBuilder{}
		setFailure := func(s *status.Status) {
			result.SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
				SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).Build())
			keep = false
		}

		// Determine the requested keys, the units that the
		// task evaluates itself, and the units that failed.
		var errIterRequestedKeys error
		var requestedKeys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference]
		for requestedKeyNode := range btree.AllLeaves(ctx, session.keysReader, model_core.Nested(actionMessage, actionMessage.Message.GetRequestedKeys()), &errIterRequestedKeys) {
			requestedKey, err := model_core.FlattenAny(requestedKeyNode)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			requestedKeys = append(requestedKeys, requestedKey)
		}
		if errIterRequestedKeys != nil {
			setFailure(status.Convert(errIterRequestedKeys))
			return result
		}
		fanOut := actionMessage.Message.GetFanOut()
		localKeys := map[object.LocalReference]struct{}{}
		for _, localKey := range fanOut.GetLocalKeys().All() {
			keyReference, err := getAnyReference(model_core.Nested(actionMessage, localKey), referenceFormat)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			localKeys[keyReference] = struct{}{}
		}
		failedKeys := map[object.LocalReference]error{}
		for _, failedKey := range fanOut.GetFailedKeys().All() {
			keyReference, err := getAnyReference(model_core.Nested(actionMessage, failedKey.GetKey()), referenceFormat)
			if err != nil {
				setFailure(status.Convert(err))
				return result
			}
			failedKeys[keyReference] = status.FromProto(failedKey.GetFailure().GetStatus().ToProto()).Err()
		}
		if len(failedKeys) > 0 {
			// A failure is never replayed from memory.
			keep = false
		}

		requestedKeyStates, taskResult, errComputeAndUpload := s.fanOut.run(ctx, requestedKeys, localKeys, failedKeys)
		if errComputeAndUpload != nil {
			keep = false
			var abortedErr AbortedError
			if errors.As(errComputeAndUpload, &abortedErr) {
				errComputeAndUpload = abortedErr.Err
			}
		} else if taskResult.Failure != nil {
			keep = false
			errComputeAndUpload = taskResult.Failure
		}

		// Report the cache conflicts and flakes that were
		// observed since the previous run.
		cacheConflicts := rc.GetCacheConflicts()
		flakes := rc.GetFlakes()
		newCacheConflicts := cacheConflicts[min(s.cacheConflictsReported, len(cacheConflicts)):]
		newFlakes := flakes[min(s.flakesReported, len(flakes)):]
		s.cacheConflictsReported, s.flakesReported = len(cacheConflicts), len(flakes)

		if failure := session.fillResult(ctx, result, resultPatcher, rc, requestedKeyStates, taskResult.NeededKeys, newCacheConflicts, newFlakes, errComputeAndUpload); failure != nil {
			setFailure(failure)
		}
		return result
	})
	if ctx.Err() != nil {
		// A cancelled run may leave keys failed.
		keep = false
	}
	resultReference, resultCode, err := session.storeResult(ctx, resultMessage)
	return resultReference, resultCode, keep, err
}
