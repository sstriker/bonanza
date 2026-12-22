package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"iter"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"
	bonanza_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RecursiveComputerEvaluationQueue represents a queue of evaluation
// keys that are currently not blocked and are ready to be evaluated.
//
// Instances of RecursiveComputer can make use of multiple evaluation
// queues. This can be used to enforce that different types of keys are
// evaluated with different amounts of concurrency. For example, keys
// that are CPU intensive to evaluate can be executed with a concurrency
// proportional to the number of locally available CPU cores, while keys
// that perform long-running network requests can use a higher amount of
// concurrency.
type RecursiveComputerEvaluationQueue[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	queuedKeys     keyStateList[TReference, TMetadata]
	queuedKeysWait bonanza_sync.ConditionVariable

	// Fields below are only used by builders that let other builders
	// evaluate cut points.

	// Potential cut points that are ready to be evaluated by either
	// this builder or another one, and the number of these that are
	// part of a task that no builder has started yet.
	cutPointKeys          keyStateList[TReference, TMetadata]
	offeredCutPointsCount uint64
	// The number of goroutines waiting for keys to be queued.
	idleGoroutinesCount uint64
}

// NewRecursiveComputerEvaluationQueue creates a new
// RecursiveComputerEvaluationQueue that does not have any queues keys.
func NewRecursiveComputerEvaluationQueue[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata]() *RecursiveComputerEvaluationQueue[TReference, TMetadata] {
	var rceq RecursiveComputerEvaluationQueue[TReference, TMetadata]
	rceq.queuedKeys.init()
	rceq.cutPointKeys.init()
	return &rceq
}

// RecursiveComputerEvaluationQueuePicker is used by RecursiveComputer to pick a
// RecursiveComputerEvaluationQueue to which a given key should be assigned.
type RecursiveComputerEvaluationQueuePicker[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// PickQueue returns the queue in which a key of a given
	// format is processed. If isCacheLookup is set, the queue is
	// used while the key's value is being looked up in the cache.
	// Cache lookups mostly wait for storage, so they may be
	// processed with a higher concurrency than evaluation of keys
	// that is CPU bound. Upon a cache miss, the key is moved to the
	// queue returned with isCacheLookup unset to be evaluated.
	PickQueue(keyTypeName string, isCacheLookup bool) *RecursiveComputerEvaluationQueue[TReference, TMetadata]
}

// RecursiveComputer can be used to compute values, taking dependencies
// between keys into account.
//
// Whenever the computation function requests the value for a key that
// has not been computed before, the key of the dependency is placed in
// a queue. Once the values of all previously missing dependencies are
// available, computation of the original key is restarted. This process
// repeates itself until all requested keys are exhausted.
type RecursiveComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	base                               Computer[TReference, TMetadata]
	evaluationQueuePicker              RecursiveComputerEvaluationQueuePicker[TReference, TMetadata]
	referenceFormat                    object.ReferenceFormat
	objectManager                      model_core.ObjectManager[TReference, TMetadata]
	tagStore                           model_tag.BoundStore[TReference]
	valueGranularityTagKeyReference    object.LocalReference
	graphletGranularityTagKeyReference object.LocalReference
	graphletReader                     model_parser.MessageObjectReader[TReference, model_evaluation_pb.GraphletView]
	lookupResultReader                 model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResultView]
	lookupResultInitialReader          model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_InitialView]
	keysReader                         model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]]
	cacheDeterministicEncoder          model_encoding.DeterministicBinaryEncoder
	cacheKeyedEncoder                  model_encoding.KeyedBinaryEncoder
	clock                              clock.Clock
	hoistedKeys                        *HoistedKeys

	// Options that are needed to construct B-trees and messages
	// containing Spillable fields that are stored in evaluation
	// results.
	btreeOptions btree.Options[TMetadata]
	spillOptions spill.Options[TMetadata]

	// The maximum amount of time an initial lookup result may
	// indicate that it contains indirection. After this amount of
	// time has passed, lookup results are no longer merged.
	// Instead, they are overwritten with ones only describing the
	// current evaluation.
	cacheLookupResultIndirectionMaximumAge time.Duration

	lock sync.RWMutex

	// Map of all keys that have been requested.
	keys map[object.LocalReference]*KeyState[TReference, TMetadata]
	// Number of keys that are overridden.
	overriddenKeysCount uint64
	// Properties of the types of these keys, keyed by the name of
	// the type.
	keyTypes map[string]*keyTypeProperties[TReference, TMetadata]

	// Whether beginRun() is used to evaluate multiple sets of keys,
	// and the keys that were created since it was last called.
	servesMultipleRuns   bool
	keysCreatedDuringRun []*KeyState[TReference, TMetadata]

	// Keys which are currently blocked on one or more other keys.
	blockedKeys keyStateList[TReference, TMetadata]

	// Keys that are currently being evaluated, which is at most
	// equal to the number of goroutines calling
	// ProcessNextEvaluatableKey().
	evaluatingKeys keyStateList[TReference, TMetadata]

	// If set, cut points may be evaluated by other builders.
	fanOutCoordinator *fanOutCoordinator[TReference, TMetadata]

	// The role of this evaluation if the build is evaluated by
	// multiple builders. If this evaluation is a task, waitingKeys
	// contains the cut points that need to be evaluated by others.
	// stalled is closed once there is nothing left to evaluate that
	// does not depend on these.
	fanOutRole  fanOutRole
	waitingKeys keyStateList[TReference, TMetadata]
	isStalled   bool
	stalled     chan struct{}

	// Total number of keys for which evaluation should be attempted.
	evaluatableKeysCount uint64

	// For every tag containing the value of a key of a function that
	// is not pure, the reference of the LookupResult whose value is
	// used by this evaluation, keyed by the hash of the tag key.
	impureResults map[[sha256.Size]byte]TReference
	// The entries that were added to impureResults since the start
	// of the current run, in the order in which they were added.
	impureResultsOfRun []impureResult[TReference, TMetadata]
	// Values of such keys that storage kept instead of ones having a
	// different outcome that were written by this evaluation, or by
	// evaluations that were restarted because of it. If set to nil,
	// the evaluation can't be superseded.
	supersedingResults map[supersedingResult]struct{}
	// Values of such keys that describe successful outcomes, for
	// which storage kept failures instead. They were written by this
	// evaluation, or by evaluations that were restarted. They are
	// keyed and referenced in the same way as impureResults.
	retainedResults map[[sha256.Size]byte]TReference
	// Comparisons of outcomes that are performed in the background,
	// and the context that they use.
	outcomeComparisons        sync.WaitGroup
	outcomeComparisonsContext context.Context

	// Set if the evaluation was superseded, meaning that it no
	// longer starts evaluating any keys (see supersedeLocked()).
	superseded bool
	// Closed once the evaluation was superseded, and no keys are
	// being evaluated anymore.
	drained chan struct{}

	evaluatedKeys       keyStateList[TReference, TMetadata]
	shouldStopUploading bool
	evaluatedKeysWait   bonanza_sync.ConditionVariable
	uploadingKeys       keyStateList[TReference, TMetadata]
	completedKeys       keyStateList[TReference, TMetadata]
}

// NewRecursiveComputer creates a new RecursiveComputer that is in the
// initial state (i.e., having no queued or evaluated keys).
//
// Keys whose type is part of impureKeyTypes may yield different values
// if they are evaluated repeatedly. They are always hoisted, even if
// they are not part of the set of hoisted keys. The tag key of graphlets
// must therefore depend on these types (see getCacheGranularities()).
func NewRecursiveComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	base Computer[TReference, TMetadata],
	evaluationQueuePicker RecursiveComputerEvaluationQueuePicker[TReference, TMetadata],
	referenceFormat object.ReferenceFormat,
	chunkingParameters chunking.Parameters,
	objectManager model_core.ObjectManager[TReference, TMetadata],
	tagStore model_tag.BoundStore[TReference],
	valueGranularityTagKeyReference object.LocalReference,
	graphletGranularityTagKeyReference object.LocalReference,
	graphletReader model_parser.MessageObjectReader[TReference, model_evaluation_pb.GraphletView],
	lookupResultReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResultView],
	lookupResultInitialReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_InitialView],
	keysReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]],
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder,
	cacheKeyedEncoder model_encoding.KeyedBinaryEncoder,
	clock clock.Clock,
	cacheLookupResultIndirectionMaximumAge time.Duration,
	hoistedKeys *HoistedKeys,
	impureKeyTypes []messagetype_pb.TypeView,
) *RecursiveComputer[TReference, TMetadata] {
	rc := &RecursiveComputer[TReference, TMetadata]{
		base:                               base,
		evaluationQueuePicker:              evaluationQueuePicker,
		referenceFormat:                    referenceFormat,
		objectManager:                      objectManager,
		tagStore:                           tagStore,
		valueGranularityTagKeyReference:    valueGranularityTagKeyReference,
		graphletGranularityTagKeyReference: graphletGranularityTagKeyReference,
		graphletReader:                     graphletReader,
		lookupResultReader:                 lookupResultReader,
		lookupResultInitialReader:          lookupResultInitialReader,
		keysReader:                         keysReader,
		cacheDeterministicEncoder:          cacheDeterministicEncoder,
		cacheKeyedEncoder:                  cacheKeyedEncoder,
		clock:                              clock,
		hoistedKeys:                        hoistedKeys,

		cacheLookupResultIndirectionMaximumAge: cacheLookupResultIndirectionMaximumAge,

		btreeOptions: btree.Options[TMetadata]{
			Capturer:           objectManager,
			Encoder:            cacheDeterministicEncoder,
			ChunkingParameters: chunkingParameters,
		},
		spillOptions: spill.Options[TMetadata]{
			Capturer:         objectManager,
			Encoder:          cacheDeterministicEncoder,
			ReferenceFormat:  referenceFormat,
			MinimumSizeBytes: chunkingParameters.GetMinimumSizeBytes(),
		},

		keys:            map[object.LocalReference]*KeyState[TReference, TMetadata]{},
		keyTypes:        map[string]*keyTypeProperties[TReference, TMetadata]{},
		impureResults:   map[[sha256.Size]byte]TReference{},
		retainedResults: map[[sha256.Size]byte]TReference{},
		drained:         make(chan struct{}),
		stalled:         make(chan struct{}),

		outcomeComparisonsContext: context.Background(),
	}
	registerStatisticsMetrics()
	if len(impureKeyTypes) > 0 {
		registerImpureResultsMetrics()
	}
	for _, keyType := range impureKeyTypes {
		rc.getKeyTypePropertiesLocked(keyType.String()).impure = true
	}
	rc.blockedKeys.init()
	rc.waitingKeys.init()
	rc.evaluatingKeys.init()
	rc.evaluatedKeys.init()
	rc.uploadingKeys.init()
	rc.completedKeys.init()
	return rc
}

// beginRun prepares the RecursiveComputer for evaluating another set of
// keys, using a new set of queues. It must be called before requesting
// any keys, and only if goroutines that evaluated keys during the
// previous run have terminated.
//
// Keys that were evaluated successfully during previous runs remain
// available. All others are discarded, so that they are looked up in the
// cache and evaluated once more if they are still needed. This also
// applies to keys that failed, as they may have done so because the
// previous run was interrupted.
//
// If the evaluation was superseded, or if any results could not be
// uploaded, the RecursiveComputer can't be used any longer, and false is
// returned. In the latter case others would not be able to obtain these
// results from the cache, even though they are treated as evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) beginRun(evaluationQueuePicker RecursiveComputerEvaluationQueuePicker[TReference, TMetadata]) bool {
	rc.lock.Lock()
	defer rc.lock.Unlock()

	if rc.superseded || !rc.uploadingKeys.empty() {
		return false
	}
	if !rc.evaluatingKeys.empty() {
		panic("previous run is still evaluating keys")
	}
	for _, ks := range rc.keysCreatedDuringRun {
		if !ks.valueState.isEvaluated() || ks.valueState.getError() != nil {
			delete(rc.keys, ks.keyReference)
		}
	}
	clear(rc.keysCreatedDuringRun)
	rc.keysCreatedDuringRun = rc.keysCreatedDuringRun[:0]
	rc.servesMultipleRuns = true
	rc.evaluationQueuePicker = evaluationQueuePicker
	for keyTypeName, keyType := range rc.keyTypes {
		keyType.evaluationQueue = evaluationQueuePicker.PickQueue(keyTypeName, false)
		keyType.cacheLookupQueue = evaluationQueuePicker.PickQueue(keyTypeName, true)
	}
	rc.evaluatableKeysCount = 0
	rc.blockedKeys.init()
	rc.waitingKeys.init()
	if rc.isStalled {
		rc.isStalled = false
		rc.stalled = make(chan struct{})
	}
	rc.shouldStopUploading = false
	rc.impureResultsOfRun = nil
	return true
}

// ProcessNextEvaluatableKey blocks until one or more keys are queued for
// evaluation. After that it will attempt to evaluate it. It returns
// false if no more keys should be evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) ProcessNextEvaluatableKey(ctx context.Context, rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) bool {
	ks, valueState, ok := rc.takeEvaluatableKey(ctx, rceq)
	if !ok {
		return false
	}
	newValueState, missingDependencies := valueState.evaluate(ctx, rc, ks)

	rc.lock.Lock()
	rc.evaluatingKeys.remove(ks)
	ks.progress = nil
	rc.completeKeyLocked(ks, newValueState, missingDependencies)
	if rc.superseded && rc.evaluatingKeys.empty() {
		close(rc.drained)
	}
	rc.lock.Unlock()
	return true
}

// takeEvaluatableKey blocks until one or more keys are queued for
// evaluation, and marks the first one as being evaluated. The value state
// against which evaluation needs to be performed is returned as well.
func (rc *RecursiveComputer[TReference, TMetadata]) takeEvaluatableKey(ctx context.Context, rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) (*KeyState[TReference, TMetadata], valueState[TReference, TMetadata], bool) {
	rc.lock.Lock()
	for {
		if rc.superseded {
			// The evaluation is going to be restarted. There
			// is no need to wake up goroutines that are
			// already waiting for keys to be queued, as their
			// context is cancelled once
			// WaitForEvaluation() returns.
			rc.lock.Unlock()
			return nil, nil, false
		}
		if rc.servesMultipleRuns && ctx.Err() != nil {
			// The run has ended. Leave any remaining keys
			// to subsequent runs.
			rc.lock.Unlock()
			return nil, nil, false
		}
		if !rceq.queuedKeys.empty() || rc.canTakeCutPointLocked(rceq) {
			// One or more keys are available for evaluation.
			break
		}
		// Failure to wait causes the lock to be released, which
		// means the counter can't be decremented. This only
		// happens if evaluation is about to terminate.
		rceq.idleGoroutinesCount++
		if err := rceq.queuedKeysWait.Wait(ctx, &rc.lock); err != nil {
			return nil, nil, false
		}
		rceq.idleGoroutinesCount--
	}

	// Extract the first queued key.
	var ks *KeyState[TReference, TMetadata]
	if rc.canTakeCutPointLocked(rceq) && (rceq.queuedKeys.empty() || rceq.cutPointKeys.head.nextKey.queueSequenceNumber < rceq.queuedKeys.head.nextKey.queueSequenceNumber) {
		ks = rc.takeCutPointLocked(rceq)
	} else {
		ks = rceq.queuedKeys.popFirst()
	}
	rc.evaluatableKeysCount--
	rc.evaluatingKeys.pushLast(ks)
	ks.currentEvaluationStart = rc.clock.Now()
	if ks.restarts == 0 {
		ks.firstEvaluationStart = ks.currentEvaluationStart
	}
	valueState := ks.valueState
	rc.lock.Unlock()
	return ks, valueState, true
}

// completeKeyLocked processes the outcome of an attempt to evaluate a
// key. The key must no longer be part of the list of keys that are being
// evaluated. This either causes the key to become evaluated, to be
// blocked on its missing dependencies, or to be queued once more.
//
// If this causes all remaining keys to be blocked, there are cyclic
// dependencies between them, which are broken.
func (rc *RecursiveComputer[TReference, TMetadata]) completeKeyLocked(ks *KeyState[TReference, TMetadata], newValueState valueState[TReference, TMetadata], missingDependencies []*KeyState[TReference, TMetadata]) {
	if oldValueState := ks.valueState; !oldValueState.isEvaluated() {
		ks.valueState = newValueState
		if len(missingDependencies) == 0 && !newValueState.isEvaluated() {
			// A cache lookup yielded a miss. Move the key
			// to its regular queue to evaluate it.
			rc.enqueueForEvaluation(ks)
		} else if len(missingDependencies) == 0 {
			// Successful evaluation.
			if oldValueState.isCacheLookup() {
				ks.keyType.cachedKeysTotal.Inc()
			} else {
				ks.keyType.computedKeysTotal.Inc()
			}
			rc.evaluatedKeyState(ks)
		} else {
			if ks.blockedCount != 0 {
				panic("key that is currently being evaluated cannot be blocked")
			}
			ks.restarts++
			restartImmediately := true
			for _, ksDep := range missingDependencies {
				if !ksDep.valueState.isEvaluated() {
					ksDep.blocking = append(ksDep.blocking, ks)
					if ks.blockedCount == 0 {
						rc.blockedKeys.pushLast(ks)
					}
					ks.blockedCount++
					restartImmediately = false
				}
			}
			if restartImmediately {
				rc.enqueueForEvaluation(ks)
			}
		}
	}
	rc.resolveLackOfProgressLocked()
}

// resolveLackOfProgressLocked is called after processing the outcome of
// an attempt to evaluate a key. It checks whether there are any keys
// left that can be evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveLackOfProgressLocked() {
	for !rc.superseded && rc.evaluatableKeysCount == 0 && rc.evaluatingKeys.empty() && rc.getDelegatedKeysCountLocked() == 0 {
		if !rc.waitingKeys.empty() {
			// There are cut points that need to be
			// evaluated by other builders. Even if there
			// are cycles, don't report them, as they may no
			// longer exist once those cut points have been
			// evaluated.
			rc.stallLocked()
			return
		}
		if rc.blockedKeys.empty() {
			return
		}

		// There are keys blocking others, even though none of
		// them are queued or being evaluated. This means we
		// have one or more cycles. Breaking cycles either
		// causes keys to be queued for evaluation, or reduces
		// the number of blocked keys.
		rc.breakCyclesLocked()
	}
}

// breakCyclesLocked is called if all keys that have not been evaluated
// are blocked, meaning that there are cyclic dependencies between them.
// Cache lookups of keys on a cycle are disabled. If none of these keys
// are performing a cache lookup, keys on the cycle are marked as failed.
func (rc *RecursiveComputer[TReference, TMetadata]) breakCyclesLocked() {
	// Due to the way cache lookups are performed,
	// there may be dependencies between keys that
	// after a cache miss and evaluation turn out to
	// be non-existent.
	blockedOn := make(map[*KeyState[TReference, TMetadata]][]*KeyState[TReference, TMetadata], rc.blockedKeys.count)
	for ks := range rc.blockedKeys.all() {
		for _, ksBlocked := range ks.blocking {
			blockedOn[ksBlocked] = append(blockedOn[ksBlocked], ks)
		}
	}

	blockedCyclic := make(map[*KeyState[TReference, TMetadata]]bool, rc.blockedKeys.count)
	disabledCacheLookupOnAKey := false
	for ksIter := &rc.blockedKeys.head.nextKey; *ksIter != &rc.blockedKeys.head; {
		if ks := *ksIter; ks.isBlockedCyclic(blockedOn, blockedCyclic) {
			if newValueState := ks.valueState.disableCacheLookup(); newValueState != nil {
				ks.valueState = newValueState
				if rc.fanOutCoordinator != nil {
					// Other builders can't determine
					// whether a cycle exists, as each
					// of them may only see a part.
					ks.evaluateCutPointLocally = true
				}
				rc.forceUnblockKeyState(ks, blockedOn[ks])
				rc.enqueueForEvaluation(ks)
				disabledCacheLookupOnAKey = true
				continue
			}
		}
		ksIter = &(*ksIter).nextKey
	}

	if !disabledCacheLookupOnAKey {
		ksCyclic := rc.blockedKeys.head.nextKey
		for !ksCyclic.isBlockedCyclic(blockedOn, blockedCyclic) {
			ksCyclic = ksCyclic.nextKey
			if ksCyclic == &rc.blockedKeys.head {
				panic("no cyclic blocked keys found")
			}
		}

		// isBlockedCyclic() also returns true for
		// keys that are merely blocked on a cycle,
		// such as the requested key. Such keys may
		// not block any other keys, meaning that
		// failing the keys they block would not
		// make any progress. Follow blockers that
		// are blocked on a cycle until a key is
		// encountered twice. That key is part of
		// the cycle, meaning it blocks at least one
		// other key on the cycle.
		//
		// Keep track of the path that was followed,
		// so that the keys on the cycle can be
		// reported.
		var path []*KeyState[TReference, TMetadata]
		pathIndices := map[*KeyState[TReference, TMetadata]]int{}
		for {
			if index, ok := pathIndices[ksCyclic]; ok {
				path = path[index:]
				break
			}
			pathIndices[ksCyclic] = len(path)
			path = append(path, ksCyclic)
			i := slices.IndexFunc(blockedOn[ksCyclic], func(ksBlocker *KeyState[TReference, TMetadata]) bool {
				return ksBlocker.isBlockedCyclic(blockedOn, blockedCyclic)
			})
			if i < 0 {
				panic("cyclic blocked key is not blocked on any other cyclic blocked key")
			}
			ksCyclic = blockedOn[ksCyclic][i]
		}

		// Construct an error containing all keys on
		// the cycle. path[0] is ksCyclic, which is
		// blocked on path[1], and so on. The last key
		// on the path is blocked on ksCyclic. This
		// causes the stack trace to start and end
		// with ksCyclic.
		errCycle := NestedError[TReference, TMetadata]{
			KeyState: ksCyclic,
			Err:      errors.New("cyclic dependency detected"),
		}
		for i := len(path) - 1; i >= 0; i-- {
			errCycle = NestedError[TReference, TMetadata]{
				KeyState: path[i],
				Err:      errCycle,
			}
		}

		// Unblock all keys blocked by the cyclic key
		// before marking any of them as failed. Keys
		// may also be blocked on each other. Marking
		// one of them as failed would decrement the
		// blocked count of others, causing it to no
		// longer match blockedOn. Unblocking a key
		// removes it from the keys blocking it, so
		// that this no longer happens.
		//
		// Iterate over a copy, as forceUnblockKeyState()
		// removes entries from ksCyclic.blocking.
		ksBlockedList := slices.Clone(ksCyclic.blocking)
		for _, ksBlocked := range ksBlockedList {
			rc.forceUnblockKeyState(ksBlocked, blockedOn[ksBlocked])
		}
		for _, ksBlocked := range ksBlockedList {
			ksBlocked.valueState = ksBlocked.valueState.gotFailedDependency(
				errCycle,
			)
			rc.evaluatedKeyState(ksBlocked)
		}
	}
}

// ProcessNextUploadableKey processes one of the recently evaluated keys
// and uploads its results into storage, so that subsequent builds can
// reuse cached results.
func (rc *RecursiveComputer[TReference, TMetadata]) ProcessNextUploadableKey(ctx context.Context) (bool, error) {
	rc.lock.Lock()
	for {
		if !rc.evaluatedKeys.empty() {
			// One or more keys are available for uploading.
			break
		}
		if rc.shouldStopUploading {
			rc.lock.Unlock()
			return false, nil
		}

		if err := rc.evaluatedKeysWait.Wait(ctx, &rc.lock); err != nil {
			return false, err
		}
	}

	ks := rc.evaluatedKeys.popFirst()
	rc.uploadingKeys.pushLast(ks)
	valueState := ks.valueState
	rc.lock.Unlock()

	newValueState, err := valueState.upload(ctx, rc, ks)
	if err != nil {
		return false, err
	}

	rc.lock.Lock()
	ks.valueState = newValueState
	rc.uploadingKeys.remove(ks)
	rc.completedKeys.pushLast(ks)
	rc.lock.Unlock()
	return true, nil
}

// GracefullyStopUploading can be used to ensure that calls to
// ProcessNextUploadableKey() no longer block, but immediately return if
// no keys need to be uploaded.
func (rc *RecursiveComputer[TReference, TMetadata]) GracefullyStopUploading() {
	rc.lock.Lock()
	rc.shouldStopUploading = true
	rc.evaluatedKeysWait.Broadcast()
	rc.lock.Unlock()
}

func (rc *RecursiveComputer[TReference, TMetadata]) evaluatedKeyState(ks *KeyState[TReference, TMetadata]) {
	if !ks.valueState.isEvaluated() {
		panic("value state does not indicate the current key is evaluated")
	}

	// TODO: If ks.valueState.getError() returns a non-nil value,
	// we should recursively ksBlocked.gotFailedDependency(). That
	// way we report build failures more quickly.
	for _, ksBlocked := range ks.blocking {
		if ksBlocked.blockedCount == 0 {
			panic("blocked key has invalid blocked count")
		}
		if rc.fanOutCoordinator != nil && ks.valueState.getError() != nil {
			// Failures are not stored in the cache. Other
			// builders would thus need to evaluate the
			// failing key once more.
			ksBlocked.evaluateCutPointLocally = true
		}
		ksBlocked.blockedCount--
		if ksBlocked.blockedCount == 0 {
			rc.blockedKeys.remove(ksBlocked)
			rc.enqueueForEvaluation(ksBlocked)
		}
	}
	ks.blocking = nil

	if ks.evaluatedWait != nil {
		close(ks.evaluatedWait)
		ks.evaluatedWait = nil
	}

	rc.evaluatedKeys.pushLast(ks)
	rc.evaluatedKeysWait.Broadcast()
}

func (rc *RecursiveComputer[TReference, TMetadata]) forceUnblockKeyState(ks *KeyState[TReference, TMetadata], blockedOn []*KeyState[TReference, TMetadata]) {
	if ks.blockedCount != uint32(len(blockedOn)) {
		panic("key blocked count does not match the provided number of blockers")
	}
	for _, ksBlocker := range blockedOn {
		ksBlocker.blocking[slices.Index(ksBlocker.blocking, ks)] = ksBlocker.blocking[len(ksBlocker.blocking)-1]
		ksBlocker.blocking[len(ksBlocker.blocking)-1] = nil
		ksBlocker.blocking = ksBlocker.blocking[:len(ksBlocker.blocking)-1]
	}
	ks.blockedCount = 0
	rc.blockedKeys.remove(ks)
}

// isHoistedKey returns whether keys depending on a given key should
// hoist it, as opposed to nesting it into their graphlets. All keys are
// hoisted if the client did not provide a set of keys.
func (rc *RecursiveComputer[TReference, TMetadata]) isHoistedKey(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) bool {
	if rc.hoistedKeys == nil {
		return true
	}
	// As the reference of the key could be computed, the same
	// holds for those of its type, and after erasing its links.
	return util.Must(HoistedKeysContainsKey(rc.hoistedKeys, keyReference, key, rc.referenceFormat))
}

// storesGraphlets returns whether the graphlet of a key is stored in the
// cache, in addition to its value.
//
// If no set of hoisted keys is provided, graphlets only consist of a
// single evaluation. As these can be reconstructed from the value and
// the dependencies of the key, storing them serves no purpose.
//
// The same is done for keys of functions that are not pure. Tag keys of
// graphlets depend on the set of hoisted keys, while those of values
// don't. If graphlets of such keys were stored, builds providing
// different sets could each obtain a graphlet containing a different
// value. Having a single entry causes all builds to agree on the value.
func (rc *RecursiveComputer[TReference, TMetadata]) storesGraphlets(ks *KeyState[TReference, TMetadata]) bool {
	return rc.hoistedKeys != nil && !ks.impure
}

// getKeyTypePropertiesLocked returns the properties of all keys of a
// given type.
func (rc *RecursiveComputer[TReference, TMetadata]) getKeyTypePropertiesLocked(keyTypeName string) *keyTypeProperties[TReference, TMetadata] {
	properties, ok := rc.keyTypes[keyTypeName]
	if !ok {
		properties = newKeyTypeProperties(keyTypeName, rc.evaluationQueuePicker)
		properties.isPotentialFanOutCutPoint = rc.fanOutRole != fanOutRoleNone && rc.base.IsPotentialFanOutCutPoint(keyTypeName)
		rc.keyTypes[keyTypeName] = properties
	}
	return properties
}

func (rc *RecursiveComputer[TReference, TMetadata]) getOrCreateKeyStateLocked(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], keyMessageFetcher messageFetcher[TReference, TMetadata]) *KeyState[TReference, TMetadata] {
	ks, ok := rc.keys[keyReference]
	if !ok {
		// Brand new key.
		keyTypeName := key.Message.GetType().String()
		keyType := rc.getKeyTypePropertiesLocked(keyTypeName)
		ks = &KeyState[TReference, TMetadata]{
			keyReference:      keyReference,
			keyType:           keyType,
			hoisted:           keyType.impure || rc.isHoistedKey(keyReference, key),
			impure:            keyType.impure,
			keyMessageFetcher: keyMessageFetcher,
			valueState:        initialValueState[TReference, TMetadata]{},
		}
		rc.keys[keyReference] = ks
		if rc.servesMultipleRuns {
			rc.keysCreatedDuringRun = append(rc.keysCreatedDuringRun, ks)
		}
		rc.enqueueForEvaluation(ks)
	} else if ks.keyMessageFetcher == nil {
		// Key for which an override was created, but the key
		// message itself was up to this point still unknown.
		ks.keyMessageFetcher = keyMessageFetcher
	}
	return ks
}

func (rc *RecursiveComputer[TReference, TMetadata]) newEnvironment(ctx context.Context, ks *KeyState[TReference, TMetadata]) *recursivelyComputingEnvironment[TReference, TMetadata] {
	return &recursivelyComputingEnvironment[TReference, TMetadata]{
		computer: rc,
		context:  ctx,
		keyState: ks,

		missingDependencies:        map[*KeyState[TReference, TMetadata]]struct{}{},
		directVariableDependencies: map[*KeyState[TReference, TMetadata]]struct{}{},
	}
}

// GetOrCreateKeyState looks up the key state for a given key. If the
// key state does not yet exist, it is created.
func (rc *RecursiveComputer[TReference, TMetadata]) GetOrCreateKeyState(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) (*KeyState[TReference, TMetadata], error) {
	keyReference, err := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
	if err != nil {
		return nil, err
	}
	keyMessageFetcher := &staticMessageFetcher[TReference, TMetadata]{
		message: key,
	}
	rc.lock.Lock()
	ks := rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher)
	rc.lock.Unlock()
	return ks, nil
}

// GetKeyStateKeyMessage returns the message of the key that is
// associated with the provided KeyState. This can, for example, be used
// to generate proper stack traces using the KeyState instances
// referenced by NestedError.
func (rc *RecursiveComputer[TReference, TMetadata]) GetKeyStateKeyMessage(ctx context.Context, ks *KeyState[TReference, TMetadata]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], error) {
	return ks.keyMessageFetcher.getAny(ctx, rc)
}

func (rc *RecursiveComputer[TReference, TMetadata]) computeDependenciesHashRecordReference(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) object.LocalReference {
	dependenciesHashRecord, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_evaluation_cache_pb.DependenciesHashRecordView] {
		return (&model_evaluation_cache_pb.DependenciesHashRecordBuilder{}).
			SetKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: keyReference,
			})).
			SetValue(model_core.EmbedTopLevelOpaque(patcher, model_core.NewDiscardingObjectCapturer[TReference](), value).Build()).
			Build()
	}))
	return util.Must(object.NewLocalReferenceFromData(rc.referenceFormat, dependenciesHashRecord.OutgoingReferences, dependenciesHashRecord.Message.Raw()))
}

// OverrideKeyState overrides the value for a given key. This prevents
// the key from getting evaluated, and causes evaluation of keys that
// depend on it to receive the injected value.
func (rc *RecursiveComputer[TReference, TMetadata]) OverrideKeyState(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) error {
	dependenciesHashRecordReference := rc.computeDependenciesHashRecordReference(keyReference, value)
	rc.lock.Lock()
	if _, ok := rc.keys[keyReference]; !ok {
		rc.keys[keyReference] = &KeyState[TReference, TMetadata]{
			keyReference: keyReference,
			// Keys that are overridden must always be
			// hoisted. As they are inputs of the build that
			// don't have any dependencies of their own,
			// nesting them would cause cache lookups for
			// graphlets to no longer depend on their values.
			hoisted: true,
			valueState: &overriddenValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
					dependenciesHashRecordReference: dependenciesHashRecordReference,
					graphletHeight:                  0,
				},
				value: value,
			},
		}
		rc.overriddenKeysCount++
	}
	rc.lock.Unlock()
	return nil
}

// WaitForEvaluation blocks until a given key has evaluated. Once
// evaluated, any errors evaluating the key are returned. If the
// evaluation is superseded before that happens, errSuperseded is
// returned once no keys are being evaluated anymore. If the evaluation
// stalls, errStalled is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) WaitForEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata]) error {
	rc.lock.Lock()
	if !ks.valueState.isEvaluated() {
		// Key has not finished evaluating. Wait for it to
		// finish. As we only tend to wait on a very small
		// number of keys, a channel is not created by default.
		if ks.evaluatedWait == nil {
			ks.evaluatedWait = make(chan struct{})
		}
		evaluatedWait := ks.evaluatedWait
		rc.lock.Unlock()
		select {
		case <-evaluatedWait:
		case <-rc.drained:
		case <-rc.stalled:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}
		rc.lock.Lock()
		if !ks.valueState.isEvaluated() {
			superseded := rc.superseded
			rc.lock.Unlock()
			if superseded {
				return errSuperseded
			}
			return errStalled
		}
	}
	valueState := ks.valueState
	rc.lock.Unlock()
	return valueState.getError()
}

// GetProgress returns a Protobuf message containing counters on the
// number of keys that have been evaluated, are currently queued, or are
// currently blocked on other keys. In addition to that, it returns the
// list of keys that are currently being evaluated. This message can be
// returned to clients to display progress.
func (rc *RecursiveComputer[TReference, TMetadata]) GetProgress(ctx context.Context) (model_core.PatchedMessage[*model_evaluation_pb.ProgressBuilder, TMetadata], error) {
	rc.lock.Lock()
	evaluatingKeys := make([]*KeyState[TReference, TMetadata], 0, rc.evaluatingKeys.count)
	evaluatingKeysProgress := make([][]byte, 0, rc.evaluatingKeys.count)
	for ks := range rc.evaluatingKeys.all() {
		evaluatingKeys = append(evaluatingKeys, ks)
		evaluatingKeysProgress = append(evaluatingKeysProgress, ks.progress)
	}
	delegatedKeysCount := rc.getDelegatedKeysCountLocked()
	rc.lock.Unlock()

	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_evaluation_pb.ProgressBuilder, error) {
		// TODO: Set additional_evaluating_keys_count if we have
		// too many keys to fit in a message.
		oldestEvaluatingKeys := make([]protorecord.Built[model_evaluation_pb.Progress_EvaluatingKeyView], 0, len(evaluatingKeys))
		for i, ks := range evaluatingKeys {
			key, err := ks.keyMessageFetcher.getAny(ctx, rc)
			if err != nil {
				return nil, err
			}

			evaluatingKey := (&model_evaluation_pb.Progress_EvaluatingKeyBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(patcher, rc.objectManager, key).Build()).
				SetFirstEvaluationStart(wellknown.NewTimestampBuilderFromTime(ks.firstEvaluationStart).Build()).
				SetCurrentEvaluationStart(wellknown.NewTimestampBuilderFromTime(ks.currentEvaluationStart).Build()).
				SetRestarts(ks.restarts)
			if progress := evaluatingKeysProgress[i]; progress != nil {
				evaluatingKey.SetProgress(progress)
			}
			oldestEvaluatingKeys = append(oldestEvaluatingKeys, evaluatingKey.Build())
		}
		return (&model_evaluation_pb.ProgressBuilder{}).
			SetOldestEvaluatingKeys(protorecord.BuildRepeatedMessage(oldestEvaluatingKeys...)).
			SetBlockedKeysCount(rc.blockedKeys.count).
			SetEvaluatableKeysCount(rc.evaluatableKeysCount).
			SetEvaluatedKeysCount(rc.evaluatedKeys.count).
			SetUploadingKeysCount(rc.uploadingKeys.count).
			SetCompletedKeysCount(rc.completedKeys.count).
			SetDelegatedKeysCount(delegatedKeysCount), nil
	})
}

func (rc *RecursiveComputer[TReference, TMetadata]) enqueueForEvaluation(ks *KeyState[TReference, TMetadata]) {
	if c := rc.fanOutCoordinator; c != nil {
		ks.queueSequenceNumber = c.nextQueueSequenceNumber
		c.nextQueueSequenceNumber++
	}
	rceq := ks.keyType.evaluationQueue
	if ks.valueState.isCacheLookup() {
		rceq = ks.keyType.cacheLookupQueue
	} else if ks.keyType.isPotentialFanOutCutPoint && !ks.evaluateCutPointLocally && rc.enqueueCutPointLocked(ks) {
		return
	}
	rceq.queuedKeys.pushLast(ks)
	rc.evaluatableKeysCount++
	rceq.queuedKeysWait.Broadcast()
	if rc.fanOutCoordinator != nil {
		// Cut points that were left for this builder to
		// evaluate may now need to wait.
		rc.maybeWakeUpDispatcherLocked(rceq)
	}
}

// EvaluationsSummarizer is the summarizer of B-trees of type
// Evaluations, whose parent nodes hold the reference of the first key
// contained in them.
var EvaluationsSummarizer = btree.FirstKeySummarizer[model_evaluation_pb.EvaluatedKeyView, model_evaluation_pb.EvaluationsSummaryView, []byte]{
	LeafKey:   model_evaluation_pb.EvaluatedKeyView.GetKeyReference,
	ParentKey: model_evaluation_pb.EvaluationsSummaryView.GetFirstKeyReference,
	BuildKey: func(firstKeyReference []byte) protorecord.Built[model_evaluation_pb.EvaluationsSummaryView] {
		return (&model_evaluation_pb.EvaluationsSummaryBuilder{}).SetFirstKeyReference(firstKeyReference).Build()
	},
}

// evaluationsNode is a node of a B-tree of type Evaluations that is
// under construction.
type evaluationsNode = btree.Node[model_evaluation_pb.EvaluatedKeyView, model_evaluation_pb.EvaluationsSummaryView, []byte]

// keysNode is a node of a B-tree of type Keys that is under
// construction.
type keysNode = btree.Node[model_core_pb.AnyView, wellknown.EmptyView, struct{}]

// getEvaluationsForSortedList creates a B-tree of evaluations for a
// list of keys, sorted by key reference.
//
// This function must be called without the RecursiveComputer's lock
// held. As value states are immutable, graphlets are computed without
// holding the lock. The lock is only acquired to obtain the value
// states of the keys, and to store new value states that were computed
// along the way.
func (rc *RecursiveComputer[TReference, TMetadata]) getEvaluationsForSortedList(ctx context.Context, sortedKeyStates []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[[]evaluationsNode, TMetadata], error) {
	evaluationsBuilder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_evaluation_pb.EvaluatedKeyView, model_evaluation_pb.EvaluationsSummaryView, []byte](EvaluationsSummarizer),
	)
	defer evaluationsBuilder.Discard()

	for _, ks := range sortedKeyStates {
		evaluations, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (evaluationsNode, error) {
			rc.lock.RLock()
			valueState := ks.valueState
			rc.lock.RUnlock()

			newValueState, graphlet, err := valueState.getGraphlet(ctx, rc, ks)

			// Computing the graphlet may have yielded a
			// value state that allows the graphlet to be
			// recomputed more efficiently. Only store it if
			// the value state has not been replaced in the
			// meantime (e.g., due to it being uploaded).
			// Instances of valueState are either pointers
			// or empty structs, meaning they are comparable.
			rc.lock.Lock()
			if ks.valueState == valueState {
				ks.valueState = newValueState
			}
			rc.lock.Unlock()
			if err != nil {
				return evaluationsNode{}, err
			}
			keyReference := ks.keyReference.GetRawReference()
			return btree.NewLeaf[model_evaluation_pb.EvaluatedKeyView, model_evaluation_pb.EvaluationsSummaryView](
				(&model_evaluation_pb.EvaluatedKeyBuilder{}).
					SetKeyReference(keyReference).
					SetGraphlet(model_core.Patch(rc.objectManager, graphlet).Merge(patcher)).
					Build(),
				keyReference,
			), nil
		})
		if err != nil {
			return model_core.PatchedMessage[[]evaluationsNode, TMetadata]{}, err
		}
		if err := evaluationsBuilder.PushChild(evaluations); err != nil {
			return model_core.PatchedMessage[[]evaluationsNode, TMetadata]{}, err
		}
	}

	return evaluationsBuilder.FinalizeList()
}

func (rc *RecursiveComputer[TReference, TMetadata]) getKeysForSortedList(ctx context.Context, sortedKeyStates []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[[]keysNode, TMetadata], error) {
	keysBuilder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_core_pb.AnyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.AnyView]{}),
	)
	defer keysBuilder.Discard()

	for _, ks := range sortedKeyStates {
		directDependency, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (keysNode, error) {
			key, err := ks.keyMessageFetcher.getAny(ctx, rc)
			if err != nil {
				return keysNode{}, err
			}
			return btree.NewLeaf[model_core_pb.AnyView, wellknown.EmptyView](
				model_core.EmbedTopLevelAny(patcher, rc.objectManager, key).Build(),
				struct{}{},
			), nil
		})
		if err != nil {
			return model_core.PatchedMessage[[]keysNode, TMetadata]{}, err
		}
		if err := keysBuilder.PushChild(directDependency); err != nil {
			return model_core.PatchedMessage[[]keysNode, TMetadata]{}, err
		}
	}

	return keysBuilder.FinalizeList()
}

// gatherTopLevelKeyStates recursively gathers all hoisted dependencies
// of a KeyState. This should be invoked when creating a top-level list
// of evaluation results, which can be returned to the client. This
// function must be called with the RecursiveComputer's lock held.
func gatherTopLevelKeyStates[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](out map[*KeyState[TReference, TMetadata]]struct{}, ks *KeyState[TReference, TMetadata]) {
	if _, ok := out[ks]; !ok {
		out[ks] = struct{}{}
		for _, ksDep := range ks.valueState.getHoistedDependencies() {
			gatherTopLevelKeyStates(out, ksDep)
		}
	}
}

// GetEvaluations returns a B-tree of evaluations, including graphlets
// for all provided KeyStates, including all of their transitive
// dependencies.
func (rc *RecursiveComputer[TReference, TMetadata]) GetEvaluations(ctx context.Context, keyStates []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[[]evaluationsNode, TMetadata], error) {
	rc.lock.RLock()
	topLevelKeyStates := map[*KeyState[TReference, TMetadata]]struct{}{}
	for _, ks := range keyStates {
		// Include requested keys even if their values are
		// constant, as the caller needs to be able to obtain
		// the values of all keys that it requested.
		if ks.valueState.isEvaluated() {
			gatherTopLevelKeyStates(topLevelKeyStates, ks)
		}
	}
	rc.lock.RUnlock()

	return rc.getEvaluationsForSortedList(ctx, sortedKeyStates(topLevelKeyStates))
}

// cacheLookupGranularity indicates whether a cache lookup is performed for
// the value of a key, or for the graphlet rooted at it.
type cacheLookupGranularity int

const (
	cacheLookupGranularityValue cacheLookupGranularity = iota
	cacheLookupGranularityGraphlet
)

// getCacheLookupTagKeyHash computes the tag key hash that is used to
// perform a cache lookup for a key. If no dependencies hash is
// provided, the tag key hash of the initial lookup is returned.
//
// The granularity denotes whether the graphlet of the key is looked
// up, or just its value (see storesGraphlets()). As the set of hoisted
// keys affects how graphlets are laid out, the tag key hashes of
// graphlets are derived from a separate GranularityTagKeyData message
// that also contains it.
func (rc *RecursiveComputer[TReference, TMetadata]) getCacheLookupTagKeyHash(ks *KeyState[TReference, TMetadata], granularity cacheLookupGranularity, dependenciesHash []byte) (model_tag.DecodableKeyHash, error) {
	var subsequentLookup *model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder
	if dependenciesHash != nil {
		subsequentLookup = (&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).SetDependenciesHash(dependenciesHash)
	}
	var granularityTagKeyReference object.LocalReference
	switch granularity {
	case cacheLookupGranularityValue:
		granularityTagKeyReference = rc.valueGranularityTagKeyReference
	case cacheLookupGranularityGraphlet:
		granularityTagKeyReference = rc.graphletGranularityTagKeyReference
	default:
		panic("unknown cache lookup granularity")
	}
	tagKeyData, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_evaluation_cache_pb.LookupTagKeyDataView] {
		tagKeyData := (&model_evaluation_cache_pb.LookupTagKeyDataBuilder{}).
			SetGranularityTagKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: granularityTagKeyReference,
			})).
			SetEvaluationKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: ks.keyReference,
			})).
			SetSubsequentLookup(subsequentLookup.Build())
		return tagKeyData.Build()
	}))
	return model_tag.NewDecodableKeyHash(tagKeyData, rc.lookupResultReader.GetDecodingParametersSizeBytes())
}

// storeLookupResult writes an object containing a LookupResult message
// to the object store and associates a tag with it. The reference of
// the resulting object is returned, making it possible to read the
// object's contents without resolving the tag.
func (rc *RecursiveComputer[TReference, TMetadata]) storeLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]) (TReference, error) {
	lookupResultReference, err := rc.captureLookupResult(ctx, tagKeyHash, lookupResult)
	if err != nil {
		return lookupResultReference, err
	}
	return lookupResultReference, rc.tagStore.UpdateTag(ctx, tagKeyHash.Value, lookupResultReference)
}

// storeHitLookupResult is identical to storeLookupResult(), except that
// it is used to store lookup results containing the graphlet or value
// of a key.
//
// If the key belongs to a function that is not pure, the tag is written
// such that storage keeps the value that was written first. As keys
// depending on it are keyed by its value, builds that obtain the value
// also obtain results that were derived from it. This would not be the
// case if every build that evaluates the key replaced the value.
func (rc *RecursiveComputer[TReference, TMetadata]) storeHitLookupResult(ctx context.Context, ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]) (TReference, error) {
	if !ks.impure {
		return rc.storeLookupResult(ctx, tagKeyHash, lookupResult)
	}
	lookupResultReference, err := rc.captureLookupResult(ctx, tagKeyHash, lookupResult)
	if err != nil {
		return lookupResultReference, err
	}
	rc.recordImpureResult(ks, tagKeyHash, lookupResultReference)
	return lookupResultReference, rc.tagStore.UpdateResultTag(
		ctx,
		tagKeyHash.Value,
		lookupResultReference,
		func(kept TReference, keptIsResult bool, err error) {
			rc.receiveImpureResult(ks, tagKeyHash, kept, keptIsResult, err)
		},
	)
}

// captureLookupResult writes an object containing a LookupResult message
// to the object store, so that it can be referenced by a tag.
func (rc *RecursiveComputer[TReference, TMetadata]) captureLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]) (TReference, error) {
	createdLookupResult, err := model_core.MarshalAndEncodeKeyed(
		lookupResult,
		rc.referenceFormat,
		rc.cacheKeyedEncoder,
		tagKeyHash.GetDecodingParameters(),
	)
	if err != nil {
		var badReference TReference
		return badReference, err
	}
	lookupResultMetadataEntry, err := createdLookupResult.Capture(ctx, rc.objectManager)
	if err != nil {
		var badReference TReference
		return badReference, err
	}
	return rc.objectManager.ReferenceObject(lookupResultMetadataEntry), nil
}

// readLookupResult resolves a tag and reads the LookupResult message
// that it references. If either the tag or the object does not exist,
// found is set to false.
func (rc *RecursiveComputer[TReference, TMetadata]) readLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, error) {
	var badLookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]
	var badReference model_core.Decodable[TReference]
	lookupResultReference, err := model_tag.ResolveDecodableTag(ctx, rc.tagStore, tagKeyHash)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return badLookupResult, badReference, false, nil
		}
		return badLookupResult, badReference, false, err
	}
	return rc.readLookupResultByReference(ctx, lookupResultReference)
}

// readLookupResultByReference reads a LookupResult message. If the
// object does not exist, found is set to false.
func (rc *RecursiveComputer[TReference, TMetadata]) readLookupResultByReference(ctx context.Context, lookupResultReference model_core.Decodable[TReference]) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, error) {
	var badLookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]
	var badReference model_core.Decodable[TReference]
	lookupResult, err := rc.lookupResultReader.ReadObject(ctx, lookupResultReference)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return badLookupResult, badReference, false, nil
		}
		return badLookupResult, badReference, false, err
	}
	return lookupResult, lookupResultReference, true, nil
}

// forEachCachedKey iterates over a list of keys that is stored in a
// cache entry, yielding the reference and message of each key. As lists
// of keys are always stored in sorted order without any duplicates,
// this function returns false if the list is empty, contains entries
// that are not leaves, or is not sorted.
func (rc *RecursiveComputer[TReference, TMetadata]) forEachCachedKey(
	ctx context.Context,
	keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference],
	yield func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]),
) (bool, error) {
	var previousKeyReference []byte
	var errIter error
	for key := range btree.AllLeaves(ctx, rc.keysReader, keys, &errIter) {
		keyMessage, err := model_core.FlattenAny(key)
		if err != nil {
			return false, nil
		}
		keyReference, err := model_core.ComputeTopLevelMessageReference(keyMessage, rc.referenceFormat)
		if err != nil {
			return false, nil
		}
		rawKeyReference := keyReference.GetRawReference()
		if bytes.Compare(previousKeyReference, rawKeyReference) >= 0 {
			return false, nil
		}
		previousKeyReference = rawKeyReference
		yield(keyReference, keyMessage)
	}
	if errIter != nil {
		return false, errIter
	}
	return previousKeyReference != nil, nil
}

// resolveCachedKeys converts a list of keys that is stored in a cache
// entry to a list of KeyStates, sorted by key reference. KeyStates are
// created for keys that have not been requested before, causing them
// to be evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveCachedKeys(ctx context.Context, keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference]) ([]*KeyState[TReference, TMetadata], bool, error) {
	// Validate the full list before creating any KeyStates, so
	// that malformed lists don't cause keys to be evaluated.
	type cachedKey struct {
		reference object.LocalReference
		message   model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	}
	var cachedKeys []cachedKey
	ok, err := rc.forEachCachedKey(ctx, keys, func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) {
		cachedKeys = append(cachedKeys, cachedKey{
			reference: keyReference,
			message:   key,
		})
	})
	if !ok || err != nil {
		return nil, false, err
	}

	keyStates := make([]*KeyState[TReference, TMetadata], 0, len(cachedKeys))
	for _, cachedKey := range cachedKeys {
		keyReference, key := cachedKey.reference, cachedKey.message
		// TODO: We should have one that reloads the message from storage.
		keyMessageFetcher := &staticMessageFetcher[TReference, TMetadata]{
			message: key,
		}
		rc.lock.Lock()
		ks, exists := rc.keys[keyReference]
		if exists && ks.keyMessageFetcher == nil {
			ks.keyMessageFetcher = keyMessageFetcher
		}
		rc.lock.Unlock()
		if !exists {
			// Key has not been requested before. Only
			// consult the base computer in this case.
			rc.lock.Lock()
			ks = rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher)
			rc.lock.Unlock()
		}
		keyStates = append(keyStates, ks)
	}
	return keyStates, true, nil
}

// getCachedKeyReferences returns the references of the keys contained
// in a list of keys that is stored in a cache entry. In contrast to
// resolveCachedKeys(), it does not create any KeyStates.
func (rc *RecursiveComputer[TReference, TMetadata]) getCachedKeyReferences(ctx context.Context, keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference]) (map[object.LocalReference]struct{}, bool, error) {
	keyReferences := map[object.LocalReference]struct{}{}
	ok, err := rc.forEachCachedKey(ctx, keys, func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) {
		keyReferences[keyReference] = struct{}{}
	})
	if !ok || err != nil {
		return nil, false, err
	}
	return keyReferences, true, nil
}

// buildEvaluation builds an evaluation containing the value of a key,
// and the keys of its direct variable dependencies. If the evaluation
// is large, the keys are spilled into a separate object.
func (rc *RecursiveComputer[TReference, TMetadata]) buildEvaluation(ctx context.Context, value model_core.TopLevelMessage[[]byte, TReference], directVariableDependencies []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[*model_evaluation_pb.EvaluationBuilder, TMetadata], error) {
	directVariableDependencyKeys, err := rc.getKeysForSortedList(ctx, directVariableDependencies)
	if err != nil {
		return model_core.PatchedMessage[*model_evaluation_pb.EvaluationBuilder, TMetadata]{}, err
	}

	// Attach the computed value, if any.
	evaluation := model_core.NewSimplePatchedMessage[TMetadata](&model_evaluation_pb.EvaluationBuilder{})
	evaluation.Message.SetValue(model_core.EmbedTopLevelOpaque(evaluation.Patcher, rc.objectManager, value).Build())

	return spill.Build(
		ctx,
		rc.spillOptions,
		evaluation,
		spill.NewListField(
			(*model_evaluation_pb.EvaluationBuilder).SetDirectVariableDependencyKeys,
			model_core.NewPatchedMessage(btree.BuildAll(directVariableDependencyKeys.Message), directVariableDependencyKeys.Patcher),
		),
	)
}

// buildGraphlet builds a graphlet containing the evaluation of a key,
// and optionally evaluations of its dependencies. If the graphlet
// does not fit within the configured size, some of its fields are
// spilled into a separate object.
func (rc *RecursiveComputer[TReference, TMetadata]) buildGraphlet(
	ctx context.Context,
	value model_core.TopLevelMessage[[]byte, TReference],
	directVariableDependencies []*KeyState[TReference, TMetadata],
	dependencyEvaluations model_core.PatchedMessage[[]evaluationsNode, TMetadata],
) (model_core.PatchedMessage[*model_evaluation_pb.GraphletBuilder, TMetadata], error) {
	evaluation, err := rc.buildEvaluation(ctx, value, directVariableDependencies)
	if err != nil {
		dependencyEvaluations.Discard()
		return model_core.PatchedMessage[*model_evaluation_pb.GraphletBuilder, TMetadata]{}, err
	}
	return spill.Build(
		ctx,
		rc.spillOptions,
		model_core.NewSimplePatchedMessage[TMetadata](&model_evaluation_pb.GraphletBuilder{}),
		spill.NewField((*model_evaluation_pb.GraphletBuilder).SetEvaluation, model_core.NewPatchedMessage(evaluation.Message.Build(), evaluation.Patcher)),
		spill.NewListField(
			(*model_evaluation_pb.GraphletBuilder).SetDependencyEvaluations,
			model_core.NewPatchedMessage(btree.BuildAll(dependencyEvaluations.Message), dependencyEvaluations.Patcher),
		),
	)
}

type recursivelyComputingEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Constant fields.
	computer *RecursiveComputer[TReference, TMetadata]
	context  context.Context
	keyState *KeyState[TReference, TMetadata]

	err                        error
	missingDependencies        map[*KeyState[TReference, TMetadata]]struct{}
	directVariableDependencies map[*KeyState[TReference, TMetadata]]struct{}
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) setError(err error) {
	if e.err == nil {
		e.err = err
	}
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getMissingDependenciesOrError() ([]*KeyState[TReference, TMetadata], error) {
	if e.err != nil {
		return nil, e.err
	}
	if len(e.missingDependencies) != 0 {
		return slices.Collect(maps.Keys(e.missingDependencies)), nil
	}
	panic("no missing dependencies observed, and no error value is present")
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[TMetadata]) (TMetadata, error) {
	return e.computer.objectManager.CaptureCreatedObject(ctx, createdObject)
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) CaptureExistingObject(reference TReference) TMetadata {
	return e.computer.objectManager.CaptureExistingObject(reference)
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) ReferenceObject(capturedObject model_core.MetadataEntry[TMetadata]) TReference {
	return e.computer.objectManager.ReferenceObject(capturedObject)
}

// getValueState returns the key state and value state of a key on which
// the current key depends. The type URL of the key is returned as well.
func (e *recursivelyComputingEnvironment[TReference, TMetadata]) ReportProgress(progress protorecord.PayloadBuilder) {
	var data []byte
	if progress != nil {
		// Progress messages are small, as they are intended
		// to be displayed.
		data = util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](progress)))
	}
	rc := e.computer
	rc.lock.Lock()
	e.keyState.progress = data
	rc.lock.Unlock()
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getValueState(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata]) (*KeyState[TReference, TMetadata], valueState[TReference, TMetadata], string) {
	rc := e.computer
	key := model_core.Unpatch(rc.objectManager, patchedKey)
	keyReference, err := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
	if err != nil {
		panic(err)
	}
	keyMessageFetcher := &staticMessageFetcher[TReference, TMetadata]{
		message: key,
	}

	rc.lock.Lock()
	defer rc.lock.Unlock()

	ks := rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher)
	if !ks.valueState.isEvaluated() {
		e.missingDependencies[ks] = struct{}{}
		return nil, nil, ""
	}
	if err := ks.valueState.getError(); err != nil {
		// In case of failures we always assume that the
		// dependency is variable. This is done to ensure that
		// the evaluation results always contain all keys
		// leading up to the failure.
		e.directVariableDependencies[ks] = struct{}{}
		e.setError(NestedError[TReference, TMetadata]{
			KeyState: ks,
			Err:      err,
		})
		return nil, nil, ""
	}
	if ks.valueState.isVariableDependency() {
		e.directVariableDependencies[ks] = struct{}{}
	}
	return ks, ks.valueState, key.Message.GetType().String()
}

// setDependencyError reports that a value derived from the value of a
// dependency could not be obtained (e.g., because the value could not
// be unmarshaled, or because no object could be computed from it). The
// failure is reported in the same way as a failure to compute the
// dependency's value, so that the evaluation results contain the key
// that caused the failure.
func (e *recursivelyComputingEnvironment[TReference, TMetadata]) setDependencyError(ks *KeyState[TReference, TMetadata], err error) {
	e.computer.lock.Lock()
	e.directVariableDependencies[ks] = struct{}{}
	e.computer.lock.Unlock()
	e.setError(NestedError[TReference, TMetadata]{
		KeyState: ks,
		Err:      err,
	})
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) GetValue(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], valueUnmarshaler model_core.Unmarshaler[any]) model_core.TopLevelMessage[any, TReference] {
	ks, vs, _ := e.getValueState(patchedKey)
	if vs == nil {
		return model_core.TopLevelMessage[any, TReference]{}
	}
	marshaledValue, err := vs.getValue(e.context, e.computer)
	if err != nil {
		e.setError(err)
		return model_core.TopLevelMessage[any, TReference]{}
	}
	value, err := valueUnmarshaler.Unmarshal(marshaledValue.Message, marshaledValue.OutgoingReferences.GetDegree())
	if err != nil {
		e.setDependencyError(ks, err)
		return model_core.TopLevelMessage[any, TReference]{}
	}
	return model_core.NewTopLevelMessage(value, marshaledValue.OutgoingReferences)
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) GetObject(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata]) (any, bool) {
	ks, vs, keyTypeName := e.getValueState(patchedKey)
	if vs == nil {
		return nil, false
	}
	if object := ks.object.Load(); object != nil {
		return *object, true
	}

	value, err := vs.getValue(e.context, e.computer)
	if err != nil {
		e.setError(err)
		return nil, false
	}
	object, err := e.computer.base.ComputeObject(keyTypeName, value)
	if err != nil {
		e.setDependencyError(ks, err)
		return nil, false
	}

	// Multiple evaluations may perform the conversion concurrently.
	// Ensure that they all end up using the same instance.
	if !ks.object.CompareAndSwap(nil, &object) {
		object = *ks.object.Load()
	}
	return object, true
}

// getGraphletLayout determines which dependencies of a key are stored
// above or below it. As this requires access to the value states of the
// dependencies, it acquires the RecursiveComputer's lock.
//
// Dependencies are hoisted if they are overridden, or if they are part
// of the set of hoisted keys that was provided by the client (see
// HoistedKeys). This allows clients to provide keys that are suitable
// for looking up graphlets. Whether other dependencies are hoisted or
// nested depends on the heights of their graphlets. Ones that are nested
// are replaced by their own hoisted dependencies. If the graphlet of
// the key is not stored, all dependencies are hoisted. This causes the
// graphlet to have height zero, regardless of whether its value is
// computed or obtained from the cache.
//
// Results don't change once all dependencies have been evaluated. This
// function may thus be called once more when constructing the graphlet,
// so that the nested dependencies don't need to be tracked in the value
// state.
func (rc *RecursiveComputer[TReference, TMetadata]) getGraphletLayout(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata]) GraphletLayout[*KeyState[TReference, TMetadata]] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return NewGraphletLayout(ks, directVariableDependencies, &GraphletLayoutParameters[*KeyState[TReference, TMetadata]]{
		MustHoist: func(ksDep *KeyState[TReference, TMetadata]) bool {
			return ks.impure || ksDep.valueState.isOverridden() || ksDep.hoisted
		},
		GetHoistedDependencies: func(ksDep *KeyState[TReference, TMetadata]) []*KeyState[TReference, TMetadata] {
			return ksDep.valueState.getHoistedDependencies()
		},
		GetHeight: func(ksDep *KeyState[TReference, TMetadata]) uint32 {
			return ksDep.valueState.getGraphletHeight()
		},
	})
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getVariableDependenciesComputedValueState(ks *KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) *variableDependenciesComputedValueState[TReference, TMetadata] {
	return e.computer.newVariableDependenciesComputedValueState(ks, sortedKeyStates(e.directVariableDependencies), value)
}

// newVariableDependenciesComputedValueState creates the value state of
// a key whose value has been obtained, and has a non-empty set of
// direct variable dependencies. The list of direct variable
// dependencies must be sorted by key reference.
func (rc *RecursiveComputer[TReference, TMetadata]) newVariableDependenciesComputedValueState(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) *variableDependenciesComputedValueState[TReference, TMetadata] {
	if len(directVariableDependencies) == 0 {
		panic("key does not have any direct variable dependencies")
	}
	layout := rc.getGraphletLayout(ks, directVariableDependencies)
	hoistedVariableDependencies := sortedKeyStates(layout.Hoisted)
	if len(hoistedVariableDependencies) == 0 {
		panic("key does not have any hoisted variable dependencies")
	}

	return &variableDependenciesComputedValueState[TReference, TMetadata]{
		variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
			dependenciesHashRecordReference: rc.computeDependenciesHashRecordReference(ks.keyReference, value),
			graphletHeight:                  layout.Height,
		},
		computedValueState: computedValueState[TReference, TMetadata]{
			value: value,
		},
		directVariableDependencies:  directVariableDependencies,
		hoistedVariableDependencies: hoistedVariableDependencies,
	}
}

type keyStateList[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	head  KeyState[TReference, TMetadata]
	count uint64
}

func (ksl *keyStateList[TReference, TMetadata]) init() {
	ksl.head.previousKey = &ksl.head
	ksl.head.nextKey = &ksl.head
	ksl.count = 0
}

// all iterates over all elements in the list. The list may not be altered
// while iterating.
func (ksl *keyStateList[TReference, TMetadata]) all() iter.Seq[*KeyState[TReference, TMetadata]] {
	return func(yield func(*KeyState[TReference, TMetadata]) bool) {
		for ks := ksl.head.nextKey; ks != &ksl.head; ks = ks.nextKey {
			if !yield(ks) {
				return
			}
		}
	}
}

func (ksl *keyStateList[TReference, TMetadata]) empty() bool {
	return ksl.head.nextKey == &ksl.head
}

func (ksl *keyStateList[TReference, TMetadata]) popFirst() *KeyState[TReference, TMetadata] {
	ks := ksl.head.nextKey
	ksl.remove(ks)
	return ks
}

func (ksl *keyStateList[TReference, TMetadata]) pushLast(ks *KeyState[TReference, TMetadata]) {
	if ks.previousKey != nil || ks.nextKey != nil {
		panic("element is already in a list")
	}

	ks.previousKey = ksl.head.previousKey
	ks.nextKey = &ksl.head
	ks.previousKey.nextKey = ks
	ks.nextKey.previousKey = ks
	ksl.count++
}

func (ksl *keyStateList[TReference, TMetadata]) remove(ks *KeyState[TReference, TMetadata]) {
	if ksl.count == 0 {
		panic("invalid list element count")
	}

	ks.previousKey.nextKey = ks.nextKey
	ks.nextKey.previousKey = ks.previousKey
	ks.previousKey = nil
	ks.nextKey = nil
	ksl.count--
}

// messageFetcher is called into to reobtain the Protobuf message
// associated with an evaluation key or value.
//
// In cases where builds experience high cache hit rates, there's no
// need to keep the actual evaluation keys and values in memory, as
// their references (hashes) are sufficient for performing cache
// lookups. However, if keys need to be evaluated or graphlets are
// generated, the full keys need to be known. In those cases
// messageFetcher is invoked.
type messageFetcher[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getAny(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], error)
}

type staticMessageFetcher[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	message model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
}

func (kf *staticMessageFetcher[TReference, TMetadata]) getAny(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], error) {
	return kf.message, nil
}

// KeyState contains all of the evaluation state of RecursiveComputer
// for a given key. If evaluation has not yet finished, it stores the
// list of keys that are currently blocked on it (i.e., its reverse
// dependencies). When evaluated, it stores the value associated with
// the key or any error that occurred computing it.
type KeyState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Constant fields.
	keyReference object.LocalReference
	// Properties of the key's type. This is not set for keys that
	// are overridden.
	keyType *keyTypeProperties[TReference, TMetadata]
	// Whether keys depending on this key hoist it, as opposed to
	// nesting it into their graphlets. This is the case if the
	// key is overridden, if it is part of the set of hoisted keys,
	// if no such set was provided, or if the key belongs to a
	// function that is not pure.
	hoisted bool
	// Whether the key belongs to a function that is not pure, meaning
	// that evaluating it repeatedly may yield different values. This
	// is not set for keys that are overridden, as those are not
	// evaluated.
	impure bool
	// Whether the key should be evaluated by this builder, even if
	// it is a potential cut point.
	evaluateCutPointLocally bool
	// If this key was offered to other builders at any point, the
	// state that is needed to track that.
	delegation *cutPointDelegation[TReference, TMetadata]
	// If cut points may be evaluated by other builders, the
	// position at which the key was queued. This allows this
	// builder to evaluate keys in the same order, regardless of
	// whether they are potential cut points.
	queueSequenceNumber uint64
	// Keys that are overridden are created without a message
	// fetcher. It is set with the RecursiveComputer's lock held
	// when the key is first requested as a dependency, which is
	// before any code that reads it can obtain the KeyState.
	keyMessageFetcher messageFetcher[TReference, TMetadata]

	// Pointers to siblings in the keyStateList.
	previousKey *KeyState[TReference, TMetadata]
	nextKey     *KeyState[TReference, TMetadata]

	// The number of keys on which this key depends that have not
	// been computed yet. Keys may not be queued if this field is
	// non-zero.
	blockedCount uint32
	// The number of times evaluation of the key was restarted.
	restarts uint32

	// If this key has not been evaluated, this field contains the
	// list of other keys whose execution currently is blocked on
	// the value of this key.
	blocking []*KeyState[TReference, TMetadata]

	evaluatedWait chan struct{}
	valueState    valueState[TReference, TMetadata]

	// The object derived from the value, if requested. It is
	// stored here instead of in valueState, as the value state is
	// replaced when values are marshaled and uploaded.
	object atomic.Pointer[any]

	firstEvaluationStart   time.Time
	currentEvaluationStart time.Time

	// The progress that the evaluation function reported most
	// recently while evaluating the key. This field is cleared when
	// the evaluation function returns.
	progress []byte
}

func sortedKeyStates[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](keyStates map[*KeyState[TReference, TMetadata]]struct{}) []*KeyState[TReference, TMetadata] {
	return slices.SortedFunc(
		maps.Keys(keyStates),
		func(a, b *KeyState[TReference, TMetadata]) int {
			return bytes.Compare(a.keyReference.GetRawReference(), b.keyReference.GetRawReference())
		},
	)
}

// computeDependenciesHash computes a hash of the keys and values of a
// list of dependencies that is sorted by key reference. As the
// references of DependenciesHashRecord messages already incorporate
// both the key and value of each dependency, it suffices to hash those.
// All references have the same length, as they use the same reference
// format.
//
// When looking up graphlets, the height of each dependency's graphlet
// is hashed as well. The layout of a graphlet depends on the heights of
// its dependencies, which are not captured by their values. Without
// it, a graphlet that was laid out using different heights could be
// returned, causing identical results to be stored differently
// depending on the contents of the cache.
//
// This function must be called with the RecursiveComputer's lock held,
// and may only be called against dependencies that have been evaluated
// successfully and are variable.
func computeDependenciesHash[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](dependencies []*KeyState[TReference, TMetadata], granularity cacheLookupGranularity) [sha256.Size]byte {
	hasher := sha256.New()
	for _, ksDep := range dependencies {
		hasher.Write(ksDep.valueState.getDependenciesHashRecordReference().GetRawReference())
		if granularity == cacheLookupGranularityGraphlet {
			hasher.Write(binary.LittleEndian.AppendUint32(nil, ksDep.valueState.getGraphletHeight()))
		}
	}
	return [sha256.Size]byte(hasher.Sum(nil))
}

// mergeSortedKeyStates merges two lists of KeyStates that are sorted
// by key reference, yielding a single sorted list. If the lists have
// any KeyStates in common, false is returned.
func mergeSortedKeyStates[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](a, b []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], bool) {
	merged := make([]*KeyState[TReference, TMetadata], 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		switch cmp := bytes.Compare(a[0].keyReference.GetRawReference(), b[0].keyReference.GetRawReference()); {
		case cmp < 0:
			merged = append(merged, a[0])
			a = a[1:]
		case cmp > 0:
			merged = append(merged, b[0])
			b = b[1:]
		default:
			return nil, false
		}
	}
	merged = append(merged, a...)
	return append(merged, b...), true
}

func (ks *KeyState[TReference, TMetadata]) isBlockedCyclic(blockedOn map[*KeyState[TReference, TMetadata]][]*KeyState[TReference, TMetadata], cyclic map[*KeyState[TReference, TMetadata]]bool) bool {
	if v, ok := cyclic[ks]; ok {
		return v
	}

	cyclic[ks] = true
	for _, ksBlocker := range blockedOn[ks] {
		if ksBlocker.isBlockedCyclic(blockedOn, cyclic) {
			return true
		}
	}
	cyclic[ks] = false
	return false
}

// valueState contains state regarding the value that's associated with
// a key.
//
// Instances of valueState are expected to be immutable. This permits
// operations to be performed against them without having any locks
// held. This is why many of the methods return a new instance of
// valueState, which RecursiveComputer should use later on.
type valueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// Attempt to evaluate the key, and capture the value that
	// evaluation yields. When evaluation completes,
	// missingDependencies is empty. When missingDependencies is
	// non-empty, evaluation is re-attempted when the value of the
	// dependency has become available.
	evaluate(
		ctx context.Context,
		rc *RecursiveComputer[TReference, TMetadata],
		ks *KeyState[TReference, TMetadata],
	) (
		newValueState valueState[TReference, TMetadata],
		missingDependencies []*KeyState[TReference, TMetadata],
	)

	// Attempt to upload the resulting value to the cache, so that
	// subsequent builds can skip computation.
	upload(
		ctx context.Context,
		rc *RecursiveComputer[TReference, TMetadata],
		ks *KeyState[TReference, TMetadata],
	) (valueState[TReference, TMetadata], error)

	// During the next evaluation, do not attempt to perform any
	// cache lookups. This is invoked when potential cyclic
	// dependencies are detected. If the valueState already had
	// cache lookups disabled, or already finished performing cache
	// lookups, this method should return nil.
	disableCacheLookup() valueState[TReference, TMetadata]

	// Report that the evaluation of a dependency on which the
	// current key is blocked has failed. This can be used to
	// propagate evaluation failures more quickly.
	//
	// If the current key was still performing a cache lookup, this
	// method has the same effect as disableCacheLookup().
	gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata]

	// Returns true if the key has been evaluated.
	isEvaluated() bool
	// Returns true if the value of the key was provided through
	// OverrideKeyState(), meaning that it is an input of the build
	// that has no dependencies of its own.
	isOverridden() bool
	// isCacheLookup returns true if the value of the key is being
	// looked up in the cache, meaning that it should be processed
	// by the cache lookup queue.
	isCacheLookup() bool

	// Get the value belonging to this key. This method is
	// only called against keys that have been evaluated.
	getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error)
	// Only return the error that occurred evaluating this key. This
	// method is identical to calling getValue(), except that
	// it returns no value.
	getError() error

	// Get a graphlet containing the computed value, the list of
	// dependencies that were accessed.
	getGraphlet(
		ctx context.Context,
		rc *RecursiveComputer[TReference, TMetadata],
		ks *KeyState[TReference, TMetadata],
	) (
		newValueState valueState[TReference, TMetadata],
		graphlet model_core.Message[model_evaluation_pb.GraphletView, TReference],
		err error,
	)

	// Return the set of dependencies that are referenced by the
	// graphlet returned by getGraphlet(), but for which an
	// evaluation is not contained within. These dependencies need
	// to be placed in a graphlet at a higher level.
	getHoistedDependencies() []*KeyState[TReference, TMetadata]

	// Get a reference of a DependenciesHashRecord message
	// containing the key and value. This reference is necessary
	// when performing cache lookups for keys that depend on this
	// one.
	getDependenciesHashRecordReference() object.LocalReference
	// Get the number of levels of graphlets contained in the one
	// returned by getGraphlet(), including the graphlet itself. This
	// is used to prevent graphlets of keys that depend on this one
	// from becoming too tall. This method may only be called if
	// isVariableDependency() returns true.
	getGraphletHeight() uint32

	// Returns true if the value state is an
	// injectedValueState, or transitively depends on at
	// least one injectedValueState.
	//
	// If this method returns false, it means that the evaluated
	// value is constant for the current set of injected keys, and
	// it therefore does not make sense to track this key as a true
	// dependency.
	//
	// This method may only be called if evaluation has finished
	// successfully.
	isVariableDependency() bool
}

type unevaluatedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct{}

func (unevaluatedValueState[TReference, TMetadata]) isCacheLookup() bool {
	return false
}

func (unevaluatedValueState[TReference, TMetadata]) isEvaluated() bool {
	return false
}

func (unevaluatedValueState[TReference, TMetadata]) isOverridden() bool {
	return false
}

func (unevaluatedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) getError() error {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not finished evaluating")
}

type computingValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	previousDirectVariableDependencies []*KeyState[TReference, TMetadata]
}

func (computingValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return nil
}

func (vs *computingValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		err:                        err,
		directVariableDependencies: vs.previousDirectVariableDependencies,
	}
}

func (computingValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

type evaluatedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct{}

func (evaluatedValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	panic("key already evaluated")
}

func (evaluatedValueState[TReference, TMetadata]) isCacheLookup() bool {
	return false
}

func (evaluatedValueState[TReference, TMetadata]) isEvaluated() bool {
	return true
}

func (evaluatedValueState[TReference, TMetadata]) isOverridden() bool {
	return false
}

func (evaluatedValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	panic("key already evaluated")
}

func (evaluatedValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	panic("key already evaluated")
}

type earlyFailedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]

	err error
}

func (vs *earlyFailedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *earlyFailedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	return model_core.TopLevelMessage[[]byte, TReference]{}, vs.err
}

func (vs *earlyFailedValueState[TReference, TMetadata]) getError() error {
	return vs.err
}

func (earlyFailedValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("key has not evaluated successfully")
}

func (earlyFailedValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	panic("key has not evaluated successfully")
}

func (earlyFailedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not evaluated successfully")
}

func (vs *earlyFailedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (earlyFailedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

type evaluationFailedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]

	err                        error
	directVariableDependencies []*KeyState[TReference, TMetadata]
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	return model_core.TopLevelMessage[[]byte, TReference]{}, vs.err
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) getError() error {
	return vs.err
}

func (evaluationFailedValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("key has not evaluated successfully")
}

func (evaluationFailedValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	panic("key has not evaluated successfully")
}

func (evaluationFailedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not evaluated successfully")
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	patchedGraphlet, err := rc.buildGraphlet(
		ctx,
		model_core.TopLevelMessage[[]byte, TReference]{},
		vs.directVariableDependencies,
		model_core.PatchedMessage[[]evaluationsNode, TMetadata]{},
	)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return vs, model_core.Unpatch(rc.objectManager, model_core.BuildPatched(patchedGraphlet)).Decay(), nil
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	// Given that errors are never stored in the cache, there is no
	// point in giving these nodes nested dependencies. Hoist
	// everything.
	return vs.directVariableDependencies
}

type noDependenciesValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
}

// getHoistedDependencies returns the dependencies that need to be
// placed next to the graphlet of a key whose value is constant. As
// such keys don't have any variable dependencies, it returns nothing.
// Graphlets of such keys are only created if they are requested, so
// that the caller can obtain their values.
func (noDependenciesValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (noDependenciesValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("key cannot be used as a dependency, as its value is not variable")
}

func (noDependenciesValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	panic("key cannot be used as a dependency, as its value is not variable")
}

func (noDependenciesValueState[TReference, TMetadata]) isVariableDependency() bool {
	return false
}

type variableDependencyValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	dependenciesHashRecordReference object.LocalReference
	graphletHeight                  uint32
}

func (vs *variableDependencyValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	return vs.dependenciesHashRecordReference
}

func (vs *variableDependencyValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	return vs.graphletHeight
}

func (variableDependencyValueState[TReference, TMetadata]) isVariableDependency() bool {
	return true
}

type variableDependenciesComputedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]
	computedValueState[TReference, TMetadata]

	directVariableDependencies  []*KeyState[TReference, TMetadata]
	hoistedVariableDependencies []*KeyState[TReference, TMetadata]

	// If set, the value was obtained from a cache entry having the
	// same set of direct variable dependencies. This means that
	// there is no need to upload it to the cache once more.
	valueIsCached bool
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) buildGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) (variableDependenciesMarshaledValueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// Attach evaluations of direct and transitive dependencies that
	// did not get hoisted to the parent.
	layout := rc.getGraphletLayout(ks, vs.directVariableDependencies)
	nestedVariableDependencies := sortedKeyStates(layout.Nested)

	dependencyEvaluations, err := rc.getEvaluationsForSortedList(ctx, nestedVariableDependencies)
	if err != nil {
		return variableDependenciesMarshaledValueState[TReference, TMetadata]{}, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}

	patchedGraphlet, err := rc.buildGraphlet(ctx, value, vs.directVariableDependencies, dependencyEvaluations)
	if err != nil {
		return variableDependenciesMarshaledValueState[TReference, TMetadata]{}, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}

	graphlet := model_core.Unpatch(rc.objectManager, model_core.BuildPatched(patchedGraphlet)).Decay()
	return variableDependenciesMarshaledValueState[TReference, TMetadata]{
		variableDependencyValueState: vs.variableDependencyValueState,
		graphlet:                     graphlet,
		hoistedVariableDependencies:  vs.hoistedVariableDependencies,
		directVariableDependencies:   vs.directVariableDependencies,
		valueIsCached:                vs.valueIsCached,
	}, graphlet, nil
}

type variableDependenciesMarshaledValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	graphlet                    model_core.Message[model_evaluation_pb.GraphletView, TReference]
	hoistedVariableDependencies []*KeyState[TReference, TMetadata]
	directVariableDependencies  []*KeyState[TReference, TMetadata]
	valueIsCached               bool
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

type initialValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]
}

func (initialValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	if !rc.storesGraphlets(ks) {
		return rc.startCacheLookup(ctx, ks, cacheLookupGranularityValue)
	}
	// Start off by attempting to obtain a cache hit on the
	// graphlet. If that fails, we fall back to obtaining a cache
	// hit on the value.
	return rc.startCacheLookup(ctx, ks, cacheLookupGranularityGraphlet)
}

// startCacheLookup performs the initial cache lookup of a key at a
// given granularity. This either yields the dependencies that need to
// be evaluated to perform a subsequent lookup, or the value of the key
// if it does not have any dependencies.
func (rc *RecursiveComputer[TReference, TMetadata]) startCacheLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], granularity cacheLookupGranularity) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, granularity, nil)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: err,
		}, nil
	}
	rootLookupResult, rootLookupResultReference, found, err := rc.readLookupResult(ctx, rootTagKeyHash)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: err,
		}, nil
	}
	if !found {
		return rc.fallBackCacheLookup(ctx, ks, granularity)
	}

	switch rootLookupResult.Message.WhichResult() {
	case model_evaluation_cache_pb.LookupResult_Initial_case:
		variableDependencyKeys, err := spill.GetList(
			ctx,
			rc.lookupResultInitialReader,
			model_core.Nested(rootLookupResult, rootLookupResult.Message.GetInitial()),
			model_evaluation_cache_pb.LookupResult_InitialView.GetVariableDependencyKeys,
		)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: err,
			}, nil
		}
		dependencies, ok, err := rc.resolveCachedKeys(ctx, variableDependencyKeys)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: err,
			}, nil
		}
		if !ok {
			// Malformed list of dependencies.
			return rc.fallBackCacheLookup(ctx, ks, granularity)
		}
		return (&lookingUpValueState[TReference, TMetadata]{
			granularity:  granularity,
			dependencies: dependencies,
		}).evaluate(ctx, rc, ks)
	case model_evaluation_cache_pb.LookupResult_HitValue_case:
		if granularity != cacheLookupGranularityValue {
			return rc.fallBackCacheLookup(ctx, ks, granularity)
		}
		if ks.impure {
			// Values of such keys may not be constant.
			return rc.fallBackCacheLookup(ctx, ks, granularity)
		}
		// It turns out the current key does not have any
		// dependencies. This means that the initial lookup
		// returned a value immediately.
		return &noDependenciesUploadedValueState[TReference, TMetadata]{
			hitValueLookupResultReference: rootLookupResultReference,
		}, nil
	default:
		// Malformed cache entry.
		return rc.fallBackCacheLookup(ctx, ks, granularity)
	}
}

// fallBackCacheLookup is called when a cache lookup at a given
// granularity yields a miss. If the graphlet was being looked up, a
// lookup of the value is attempted. Otherwise, the key is evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) fallBackCacheLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], granularity cacheLookupGranularity) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	if granularity == cacheLookupGranularityGraphlet {
		return rc.startCacheLookup(ctx, ks, cacheLookupGranularityValue)
	}
	return &computingValueState[TReference, TMetadata]{}, nil
}

func (initialValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (initialValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (initialValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	panic("key has never been attempted to be evaluated, meaning that it cannot have any dependencies")
}

func (vs initialValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (initialValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// lookingUpValueState is the value state of a key for which a
// cache lookup is in progress. The initial lookup result has been
// obtained, and it is now attempting to traverse the chain of
// subsequent lookup results belonging to either the graphlet or the
// value of the key.
//
// The lookup proceeds by waiting for all dependencies to be evaluated,
// computing a hash of their keys and values, and resolving the tag
// corresponding to that hash. This either yields a hit, or returns a
// set of additional dependencies whose values need to be incorporated
// into the hash.
type lookingUpValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// Whether a hit on the graphlet or value is being looked up.
	granularity cacheLookupGranularity

	// Dependencies gathered for the current granularity up to this
	// point, sorted by key reference.
	dependencies []*KeyState[TReference, TMetadata]
}

func (vs *lookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	dependencies := vs.dependencies
	for {
		// Wait for all dependencies gathered up to this point
		// to be evaluated, and compute the hash of their keys
		// and values. If any of the dependencies failed or
		// turns out to be constant, the cache entry is not
		// applicable.
		var unevaluatedDependencies []*KeyState[TReference, TMetadata]
		usable := true
		var dependenciesHash [sha256.Size]byte
		rc.lock.RLock()
		for _, ksDep := range dependencies {
			if vsDep := ksDep.valueState; !vsDep.isEvaluated() {
				unevaluatedDependencies = append(unevaluatedDependencies, ksDep)
			} else if vsDep.getError() != nil || !vsDep.isVariableDependency() {
				usable = false
				break
			}
		}
		if usable && len(unevaluatedDependencies) == 0 {
			dependenciesHash = computeDependenciesHash(dependencies, vs.granularity)
		}
		rc.lock.RUnlock()
		if !usable {
			return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
		}
		if len(unevaluatedDependencies) > 0 {
			return &lookingUpValueState[TReference, TMetadata]{
				granularity:  vs.granularity,
				dependencies: dependencies,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, vs.granularity, dependenciesHash[:])
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: err,
			}, nil
		}
		readLookupResult := rc.readLookupResult
		if ks.impure {
			readLookupResult = rc.readRetainedLookupResult
		}
		lookupResult, lookupResultReference, found, err := readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: err,
			}, nil
		}
		if !found {
			return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
		}

		switch lookupResult.Message.WhichResult() {
		case model_evaluation_cache_pb.LookupResult_HitGraphlet_case:
			if vs.granularity != cacheLookupGranularityGraphlet {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			hitGraphlet := model_core.Nested(lookupResult, lookupResult.Message.GetHitGraphlet())
			evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(hitGraphlet, hitGraphlet.Message.GetGraphlet()))
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			return &variableDependenciesUploadedValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
					dependenciesHashRecordReference: rc.computeDependenciesHashRecordReference(ks.keyReference, value),
					graphletHeight:                  hitGraphlet.Message.GetHeight(),
				},
				hitGraphletLookupResultReference: lookupResultReference,
				hoistedVariableDependencies:      dependencies,
			}, nil
		case model_evaluation_cache_pb.LookupResult_HitValue_case:
			if vs.granularity != cacheLookupGranularityValue {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			if ks.impure {
				rc.recordImpureResult(ks, tagKeyHash, lookupResultReference.Value)
			}

			if !rc.storesGraphlets(ks) {
				// All dependencies are hoisted, meaning
				// that the graphlet only consists of
				// the evaluation of the key. It can be
				// reconstructed from the cached value
				// whenever it is needed.
				return &variableDependenciesValueUploadedValueState[TReference, TMetadata]{
					variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
						dependenciesHashRecordReference: rc.computeDependenciesHashRecordReference(ks.keyReference, value),
						graphletHeight:                  0,
					},
					hitValueLookupResultReference: lookupResultReference,
					directVariableDependencies:    dependencies,
				}, nil
			}

			// We only obtained the value of the key, not its
			// graphlet. As we know the full set of direct
			// dependencies, the graphlet can be constructed
			// locally. There is no need to upload the value
			// to the cache once more.
			newValueState := rc.newVariableDependenciesComputedValueState(ks, dependencies, value)
			newValueState.valueIsCached = true
			return newValueState, nil
		case model_evaluation_cache_pb.LookupResult_MissingDependencies_case:
			// The dependencies gathered up to this point
			// are insufficient to obtain a hit. Extend the
			// set of dependencies and perform another lookup.
			additionalDependencies, ok, err := rc.resolveCachedKeys(ctx, model_core.Nested(lookupResult, lookupResult.Message.GetMissingDependencies().GetElements()))
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			if !ok {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			dependencies, ok = mergeSortedKeyStates(dependencies, additionalDependencies)
			if !ok {
				// Additional dependencies overlap with
				// the ones gathered previously.
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
		default:
			// Malformed cache entry.
			return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
		}
	}
}

func (lookingUpValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (lookingUpValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (lookingUpValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		err: err,
	}
}

func (vs *lookingUpValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (lookingUpValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (vs *computingValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	key, err := ks.keyMessageFetcher.getAny(ctx, rc)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: err,
		}, nil
	}

	e := rc.newEnvironment(ctx, ks)
	value, err := rc.base.ComputeValue(ctx, key, e)
	if err != nil {
		if errors.Is(err, ErrMissingDependency) {
			missingDependencies, err := e.getMissingDependenciesOrError()
			if err != nil {
				return &evaluationFailedValueState[TReference, TMetadata]{
					err:                        err,
					directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
				}, nil
			}
			vs.previousDirectVariableDependencies = sortedKeyStates(e.directVariableDependencies)
			return vs, missingDependencies
		}
		return &evaluationFailedValueState[TReference, TMetadata]{
			err:                        err,
			directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
		}, nil
	}
	if e.err != nil || len(e.missingDependencies) != 0 {
		// Functions must return ErrMissingDependency if any of
		// the dependencies they requested are missing or
		// failed. If we permitted this, the set of dependencies
		// of the key would be too large, or even
		// non-deterministic. It would also cause keys that
		// evaluated successfully to depend on ones that failed.
		panic("evaluation function returned a value, even though one or more of its dependencies were missing or failed")
	}
	marshaledValue := model_core.UnpatchPayload(rc.objectManager, value)
	if len(e.directVariableDependencies) == 0 {
		if ks.impure {
			// Keys whose values are constant are not
			// tracked as dependencies. Results of keys
			// depending on this one would be stored without
			// their tag keys depending on its value, even
			// though other builds may obtain a different
			// one.
			return &evaluationFailedValueState[TReference, TMetadata]{
				err: status.Error(codes.Internal, "Key belongs to a function that is not pure, but does not depend on any keys for which overrides are present"),
			}, nil
		}
		return &noDependenciesComputedValueState[TReference, TMetadata]{
			computedValueState: computedValueState[TReference, TMetadata]{
				value: marshaledValue,
			},
		}, nil
	}
	return e.getVariableDependenciesComputedValueState(ks, marshaledValue), nil
}

func (vs *computingValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// In principle it would be possible to return a graphlet that
	// contains information on the dependencies gathered up to this
	// point. However, this would lead to non-deterministic results.
	// Return an empty evaluation instead.
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

type computedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	value model_core.TopLevelMessage[[]byte, TReference]
}

func (vs *computedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	return vs.value, nil
}

func (computedValueState[TReference, TMetadata]) getError() error {
	return nil
}

type noDependenciesComputedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	noDependenciesValueState[TReference, TMetadata]
	computedValueState[TReference, TMetadata]
}

func (vs *noDependenciesComputedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newValueOnlyGraphlet(vs.value), nil
}

func (vs *noDependenciesComputedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, cacheLookupGranularityValue, nil)
	if err != nil {
		return vs, err
	}

	rootLookupResultReference, err := rc.storeLookupResult(
		ctx,
		rootTagKeyHash,
		model_core.MustBuildPatchedMessage(
			func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).
					SetHitValue(model_core.EmbedTopLevelOpaque(patcher, rc.objectManager, vs.value).Build())
			},
		),
	)
	if err != nil {
		return vs, err
	}

	// Future accesses to this key can reload the value that's part
	// of the LookupResult. This prevents the need for keeping the
	// value in memory.
	return &noDependenciesUploadedValueState[TReference, TMetadata]{
		hitValueLookupResultReference: model_core.CopyDecodable(rootTagKeyHash, rootLookupResultReference),
	}, nil
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	if !rc.storesGraphlets(ks) {
		// All dependencies are hoisted, meaning that only the
		// value needs to be uploaded.
		hitValueLookupResultReference, err := rc.uploadLookupResults(
			ctx,
			ks,
			cacheLookupGranularityValue,
			vs.directVariableDependencies,
			func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
				return model_core.MustBuildPatchedMessage(
					func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
						return (&model_evaluation_cache_pb.LookupResultBuilder{}).
							SetHitValue(model_core.EmbedTopLevelOpaque(patcher, rc.objectManager, vs.value).Build())
					},
				), nil
			},
		)
		if err != nil {
			return vs, err
		}
		return &variableDependenciesValueUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState:  vs.variableDependencyValueState,
			hitValueLookupResultReference: hitValueLookupResultReference,
			directVariableDependencies:    vs.directVariableDependencies,
		}, nil
	}

	// Uploading the graphlet requires us to have the value in
	// graphlet form anyway. Compute the graphlet and then call
	// variableDependenciesMarshaledValueState.upload().
	marshaledValueState, _, err := vs.getGraphlet(ctx, rc, ks)
	if err != nil {
		return marshaledValueState, err
	}
	return marshaledValueState.upload(ctx, rc, ks)
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	marshaledValueState, graphlet, err := vs.buildGraphlet(
		ctx,
		rc,
		ks,
		vs.value,
	)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return &marshaledValueState, graphlet, nil
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	return vs.dependenciesHashRecordReference
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	buildHitValue := func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
		evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, vs.graphlet)
		if err != nil {
			return model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]{}, err
		}
		return model_core.MustBuildPatchedMessage(
			func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).
					SetHitValue(model_core.Patch(rc.objectManager, model_core.Nested(evaluation, evaluation.Message.GetValue())).Merge(patcher))
			},
		), nil
	}
	if !rc.storesGraphlets(ks) {
		// All dependencies are hoisted, meaning that only the
		// value needs to be uploaded.
		hitValueLookupResultReference, err := rc.uploadLookupResults(ctx, ks, cacheLookupGranularityValue, vs.directVariableDependencies, buildHitValue)
		if err != nil {
			return vs, err
		}
		return &variableDependenciesValueUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState:  vs.variableDependencyValueState,
			hitValueLookupResultReference: hitValueLookupResultReference,
			directVariableDependencies:    vs.directVariableDependencies,
		}, nil
	}

	// Upload the graphlet and the value separately. As lookups of
	// values don't depend on the set of hoisted keys, the value
	// remains usable if the client provides a different set. There
	// is no need to upload the value if it was obtained from the
	// cache in the first place.
	group, groupCtx := errgroup.WithContext(ctx)
	var hitGraphletLookupResultReference model_core.Decodable[TReference]
	group.Go(func() error {
		var err error
		hitGraphletLookupResultReference, err = rc.uploadLookupResults(
			groupCtx,
			ks,
			cacheLookupGranularityGraphlet,
			vs.hoistedVariableDependencies,
			func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
				return model_core.MustBuildPatchedMessage(
					func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
						return (&model_evaluation_cache_pb.LookupResultBuilder{}).
							SetHitGraphlet(
								(&model_evaluation_cache_pb.LookupResult_HitGraphletBuilder{}).
									SetGraphlet(model_core.Patch(rc.objectManager, vs.graphlet).Merge(patcher)).
									SetHeight(vs.graphletHeight).
									Build(),
							)
					},
				), nil
			},
		)
		return err
	})
	if !vs.valueIsCached {
		group.Go(func() error {
			_, err := rc.uploadLookupResults(groupCtx, ks, cacheLookupGranularityValue, vs.directVariableDependencies, buildHitValue)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return vs, err
	}

	// Subsequent attempts to access the graphlet may use the copy
	// that has been written to storage.
	return &variableDependenciesUploadedValueState[TReference, TMetadata]{
		variableDependencyValueState:     vs.variableDependencyValueState,
		hitGraphletLookupResultReference: hitGraphletLookupResultReference,
		hoistedVariableDependencies:      vs.hoistedVariableDependencies,
	}, nil
}

// lookupResultBuilder is invoked to construct the LookupResult message
// that needs to be stored at the end of a chain of lookup results,
// containing the graphlet or value of a key.
type lookupResultBuilder[TMetadata model_core.ReferenceMetadata] func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error)

// uploadLookupResults stores lookup results for a key having a
// non-empty set of variable dependencies, so that subsequent builds
// may obtain cache hits on the key's graphlet or value.
//
// As the set of dependencies of a key may vary between evaluations,
// existing lookup results are merged with the ones that are being
// stored. The initial lookup result is reduced to the dependencies
// that are shared by all evaluations, and subsequent lookup results
// returning missing dependencies are used to discriminate between
// evaluations. The reference of the lookup result containing the hit
// is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadLookupResults(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	granularity cacheLookupGranularity,
	variableDependencies []*KeyState[TReference, TMetadata],
	buildHit lookupResultBuilder[TMetadata],
) (model_core.Decodable[TReference], error) {
	var badReference model_core.Decodable[TReference]
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, granularity, nil)
	if err != nil {
		return badReference, err
	}
	rootLookupResult, _, found, err := rc.readLookupResult(ctx, rootTagKeyHash)
	if err != nil {
		return badReference, err
	}

	// If an initial lookup result already exists, reduce its set
	// of dependencies to the ones shared with the current
	// evaluation. If the existing lookup result contains
	// indirection that has been present for too long, discard it
	// and start from scratch. This ensures that the amount of
	// indirection does not continue to grow over time.
	initialDependencies := variableDependencies
	containsIndirectionSince := model_core.NewSimplePatchedMessage[TMetadata](protorecord.Built[wellknown.TimestampView]{})
	rootNeedsUpdate := true
	if found {
		if initial := model_core.Nested(rootLookupResult, rootLookupResult.Message.GetInitial()); initial.Message.IsSet() {
			since := initial.Message.GetContainsIndirectionSince()
			if sinceTime, valid := since.Time(); !since.IsSet() || (valid && rc.clock.Now().Sub(sinceTime) < rc.cacheLookupResultIndirectionMaximumAge) {
				variableDependencyKeys, err := spill.GetList(ctx, rc.lookupResultInitialReader, initial, model_evaluation_cache_pb.LookupResult_InitialView.GetVariableDependencyKeys)
				if err != nil {
					return badReference, err
				}
				initialDependencies, rootNeedsUpdate, err = rc.intersectCachedKeys(
					ctx,
					variableDependencyKeys,
					variableDependencies,
				)
				if err != nil {
					return badReference, err
				}
				containsIndirectionSince = model_core.Patch(rc.objectManager, model_core.Nested(initial, since))
			}
		}
	}

	// Store the chain of subsequent lookup results.
	hitLookupResultReference, containsIndirection, err := rc.uploadLookupResultChain(
		ctx,
		ks,
		granularity,
		initialDependencies,
		variableDependencies,
		buildHit,
	)
	if err != nil {
		return badReference, err
	}

	if containsIndirection && !containsIndirectionSince.Message.IsSet() {
		containsIndirectionSince = model_core.NewSimplePatchedMessage[TMetadata](wellknown.NewTimestampBuilderFromTime(rc.clock.Now()).Build())
		rootNeedsUpdate = true
	}
	if rootNeedsUpdate {
		if err := rc.storeInitialLookupResult(
			ctx,
			rootTagKeyHash,
			initialDependencies,
			containsIndirectionSince,
		); err != nil {
			return badReference, err
		}
	}
	return hitLookupResultReference, nil
}

// intersectCachedKeys computes the intersection of a list of keys that
// is stored in an existing cache entry with a list of dependencies of
// the current evaluation. If the intersection is empty or the existing
// list is malformed, the list of dependencies of the current
// evaluation is returned. The returned boolean indicates whether the
// resulting list differs from the existing one.
func (rc *RecursiveComputer[TReference, TMetadata]) intersectCachedKeys(ctx context.Context, existingKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference], dependencies []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], bool, error) {
	existingKeyReferences, ok, err := rc.getCachedKeyReferences(ctx, existingKeys)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return dependencies, true, nil
	}
	intersection := filterKeyStatesByReference(dependencies, existingKeyReferences)
	if len(intersection) == 0 {
		return dependencies, true, nil
	}
	return intersection, len(intersection) != len(existingKeyReferences), nil
}

// filterKeyStatesByReference returns the KeyStates whose key
// references are contained in a set, preserving their order.
func filterKeyStatesByReference[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](keyStates []*KeyState[TReference, TMetadata], keyReferences map[object.LocalReference]struct{}) []*KeyState[TReference, TMetadata] {
	var filtered []*KeyState[TReference, TMetadata]
	for _, ks := range keyStates {
		if _, ok := keyReferences[ks.keyReference]; ok {
			filtered = append(filtered, ks)
		}
	}
	return filtered
}

// uploadLookupResultChain stores the chain of subsequent lookup results
// at a single granularity (i.e., graphlet or value). Starting with the
// initial set of dependencies, it traverses existing lookup results
// returning missing dependencies for as long as these are consistent
// with the current evaluation. Lookup results are added or reduced
// where needed. At the end of the chain, a lookup result containing
// the hit is stored.
//
// For keys of functions that are not pure, storage keeps the hit that
// was written first (see storeHitLookupResult()). All other lookup
// results replace existing ones, regardless of their kind. This means
// that lookup results returning missing dependencies replace hits, but
// not the other way around. This only happens if evaluations of a key
// have different sets of dependencies, even though the values of the
// dependencies they have in common are identical.
//
// TODO: Let storage distinguish both kinds, so that the hit remains
// available to evaluations that don't have the missing dependencies.
//
// Both initialDependencies and allDependencies must be sorted by key
// reference, and initialDependencies must be a subset of
// allDependencies. The reference of the lookup result containing the
// hit is returned, and whether the chain contains any indirection.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadLookupResultChain(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	granularity cacheLookupGranularity,
	initialDependencies []*KeyState[TReference, TMetadata],
	allDependencies []*KeyState[TReference, TMetadata],
	buildHit lookupResultBuilder[TMetadata],
) (model_core.Decodable[TReference], bool, error) {
	var badReference model_core.Decodable[TReference]
	gatheredDependencies := make(map[*KeyState[TReference, TMetadata]]struct{}, len(allDependencies))
	for _, ksDep := range initialDependencies {
		gatheredDependencies[ksDep] = struct{}{}
	}

	containsIndirection := false
	for {
		// Hash the dependencies gathered up to this point.
		// Obtain them from allDependencies to ensure they are
		// processed in sorted order.
		sortedGatheredDependencies := make([]*KeyState[TReference, TMetadata], 0, len(gatheredDependencies))
		for _, ksDep := range allDependencies {
			if _, ok := gatheredDependencies[ksDep]; ok {
				sortedGatheredDependencies = append(sortedGatheredDependencies, ksDep)
			}
		}
		rc.lock.RLock()
		dependenciesHash := computeDependenciesHash(sortedGatheredDependencies, granularity)
		rc.lock.RUnlock()
		tagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, granularity, dependenciesHash[:])
		if err != nil {
			return badReference, false, err
		}

		if len(gatheredDependencies) == len(allDependencies) {
			// All dependencies have been gathered. Store
			// the hit, overwriting any existing entry unless
			// the key belongs to a function that is not pure.
			lookupResult, err := buildHit()
			if err != nil {
				return badReference, false, err
			}
			lookupResultReference, err := rc.storeHitLookupResult(ctx, ks, tagKeyHash, lookupResult)
			if err != nil {
				return badReference, false, err
			}
			return model_core.CopyDecodable(tagKeyHash, lookupResultReference), containsIndirection, nil
		}

		remainingDependencies := make([]*KeyState[TReference, TMetadata], 0, len(allDependencies)-len(gatheredDependencies))
		for _, ksDep := range allDependencies {
			if _, ok := gatheredDependencies[ksDep]; !ok {
				remainingDependencies = append(remainingDependencies, ksDep)
			}
		}

		// If an existing lookup result returns missing
		// dependencies that overlap with the remaining
		// dependencies of the current evaluation, reduce it to
		// the overlapping ones. If there is no overlap or the
		// lookup result is of a different kind, overwrite it.
		additionalDependencies, needsUpdate := remainingDependencies, true
		existingLookupResult, _, found, err := rc.readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return badReference, false, err
		}
		if found {
			if missingDependencies := existingLookupResult.Message.GetMissingDependencies(); missingDependencies.IsSet() {
				existingKeyReferences, ok, err := rc.getCachedKeyReferences(
					ctx,
					model_core.Nested(existingLookupResult, missingDependencies.GetElements()),
				)
				if err != nil {
					return badReference, false, err
				}
				if ok {
					if intersection := filterKeyStatesByReference(remainingDependencies, existingKeyReferences); len(intersection) > 0 {
						additionalDependencies = intersection
						needsUpdate = len(intersection) != len(existingKeyReferences)
					}
				}
			}
		}
		if needsUpdate {
			if err := rc.storeMissingDependenciesLookupResult(ctx, tagKeyHash, additionalDependencies); err != nil {
				return badReference, false, err
			}
		}

		containsIndirection = true
		for _, ksDep := range additionalDependencies {
			gatheredDependencies[ksDep] = struct{}{}
		}
	}
}

// storeInitialLookupResult stores a LookupResult message containing
// the expected set of dependencies of a key's graphlet or value.
func (rc *RecursiveComputer[TReference, TMetadata]) storeInitialLookupResult(
	ctx context.Context,
	tagKeyHash model_tag.DecodableKeyHash,
	variableDependencies []*KeyState[TReference, TMetadata],
	containsIndirectionSince model_core.PatchedMessage[protorecord.Built[wellknown.TimestampView], TMetadata],
) error {
	variableDependencyKeys, err := rc.getKeysForSortedList(ctx, variableDependencies)
	if err != nil {
		return err
	}
	lookupResultInitial, err := spill.Build(
		ctx,
		rc.spillOptions,
		model_core.NewPatchedMessage(
			(&model_evaluation_cache_pb.LookupResult_InitialBuilder{}).
				SetContainsIndirectionSince(containsIndirectionSince.Message),
			containsIndirectionSince.Patcher,
		),
		spill.NewListField(
			(*model_evaluation_cache_pb.LookupResult_InitialBuilder).SetVariableDependencyKeys,
			model_core.NewPatchedMessage(btree.BuildAll(variableDependencyKeys.Message), variableDependencyKeys.Patcher),
		),
	)
	if err != nil {
		return err
	}

	_, err = rc.storeLookupResult(
		ctx,
		tagKeyHash,
		model_core.NewPatchedMessage(
			(&model_evaluation_cache_pb.LookupResultBuilder{}).SetInitial(lookupResultInitial.Message.Build()),
			lookupResultInitial.Patcher,
		),
	)
	return err
}

// storeMissingDependenciesLookupResult stores a LookupResult message
// indicating that a subsequent lookup needs to be performed, taking
// the values of additional dependencies into account.
//
// As the list of keys is the only field of the LookupResult, it does
// not need to be spilled. The root of the B-tree is either smaller than
// the minimum object size, or consists of a single node.
func (rc *RecursiveComputer[TReference, TMetadata]) storeMissingDependenciesLookupResult(
	ctx context.Context,
	tagKeyHash model_tag.DecodableKeyHash,
	additionalVariableDependencies []*KeyState[TReference, TMetadata],
) error {
	keys, err := rc.getKeysForSortedList(ctx, additionalVariableDependencies)
	if err != nil {
		return err
	}
	_, err = rc.storeLookupResult(
		ctx,
		tagKeyHash,
		model_core.NewPatchedMessage(
			(&model_evaluation_cache_pb.LookupResultBuilder{}).
				SetMissingDependencies(
					(&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
						SetElements(btree.BuildAll(keys.Message)).
						Build(),
				),
			keys.Patcher,
		),
	)
	return err
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, vs.graphlet, nil
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, vs.graphlet)
	if err != nil {
		return model_core.TopLevelMessage[[]byte, TReference]{}, err
	}
	return model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
}

func (variableDependenciesMarshaledValueState[TReference, TMetadata]) getError() error {
	return nil
}

type noDependenciesUploadedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	noDependenciesValueState[TReference, TMetadata]

	hitValueLookupResultReference model_core.Decodable[TReference]
}

func (vs *noDependenciesUploadedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *noDependenciesUploadedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	rootLookupResult, err := rc.lookupResultReader.ReadObject(ctx, vs.hitValueLookupResultReference)
	if err != nil {
		return model_core.TopLevelMessage[[]byte, TReference]{}, err
	}
	return model_core.FlattenOpaque(model_core.Nested(rootLookupResult, rootLookupResult.Message.GetHitValue()))
}

func (noDependenciesUploadedValueState[TReference, TMetadata]) getError() error {
	return nil
}

func (vs *noDependenciesUploadedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	value, err := vs.getValue(ctx, rc)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return vs, newValueOnlyGraphlet(value), nil
}

type variableDependenciesUploadedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	hitGraphletLookupResultReference model_core.Decodable[TReference]
	hoistedVariableDependencies      []*KeyState[TReference, TMetadata]
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	hitGraphletLookupResult, err := rc.lookupResultReader.ReadObject(ctx, vs.hitGraphletLookupResultReference)
	if err != nil {
		return model_core.TopLevelMessage[[]byte, TReference]{}, err
	}
	evaluation, err := GraphletGetEvaluation(
		ctx,
		rc.graphletReader,
		model_core.Nested(
			hitGraphletLookupResult,
			hitGraphletLookupResult.Message.GetHitGraphlet().GetGraphlet(),
		),
	)
	if err != nil {
		return model_core.TopLevelMessage[[]byte, TReference]{}, err
	}
	return model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
}

func (variableDependenciesUploadedValueState[TReference, TMetadata]) getError() error {
	return nil
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	hitGraphletLookupResult, err := rc.lookupResultReader.ReadObject(ctx, vs.hitGraphletLookupResultReference)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return vs, model_core.Nested(
		hitGraphletLookupResult,
		hitGraphletLookupResult.Message.GetHitGraphlet().GetGraphlet(),
	), nil
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

// variableDependenciesValueUploadedValueState is the value state of a
// key having a non-empty set of variable dependencies, whose value is
// stored in the cache. It is only used if the graphlet of the key is not
// stored (see storesGraphlets()). As all dependencies are hoisted in
// that case, the graphlet only consists of the evaluation of the key.
// This allows it to be reconstructed from the cached value, which
// prevents the need for keeping it in memory.
type variableDependenciesValueUploadedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	hitValueLookupResultReference model_core.Decodable[TReference]
	directVariableDependencies    []*KeyState[TReference, TMetadata]
}

func (vs *variableDependenciesValueUploadedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *variableDependenciesValueUploadedValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	hitValueLookupResult, err := rc.lookupResultReader.ReadObject(ctx, vs.hitValueLookupResultReference)
	if err != nil {
		return model_core.TopLevelMessage[[]byte, TReference]{}, err
	}
	return model_core.FlattenOpaque(model_core.Nested(hitValueLookupResult, hitValueLookupResult.Message.GetHitValue()))
}

func (variableDependenciesValueUploadedValueState[TReference, TMetadata]) getError() error {
	return nil
}

func (vs *variableDependenciesValueUploadedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	value, err := vs.getValue(ctx, rc)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	patchedGraphlet, err := rc.buildGraphlet(
		ctx,
		value,
		vs.directVariableDependencies,
		model_core.PatchedMessage[[]evaluationsNode, TMetadata]{},
	)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return vs, model_core.Unpatch(rc.objectManager, model_core.BuildPatched(patchedGraphlet)).Decay(), nil
}

func (vs *variableDependenciesValueUploadedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.directVariableDependencies
}

type overriddenValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	value model_core.TopLevelMessage[[]byte, TReference]
}

func (overriddenValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	panic("key already uploaded")
}

func (vs *overriddenValueState[TReference, TMetadata]) getValue(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata]) (model_core.TopLevelMessage[[]byte, TReference], error) {
	return vs.value, nil
}

func (overriddenValueState[TReference, TMetadata]) getError() error {
	return nil
}

func (overriddenValueState[TReference, TMetadata]) isOverridden() bool {
	return true
}

func (vs *overriddenValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newValueOnlyGraphlet(vs.value), nil
}

// newValueOnlyGraphlet creates a graphlet for a key that does not have
// any variable dependencies, meaning that the graphlet only consists
// of the key's value.
func newValueOnlyGraphlet[TReference any](value model_core.TopLevelMessage[[]byte, TReference]) model_core.Message[model_evaluation_pb.GraphletView, TReference] {
	// TODO: Should this also use spill.Build()?
	wrappedValue := model_core.WrapTopLevelOpaque(value).Decay()
	return model_core.Nested(wrappedValue, graphletView(
		(&model_evaluation_pb.GraphletBuilder{}).
			SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
				SetInline((&model_evaluation_pb.EvaluationBuilder{}).
					SetValue(wrappedValue.Message.Build()).Build()).
				Build()),
	))
}

// newEmptyEvaluationGraphlet creates a graphlet for a key that has no
// value, and whose dependencies are not known (e.g., because reading
// from the cache failed). As graphlets must contain an evaluation, an
// empty one is stored.
func newEmptyEvaluationGraphlet[TReference any]() model_core.Message[model_evaluation_pb.GraphletView, TReference] {
	return model_core.NewSimpleMessage[TReference](graphletView(
		(&model_evaluation_pb.GraphletBuilder{}).
			SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
				SetInline((&model_evaluation_pb.EvaluationBuilder{}).Build()).
				Build()),
	))
}

// graphletView wraps the bytes emitted by the graphlet builder.
func graphletView(builder *model_evaluation_pb.GraphletBuilder) model_evaluation_pb.GraphletView {
	return protorecord.ToView(builder.Build())
}

func (overriddenValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// NestedError is used to wrap errors that occurred while evaluating a
// dependency of a given key. The key of the dependency is included,
// meaning that repeated unwrapping can be used to obtain a stack trace.
type NestedError[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	KeyState *KeyState[TReference, TMetadata]
	Err      error
}

func (e NestedError[TReference, TMetadata]) Error() string {
	return e.Err.Error()
}

type (
	// BoundStoreForTesting is used to generate mocks that are used
	// by RecursiveComputer's unit tests.
	BoundStoreForTesting = model_tag.BoundStore[object.LocalReference]
	// KeysReaderForTesting is used to generate mocks that
	// are used by RecursiveComputer's unit tests.
	KeysReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]]
	// LookupResultReaderForTesting is used to generate mocks that
	// are used by RecursiveComputer's unit tests.
	LookupResultReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResultView]
	// LookupResultInitialReaderForTesting is used to generate mocks
	// that are used by RecursiveComputer's unit tests.
	LookupResultInitialReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView]
	// ObjectManagerForTesting is used to generate mocks that are
	// used by RecursiveComputer's unit tests.
	ObjectManagerForTesting = model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata]
	// GraphletReaderForTesting is used to generate mocks that are
	// used by RecursiveComputer's unit tests.
	GraphletReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, model_evaluation_pb.GraphletView]
)
