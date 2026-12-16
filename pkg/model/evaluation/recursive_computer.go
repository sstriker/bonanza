package evaluation

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"bonanza.build/pkg/ds"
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
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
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
}

// NewRecursiveComputerEvaluationQueue creates a new
// RecursiveComputerEvaluationQueue that does not have any queues keys.
func NewRecursiveComputerEvaluationQueue[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata]() *RecursiveComputerEvaluationQueue[TReference, TMetadata] {
	var rceq RecursiveComputerEvaluationQueue[TReference, TMetadata]
	rceq.queuedKeys.init()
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
	base                      Computer[TReference, TMetadata]
	evaluationQueuePicker     RecursiveComputerEvaluationQueuePicker[TReference, TMetadata]
	referenceFormat           object.ReferenceFormat
	objectManager             model_core.ObjectManager[TReference, TMetadata]
	tagStore                  model_tag.BoundStore[TReference]
	actionTagKeyReference     object.LocalReference
	graphletReader            model_parser.MessageObjectReader[TReference, model_evaluation_pb.GraphletView]
	lookupResultReader        model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResultView]
	lookupResultInitialReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_InitialView]
	keysReader                model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]]
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder
	lookupResultWriter        model_core.KeyedMessageObjectWriter[TMetadata, model_evaluation_cache_pb.LookupResultView]
	clock                     clock.Clock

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
	maximumHoistedDependenciesCount        int
	// PROTOTYPE: the global frontier set, if any (frontier.go).
	frontier *Frontier
	// PROTOTYPE: state pertaining to the frontier's RepoCut, if
	// any (repo_cut.go).
	repoCut repoCutState
	// Key types that are never stored in the evaluation cache
	// (never_cached.go).
	neverCached *NeverCachedKeyTypes

	// The mode in which tags containing the graphlets and values of
	// keys are written to the cache.
	cacheResultTagMode model_tag.ResultTagMode

	// The maximum number of keys that may be invalidated due to
	// cache entries of other builds being preferred, as a ratio of
	// the number of keys that were created by the build.
	maximumRestartedKeysRatio float64
	// Whether failures of keys requested through
	// Environment.GetValueTolerantly() and errors reported through
	// Environment.TolerateError() may be tolerated.
	keepGoing bool

	lock sync.RWMutex

	// Map of all keys that have been requested.
	keys map[object.LocalReference]*KeyState[TReference, TMetadata]

	// Keys which are currently blocked on one or more other keys.
	blockedKeys keyStateList[TReference, TMetadata]

	// Keys that are currently being evaluated, which is at most
	// equal to the number of goroutines calling
	// ProcessNextEvaluatableKey().
	evaluatingKeys keyStateList[TReference, TMetadata]

	// Total number of keys for which evaluation should be attempted.
	evaluatableKeysCount uint64

	// The number of keys that have been uploaded, but whose tags
	// have not been written yet, as they consumed the values of
	// keys that are not settled yet. Their tags are written by
	// whichever goroutine settles the last of these keys.
	heldKeysCount atomic.Int64
	// The number of graphlets of keys that have been settled, for
	// which the cache has not answered yet. Uploading only
	// completes once they are answered, so that the executor
	// waits for them as well.
	pendingGraphletsCount atomic.Int64
	heldKeysLock          sync.Mutex
	heldKeysWait          bonanza_sync.ConditionVariable

	evaluatedKeys       keyStateList[TReference, TMetadata]
	shouldStopUploading bool
	evaluatedKeysWait   bonanza_sync.ConditionVariable
	uploadingKeys       keyStateList[TReference, TMetadata]
	completedKeys       keyStateList[TReference, TMetadata]
	// PROTOTYPE: broadcast when a key completes uploading, or is
	// invalidated, so that deep entries of parents can be written
	// once the deep entries of the units below them are known.
	completedKeysWait bonanza_sync.ConditionVariable

	// PROTOTYPE: if set, keys are queued for evaluation last in,
	// first out, so that keys whose evaluation started are
	// finished before new keys are admitted (fanout-design.md §2.2).
	depthFirstAdmission bool

	// PROTOTYPE: keys for which overrides are present. These form
	// the cut of deep entries for the empty stop set.
	overriddenKeys map[*KeyState[TReference, TMetadata]]struct{}
	// PROTOTYPE: the number of deep entries of units that deep
	// entries written by this RecursiveComputer do not refer to, as
	// they are too tall, and the largest height of a deep entry
	// written (fanout-design-review.md, D6).
	uncoveredDeepEntryReferences uint64
	maximumDeepEntryHeight       int

	// PROTOTYPE: decides which units of fan-out are evaluated by
	// other builders (fanout-design.md §4). Units that are
	// evaluated elsewhere are placed in waitingKeys. If no key can
	// make progress while keys are waiting, the RecursiveComputer
	// is stalled, and stalledWait is closed.
	fanOutRouter FanOutRouter
	waitingKeys  keyStateList[TReference, TMetadata]
	stalled      bool
	stalledWait  chan struct{}

	// The number of keys that were invalidated, because another
	// build stored a different value for a key that they consumed.
	restartedKeysCount uint64

	// If set, evaluation cannot complete, because values stored by
	// other builds keep changing. This error is returned by
	// WaitForSettled().
	abortErr error
	aborted  atomic.Bool

	// Keys for which another build stored a different value first.
	cacheConflicts []CacheConflict[TReference, TMetadata]

	// If set, used to determine whether values of keys record a
	// success or a failure. Successes are preferred over failures
	// stored by other builds.
	valueClassifier ValueClassifier[TReference]

	// Keys for which both a success and a failure were observed.
	flakes []Flake[TReference, TMetadata]
}

// ValueClass indicates whether the value of a key records a success or
// a failure (e.g., an action that exited with a non-zero exit code).
type ValueClass uint8

const (
	// ValueClassUnknown indicates that the value is neither a
	// success nor a failure.
	ValueClassUnknown ValueClass = iota
	// ValueClassSuccess indicates that the value records a success.
	ValueClassSuccess
	// ValueClassFailure indicates that the value records a
	// failure. Failures may not be reproducible, meaning that they
	// are replaced by successes stored in the cache.
	ValueClassFailure
)

// ValueClassifier determines whether the value of a key of a given type
// records a success or a failure.
type ValueClassifier[TReference any] func(keyTypeName string, value model_core.TopLevelMessage[[]byte, TReference]) (ValueClass, error)

// Flake describes a key for which both a success and a failure were
// observed, as this build and another build computed different values.
type Flake[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	KeyState *KeyState[TReference, TMetadata]
	// If set, a failure was stored in the cache first, and this
	// build replaced it with a success. If not set, a success was
	// stored first, and this build adopted it instead of its
	// failure.
	FailureThenSuccess bool
}

// SetValueClassifier sets the function that is used to determine
// whether values of keys record a success or a failure. Cache entries
// containing failures are replaced by successes. Builds that computed
// a failure adopt any success that is stored in the cache.
func (rc *RecursiveComputer[TReference, TMetadata]) SetValueClassifier(valueClassifier ValueClassifier[TReference]) {
	rc.valueClassifier = valueClassifier
}

// classifyValue determines whether the value of a key records a
// success or a failure.
func (rc *RecursiveComputer[TReference, TMetadata]) classifyValue(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], value model_core.TopLevelMessage[[]byte, TReference]) ValueClass {
	if rc.valueClassifier == nil {
		return ValueClassUnknown
	}
	valueClass, err := rc.valueClassifier(key.Message.GetType().String(), value)
	if err != nil {
		return ValueClassUnknown
	}
	return valueClass
}

// classifyLookupResultValue determines whether the value contained in
// a cache entry of a key records a success or a failure. The name of
// the key's type is returned as well.
func (rc *RecursiveComputer[TReference, TMetadata]) classifyLookupResultValue(ctx context.Context, ks *KeyState[TReference, TMetadata], lookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]) (ValueClass, string) {
	key, err := ks.keyMessageFetcher.getAny(ctx, rc)
	if err != nil {
		return ValueClassUnknown, ""
	}
	keyTypeName := key.Message.GetType().String()
	var value model_core.TopLevelMessage[[]byte, TReference]
	switch lookupResult.Message.WhichResult() {
	case model_evaluation_cache_pb.LookupResult_HitValue_case:
		value, err = model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
	case model_evaluation_cache_pb.LookupResult_HitGraphlet_case:
		var evaluation model_core.Message[model_evaluation_pb.EvaluationView, TReference]
		evaluation, err = GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(lookupResult, lookupResult.Message.GetHitGraphlet()))
		if err == nil {
			value, err = model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		}
	default:
		return ValueClassUnknown, keyTypeName
	}
	if err != nil {
		return ValueClassUnknown, keyTypeName
	}
	return rc.classifyValue(key, value), keyTypeName
}

// recordFlake records that both a success and a failure were observed
// for a key.
func (rc *RecursiveComputer[TReference, TMetadata]) recordFlake(ks *KeyState[TReference, TMetadata], keyTypeName string, failureThenSuccess bool, own, kept TReference) {
	direction, failure, success := "success_then_failure", own, kept
	if failureThenSuccess {
		direction, failure, success = "failure_then_success", kept, own
	}
	evaluationFlakesTotal.WithLabelValues(direction, keyTypeName).Inc()
	log.Printf(
		"Flake: direction=%s key_type=%s key=%s failure_result=%s success_result=%s",
		direction,
		keyTypeName,
		ks.keyReference,
		hex.EncodeToString(failure.GetRawReference()),
		hex.EncodeToString(success.GetRawReference()),
	)
	rc.lock.Lock()
	rc.flakes = append(rc.flakes, Flake[TReference, TMetadata]{
		KeyState:           ks,
		FailureThenSuccess: failureThenSuccess,
	})
	rc.lock.Unlock()
}

// GetFlakes returns the keys for which both a success and a failure
// were observed.
func (rc *RecursiveComputer[TReference, TMetadata]) GetFlakes() []Flake[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return slices.Clone(rc.flakes)
}

// CacheConflict describes a key for which another build stored a
// different value in the cache first, which the build adopted.
type CacheConflict[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	KeyState *KeyState[TReference, TMetadata]
	// Whether the value of the key was computed from the values of
	// other keys, as opposed to being a constant or obtained from
	// a source outside the build.
	HasVariableDependencies bool
}

// depthFirstAdmission is the default value of
// RecursiveComputer.depthFirstAdmission. PROTOTYPE: setting
// BONANZA_PROTO_BOUND=0 in the builder's environment disables it,
// causing keys to be evaluated first in, first out.
var depthFirstAdmission = os.Getenv("BONANZA_PROTO_BOUND") != "0"

// SetDepthFirstAdmission sets whether keys are queued for evaluation
// last in, first out (true) or first in, first out (false). It must
// be called before any keys are created.
func (rc *RecursiveComputer[TReference, TMetadata]) SetDepthFirstAdmission(enabled bool) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if len(rc.keys) > 0 {
		panic("depth-first admission must be set before keys are created")
	}
	rc.depthFirstAdmission = enabled
}

// NewRecursiveComputer creates a new RecursiveComputer that is in the
// initial state (i.e., having no queued or evaluated keys).
//
// Graphlets and values of keys are written to the cache in the
// provided mode. Keys are only uploaded once all keys whose values
// they consumed are settled, meaning that the cache confirmed that it
// kept their values. If the cache reports that another build stored a
// different value for a key first, the key and all keys that consumed
// it are evaluated again, causing the value of the other build to be
// adopted. The number of keys that may be evaluated again is limited
// to maximumRestartedKeysRatio times the number of keys of the build.
func NewRecursiveComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	base Computer[TReference, TMetadata],
	evaluationQueuePicker RecursiveComputerEvaluationQueuePicker[TReference, TMetadata],
	referenceFormat object.ReferenceFormat,
	chunkingParameters chunking.Parameters,
	objectManager model_core.ObjectManager[TReference, TMetadata],
	tagStore model_tag.BoundStore[TReference],
	actionTagKeyReference object.LocalReference,
	graphletReader model_parser.MessageObjectReader[TReference, model_evaluation_pb.GraphletView],
	lookupResultReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResultView],
	lookupResultInitialReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_InitialView],
	keysReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]],
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder,
	cacheKeyedEncoder model_encoding.KeyedBinaryEncoder,
	clock clock.Clock,
	cacheLookupResultIndirectionMaximumAge time.Duration,
	maximumHoistedDependenciesCount int,
	cacheResultTagMode model_tag.ResultTagMode,
	maximumRestartedKeysRatio float64,
	keepGoing bool,
) *RecursiveComputer[TReference, TMetadata] {
	registerGraphletHitIndexMetrics()
	registerRecursiveComputerPrometheusMetrics()
	registerStatisticsMetrics()
	rc := &RecursiveComputer[TReference, TMetadata]{
		base:                      base,
		evaluationQueuePicker:     evaluationQueuePicker,
		referenceFormat:           referenceFormat,
		objectManager:             objectManager,
		tagStore:                  tagStore,
		actionTagKeyReference:     actionTagKeyReference,
		graphletReader:            graphletReader,
		lookupResultReader:        lookupResultReader,
		lookupResultInitialReader: lookupResultInitialReader,
		keysReader:                keysReader,
		cacheDeterministicEncoder: cacheDeterministicEncoder,
		lookupResultWriter:        model_core.NewKeyedMessageObjectWriter[TMetadata, model_evaluation_cache_pb.LookupResultView](referenceFormat, cacheKeyedEncoder),
		clock:                     clock,

		cacheLookupResultIndirectionMaximumAge: cacheLookupResultIndirectionMaximumAge,
		maximumHoistedDependenciesCount:        maximumHoistedDependenciesCount,
		cacheResultTagMode:                     cacheResultTagMode,
		maximumRestartedKeysRatio:              maximumRestartedKeysRatio,
		keepGoing:                              keepGoing,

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

		keys:                map[object.LocalReference]*KeyState[TReference, TMetadata]{},
		overriddenKeys:      map[*KeyState[TReference, TMetadata]]struct{}{},
		depthFirstAdmission: depthFirstAdmission,
	}
	rc.blockedKeys.init()
	rc.evaluatingKeys.init()
	rc.evaluatedKeys.init()
	rc.uploadingKeys.init()
	rc.completedKeys.init()
	rc.waitingKeys.init()
	return rc
}

// ProcessNextEvaluatableKey blocks until one or more keys are queued for
// evaluation. After that it will attempt to evaluate it.
func (rc *RecursiveComputer[TReference, TMetadata]) ProcessNextEvaluatableKey(ctx context.Context, rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) bool {
	rc.lock.Lock()
	for {
		if !rceq.queuedKeys.empty() {
			// One or more keys are available for evaluation.
			break
		}

		if rc.evaluatableKeysCount == 0 && rc.evaluatingKeys.empty() && rc.blockedKeys.empty() && !rc.waitingKeys.empty() {
			// PROTOTYPE: no keys are blocked, but some are
			// waiting to be evaluated by another builder.
			rc.setStalledLocked()
		} else if rc.evaluatableKeysCount == 0 && rc.evaluatingKeys.empty() && !rc.blockedKeys.empty() && !rc.stalled {
			// If there are no keys queued for evaluation,
			// we are currently evaluating none of them, but
			// there are keys blocking others, it means we
			// have one or more cycles.
			//
			// Due to the way cache lookups are performed,
			// there may be dependencies between keys that
			// after a cache miss and evaluation turn out to
			// be non-existent.
			blockedOn := make(map[*KeyState[TReference, TMetadata]][]*KeyState[TReference, TMetadata], rc.blockedKeys.count)
			for ks := rc.blockedKeys.head.nextKey; ks != &rc.blockedKeys.head; ks = ks.nextKey {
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
				for ksCyclic != &rc.blockedKeys.head && !ksCyclic.isBlockedCyclic(blockedOn, blockedCyclic) {
					ksCyclic = ksCyclic.nextKey
				}
				if ksCyclic == &rc.blockedKeys.head {
					// PROTOTYPE: none of the blocked
					// keys are part of a cycle. They
					// are blocked on keys that are
					// waiting to be evaluated by
					// another builder.
					if rc.waitingKeys.empty() {
						panic("no cyclic blocked keys found")
					}
					rc.setStalledLocked()
					if err := rceq.queuedKeysWait.Wait(ctx, &rc.lock); err != nil {
						return false
					}
					continue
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

			// Breaking cycles either causes keys to be
			// queued for evaluation, or reduces the number
			// of blocked keys. Check whether keys were
			// queued on this queue before waiting, as
			// we won't be woken up for those.
			continue
		}

		if err := rceq.queuedKeysWait.Wait(ctx, &rc.lock); err != nil {
			return false
		}
	}

	// Extract the first queued key.
	ks := rceq.queuedKeys.popFirst()
	rc.evaluatableKeysCount--
	rc.evaluatingKeys.pushLast(ks)
	ks.currentEvaluationStart = rc.clock.Now()
	if ks.restarts == 0 {
		ks.firstEvaluationStart = ks.currentEvaluationStart
	}
	valueState := ks.valueState
	if !ks.consumedDependenciesCarried {
		ks.consumedDependencies = ks.consumedDependencies[:0]
	}
	rc.lock.Unlock()

	newValueState, missingDependencies := valueState.evaluate(ctx, rc, ks)

	rc.lock.Lock()
	rc.evaluatingKeys.remove(ks)
	ks.progress = nil
	if oldValueState := ks.valueState; !oldValueState.isEvaluated() {
		if !rc.consumedDependenciesAreCurrentLocked(ks) {
			// One or more of the keys whose values were
			// consumed were invalidated while evaluation was
			// in progress. Discard the outcome and evaluate
			// the key again, using their current values.
			ks.consumedDependencies = ks.consumedDependencies[:0]
			ks.consumedDependenciesCarried = false
			ks.restarts++
			rc.enqueueForEvaluation(ks)
			rc.lock.Unlock()
			return true
		}
		if len(missingDependencies) == 0 && !newValueState.isEvaluated() {
			// A cache lookup yielded a miss. The values that
			// were hashed by the lookup determined that the
			// value needs to be computed. Carry them over, so
			// that the computed value is discarded if any of
			// them is invalidated. Otherwise the value
			// computed after the miss could be published,
			// even though a lookup with the current values
			// would have yielded a hit.
			ks.consumedDependenciesCarried = true
		} else if len(missingDependencies) != 0 && !ks.consumedDependenciesCarried {
			// The values that were consumed by this attempt
			// were not used to produce a value.
			ks.consumedDependencies = ks.consumedDependencies[:0]
		}
		ks.valueState = newValueState
		if _, ok := newValueState.(*waitingValueState[TReference, TMetadata]); ok {
			// PROTOTYPE: the key is evaluated by another
			// builder. The values consumed by its lookup are
			// not used, as the lookup is repeated when the
			// key is resumed.
			ks.consumedDependencies = ks.consumedDependencies[:0]
			ks.consumedDependenciesCarried = false
			rc.waitingKeys.pushLast(ks)
		} else if len(missingDependencies) == 0 && !newValueState.isEvaluated() {
			// A cache lookup yielded a miss. Move the key
			// to its regular queue to evaluate it.
			rc.enqueueForEvaluation(ks)
		} else if len(missingDependencies) == 0 {
			// Successful evaluation.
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
	rc.lock.Unlock()
	return true
}

// ProcessNextUploadableKey processes one of the recently evaluated keys
// and uploads its results into storage, so that subsequent builds can
// reuse cached results.
//
// Tags of a key are only written once all keys whose values it
// consumed are settled, meaning that their values are known to be the
// ones that are stored in the cache. This ensures that no cache entries
// are published that are derived from values that may later turn out
// to have lost a race against values written by other builds. Objects
// referenced by the tags are created and written to storage
// immediately.
func (rc *RecursiveComputer[TReference, TMetadata]) ProcessNextUploadableKey(ctx context.Context) (bool, error) {
	rc.lock.Lock()
	for {
		if rc.abortErr != nil {
			// Evaluation cannot complete. Stop uploading, as
			// held keys may never be released.
			rc.lock.Unlock()
			return false, nil
		}
		if !rc.evaluatedKeys.empty() {
			// One or more keys are available for uploading.
			break
		}
		if rc.shouldStopUploading {
			// All keys have been uploaded. Wait for the
			// tags of held keys to be written, so that
			// the caller can flush them afterwards.
			rc.lock.Unlock()
			return false, rc.waitForHeldKeys(ctx)
		}

		if err := rc.evaluatedKeysWait.Wait(ctx, &rc.lock); err != nil {
			return false, err
		}
	}

	ks := rc.evaluatedKeys.popFirst()
	rc.uploadingKeys.pushLast(ks)
	valueState := ks.valueState
	generation := ks.generation.Load()
	uploadContext := ctx
	us := ks.unsettled.Load()
	if us != nil {
		// Tags of the key are collected while it is being
		// uploaded, and written afterwards. Tags that have not
		// been sent to storage are dropped if the key is
		// invalidated. The state is attached to the context of
		// the upload, as an upload of an invalidated generation
		// may still be running when the next one starts.
		us.uploadContext = keyGenerationContext[TReference, TMetadata]{
			Context:   ctx,
			unsettled: us,
		}
		uploadContext = &us.uploadContext
	}
	rc.lock.Unlock()

	// Keys that are never cached are not uploaded. Their values are
	// retained in memory, so that parents can consume them and nest
	// them into their graphlets.
	newValueState, err := valueState, error(nil)
	if ks.isNeverCached() {
		evaluationNeverCachedKeysTotal.Inc()
	} else {
		newValueState, err = valueState.upload(uploadContext, rc, ks)
		if err == nil {
			// PROTOTYPE: store deep entries of the key. Their
			// tags lead to the graphlet of the key, so they
			// are held with its other tags of the graphlet
			// phase.
			err = rc.uploadDeepEntries(uploadContext, ks, newValueState)
		}
	}

	rc.lock.Lock()
	if ks.generation.Load() != generation {
		// The key was invalidated while it was being uploaded.
		// It has already been removed from uploadingKeys.
		rc.lock.Unlock()
		return true, nil
	}
	if err != nil {
		rc.lock.Unlock()
		return false, err
	}
	ks.valueState = newValueState
	rc.uploadingKeys.remove(ks)
	rc.completedKeys.pushLast(ks)
	rc.completedKeysWait.Broadcast()
	rc.lock.Unlock()
	if us == nil {
		return true, nil
	}

	var resultTagsCount int64
	for i := range us.tagWrites {
		if us.tagWrites[i].isResult && !us.tagWrites[i].graphletPhase {
			resultTagsCount++
		}
	}
	us.pendingResultTagsCount.Add(resultTagsCount)
	us.lock.Lock()
	us.uploadFinished = true
	if us.dead {
		// The key was invalidated after the upload completed.
		// Its tags must not be written.
		us.lock.Unlock()
		return true, nil
	}
	if !us.settled && len(us.tagWrites) > 0 && us.unsettledDependenciesCount.Load() > 0 {
		// Keys whose values were consumed are not settled yet.
		// Hold the key until they are. The goroutine that
		// settles the last of them writes the tags.
		us.held = true
		rc.heldKeysCount.Add(1)
		us.lock.Unlock()
		return true, nil
	}
	us.lock.Unlock()
	return true, rc.writeTags(us)
}

// waitForHeldKeys blocks until the tags of all keys that are held have
// been written.
func (rc *RecursiveComputer[TReference, TMetadata]) waitForHeldKeys(ctx context.Context) error {
	rc.heldKeysLock.Lock()
	for (rc.heldKeysCount.Load() > 0 || rc.pendingGraphletsCount.Load() > 0) && !rc.aborted.Load() {
		if err := rc.heldKeysWait.Wait(ctx, &rc.heldKeysLock); err != nil {
			return err
		}
	}
	rc.heldKeysLock.Unlock()
	return nil
}

// releaseHeldKey is called when the tags of a held key have been
// written, or when the key was invalidated.
func (rc *RecursiveComputer[TReference, TMetadata]) releaseHeldKey() {
	if remaining := rc.heldKeysCount.Add(-1); remaining < 0 {
		panic("held key released multiple times")
	} else if remaining == 0 {
		rc.heldKeysLock.Lock()
		rc.heldKeysWait.Broadcast()
		rc.heldKeysLock.Unlock()
	}
}

// releasePendingGraphlet is called when the cache has answered the
// write of the graphlet of a key that was settled, and no further
// writes of it are needed.
func (rc *RecursiveComputer[TReference, TMetadata]) releasePendingGraphlet() {
	if remaining := rc.pendingGraphletsCount.Add(-1); remaining < 0 {
		panic("pending graphlet released multiple times")
	} else if remaining == 0 {
		rc.heldKeysLock.Lock()
		rc.heldKeysWait.Broadcast()
		rc.heldKeysLock.Unlock()
	}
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

	// Determine which of the keys whose values were consumed are
	// not settled yet. Tags of the key are only written once they
	// are, so that no cache entries are published that may be
	// derived from values that lose a race against values written
	// by other builds. Register the key as a consumer of each of
	// them, so that they count down the key once they settle.
	// Keys that are never cached don't write any tags. Like
	// failures, they are settled once the keys whose values they
	// consumed are settled.
	valueIsStored := ks.isNeverCached() || isValueStoredOnEvaluation(ks.valueState)
	generation := ks.generation.Load()
	var us *keyUnsettledState[TReference, TMetadata]
	if !valueIsStored {
		us = newKeyUnsettledState(rc, ks, generation, valueIsStored)
		us.valueClass = getComputedValueClass(ks.valueState)
	}
	for _, consumed := range ks.consumedDependencies {
		ksDep := consumed.keyState
		if ksDep.settled.Load() {
			continue
		}
		if us == nil {
			us = newKeyUnsettledState(rc, ks, generation, valueIsStored)
		}
		dus := ksDep.unsettled.Load()
		if dus == nil {
			// Settled concurrently.
			continue
		}
		dus.lock.Lock()
		if !dus.settled && !dus.dead {
			// Skip registering the same generation of the key
			// multiple times if the value was consumed
			// repeatedly. Compare the state of the generation,
			// as a previous generation of the key may also be
			// registered.
			if n := len(dus.consumers); n == 0 || dus.consumers[n-1] != us {
				dus.consumers = append(dus.consumers, us)
				us.unsettledDependenciesCount.Add(1)
				if checkInvariants {
					recordConsumedForChecks(us, dus)
				}
			}
		}
		dus.lock.Unlock()
	}
	ks.consumedDependencies = ks.consumedDependencies[:0]
	ks.consumedDependenciesCarried = false

	if us == nil {
		// The value is known to be stored, and all keys whose
		// values were consumed are settled.
		ks.settled.Store(true)
	} else {
		ks.unsettled.Store(us)
		// Drop the guard that prevented the count from
		// reaching zero while registering.
		if us.unsettledDependenciesCount.Add(-1) == 0 {
			rc.dependenciesSettled(us)
		}
	}
	rc.evaluatedKeys.pushLast(ks)
	rc.evaluatedKeysWait.Broadcast()
}

// claimLoss returns true for the first loss of a result tag of this
// generation of the key, which is the one that is reported, and causes
// the key to adopt the value of another build.
func (us *keyUnsettledState[TReference, TMetadata]) claimLoss() bool {
	us.lock.Lock()
	defer us.lock.Unlock()
	if us.lossHandled {
		return false
	}
	us.lossHandled = true
	return true
}

// claimFlake returns true the first time a flake is observed for this
// generation of the key, which is the one that is recorded.
func (us *keyUnsettledState[TReference, TMetadata]) claimFlake() bool {
	us.lock.Lock()
	defer us.lock.Unlock()
	if us.flakeRecorded {
		return false
	}
	us.flakeRecorded = true
	return true
}

// isCurrent returns whether the generation of the key has not been
// invalidated.
func (us *keyUnsettledState[TReference, TMetadata]) isCurrent() bool {
	return us.keyState.generation.Load() == us.generation
}

// newKeyUnsettledState creates the state of a key that has been
// evaluated, but is not settled. The count of unsettled keys that were
// consumed is initialized to one, which acts as a guard while the key
// registers itself as a consumer.
func newKeyUnsettledState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], generation uint32, valueIsStored bool) *keyUnsettledState[TReference, TMetadata] {
	us := &keyUnsettledState[TReference, TMetadata]{
		computer:      rc,
		keyState:      ks,
		generation:    generation,
		valueIsStored: valueIsStored,
	}
	us.unsettledDependenciesCount.Store(1)
	us.consumers = us.consumersStorage[:0]
	us.tagWrites = us.tagWritesStorage[:0]
	return us
}

// isValueStoredOnEvaluation returns whether the value of a key that has
// been evaluated is known to be the one stored in the cache, or does
// not need to be stored. This is the case for values obtained from the
// cache and for failures. Values that are computed are only known to be
// stored after the cache has confirmed that it kept them.
// getComputedValueClass returns whether the value of a key that was
// computed records a success or a failure.
func getComputedValueClass[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](vs valueState[TReference, TMetadata]) ValueClass {
	switch vs := vs.(type) {
	case *noDependenciesComputedValueState[TReference, TMetadata]:
		return vs.valueClass
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		return vs.valueClass
	default:
		return ValueClassUnknown
	}
}

func isValueStoredOnEvaluation[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](vs valueState[TReference, TMetadata]) bool {
	switch vs := vs.(type) {
	case *noDependenciesComputedValueState[TReference, TMetadata]:
		return false
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		return vs.valueIsCached
	case *taintedValueState[TReference, TMetadata]:
		// Tainted values are never written to the cache. Like
		// failures, they are settled once the keys whose values
		// they consumed are settled, without writing any tags.
		// Requests for tainted keys can thus complete.
		return true
	default:
		return true
	}
}

// recordConsumedDependencyLocked records that the evaluation of a key
// consumed the value of another key. This only needs to be done if the
// other key is not settled, as only such keys may be invalidated.
func (*RecursiveComputer[TReference, TMetadata]) recordConsumedDependencyLocked(ks, ksDep *KeyState[TReference, TMetadata]) {
	if !ksDep.settled.Load() {
		// Skip values that were consumed before by the
		// current evaluation, which is common if a cache
		// lookup yielded a miss. Only search short lists
		// entirely, to bound the cost of keys that consume
		// many values.
		consumed := ks.consumedDependencies
		if len(consumed) > 8 {
			consumed = consumed[len(consumed)-1:]
		}
		generation := ksDep.generation.Load()
		for _, c := range consumed {
			if c.keyState == ksDep && c.generation == generation {
				return
			}
		}
		if ks.consumedDependencies == nil {
			ks.consumedDependencies = ks.consumedDependenciesStorage[:0]
		}
		ks.consumedDependencies = append(ks.consumedDependencies, keyStateGeneration[TReference, TMetadata]{
			keyState:   ksDep,
			generation: generation,
		})
	}
}

// consumedDependenciesAreCurrentLocked returns whether none of the keys
// whose values were consumed by the current evaluation of a key have
// been invalidated in the meantime.
func (*RecursiveComputer[TReference, TMetadata]) consumedDependenciesAreCurrentLocked(ks *KeyState[TReference, TMetadata]) bool {
	for _, consumed := range ks.consumedDependencies {
		if consumed.keyState.generation.Load() != consumed.generation {
			return false
		}
	}
	return true
}

// dependenciesSettled is called when all keys whose values were
// consumed by a key are settled. If the key's value is known to be
// stored, it is settled. If the key was held, its tags are written.
//
// This function, like settleKeyState() and writeTags(), does not
// acquire the RecursiveComputer's lock. This allows keys to be settled
// by the goroutines that process answers from storage, without
// contending with evaluation.
func (rc *RecursiveComputer[TReference, TMetadata]) dependenciesSettled(us *keyUnsettledState[TReference, TMetadata]) {
	us.lock.Lock()
	if us.dead {
		us.lock.Unlock()
		return
	}
	held := us.held
	us.held = false
	us.lock.Unlock()

	if us.valueIsStored {
		rc.settleKeyState(us)
	}
	if held {
		if err := rc.writeTags(us); err != nil {
			rc.abort(util.StatusWrap(err, "Failed to write cached evaluation results"))
		}
		rc.releaseHeldKey()
	}
}

// maybeSettleComputedKeyState settles a key whose value was computed,
// once all of its tags have been written and confirmed.
func (rc *RecursiveComputer[TReference, TMetadata]) maybeSettleComputedKeyState(us *keyUnsettledState[TReference, TMetadata]) {
	if !us.valueIsStored && us.unsettledDependenciesCount.Load() == 0 && us.pendingResultTagsCount.Load() == 0 {
		rc.settleKeyState(us)
	}
}

// settleKeyState marks a key as being settled, and counts down all keys
// that consumed its value. Each key is settled at most once per
// generation.
func (rc *RecursiveComputer[TReference, TMetadata]) settleKeyState(us *keyUnsettledState[TReference, TMetadata]) {
	us.lock.Lock()
	if us.dead || us.settled {
		us.lock.Unlock()
		return
	}
	if checkInvariants {
		checkSettleInvariants(us)
	}
	// Account for the graphlets that are written once settled
	// before announcing that the key is settled, so that uploading
	// does not complete before they are answered.
	for i := range us.tagWrites {
		if w := &us.tagWrites[i]; w.isResult && w.graphletPhase {
			rc.pendingGraphletsCount.Add(1)
		}
	}
	us.settled = true
	ks := us.keyState
	ks.settled.Store(true)
	consumers := us.consumers
	us.consumers = nil
	if us.settledWait != nil {
		close(us.settledWait)
		us.settledWait = nil
	}
	us.lock.Unlock()

	for _, consumer := range consumers {
		if consumer.unsettledDependenciesCount.Add(-1) == 0 {
			rc.dependenciesSettled(consumer)
		}
	}

	// Now that the cache has confirmed that it kept the value of
	// the key, write the tags leading to its graphlet. Doing so
	// earlier could cause a graphlet containing a value that lost
	// to be published.
	if err := rc.writeTagsOfPhase(us, true); err != nil {
		rc.abort(util.StatusWrap(err, "Failed to write cached evaluation result"))
	}

	// The state is no longer needed once settled.
	ks.unsettled.CompareAndSwap(us, nil)
}

// invalidateKeyStateLocked resets a key that has been evaluated, but is
// not settled, to its initial state. This is done if another build
// stored a different value for the key in the cache, or if the key
// consumed the value of such a key. Keys that consumed the value of
// the key are invalidated as well. As none of these keys are settled,
// none of them have written any cache entries that are derived from the
// invalidated values.
//
// Evaluating the key again causes the value stored by the other build
// to be obtained from the cache.
//
// Invalidation is rare. It is performed with the RecursiveComputer's
// lock held. It marks the state of the current generation of the key as
// dead, causing any countdowns and answers that are processed
// concurrently to be ignored.
func (rc *RecursiveComputer[TReference, TMetadata]) invalidateKeyStateLocked(ks *KeyState[TReference, TMetadata]) {
	us := ks.unsettled.Load()
	us.lock.Lock()
	us.dead = true
	consumers := us.consumers
	us.consumers = nil
	wasHeld := us.held
	us.held = false
	if us.settledWait != nil {
		close(us.settledWait)
		us.settledWait = nil
	}
	us.lock.Unlock()
	if wasHeld {
		rc.releaseHeldKey()
	}

	ks.generation.Add(1)
	ks.restarts++
	if !ks.invalidated {
		// The limit applies to the number of keys that are
		// evaluated again. A key that consumed the values of
		// multiple keys that adopted values is invalidated
		// once for every adoption that happens after it was
		// evaluated again. Only count it once, so that whether
		// the limit is exceeded does not depend on the order
		// in which losses are processed.
		ks.invalidated = true
		rc.restartedKeysCount++
		evaluationRestartedKeysTotal.Inc()
	}
	ks.list.remove(ks)
	// Tags that were not written yet are dropped. Tags that are
	// queued in the object store are dropped as well, as the
	// context that was used to write them refers to the previous
	// generation of the key.
	ks.unsettled.Store(nil)
	ks.valueState = newInitialValueState(ks)
	ks.object.Store(nil)
	// PROTOTYPE: deep entries that were recorded belong to the
	// invalidated generation. Wake up walks of parents, which
	// find that the key is no longer evaluated.
	ks.deep = nil
	rc.completedKeysWait.Broadcast()
	rc.enqueueForEvaluation(ks)

	for _, consumer := range consumers {
		if ksConsumer := consumer.keyState; ksConsumer.generation.Load() == consumer.generation {
			rc.invalidateKeyStateLocked(ksConsumer)
		}
	}
}

// abort causes WaitForSettled() to return an error, as evaluation
// cannot complete.
func (rc *RecursiveComputer[TReference, TMetadata]) abort(err error) {
	rc.lock.Lock()
	rc.abortLocked(err)
	rc.lock.Unlock()
}

func (rc *RecursiveComputer[TReference, TMetadata]) abortLocked(err error) {
	if rc.abortErr != nil {
		return
	}
	// Aborts are failures of the evaluation as a whole, not of a
	// key. They are never provided to evaluation functions, meaning
	// that they cannot be tolerated with keep_going, whatever their
	// status code. Aborts that are not caused by a specific key are
	// returned to the client without any keys leading up to them.
	rc.abortErr = err
	rc.aborted.Store(true)
	for _, ks := range rc.keys {
		if ks.evaluatedWait != nil {
			close(ks.evaluatedWait)
			ks.evaluatedWait = nil
		}
		if us := ks.unsettled.Load(); us != nil {
			us.lock.Lock()
			if us.settledWait != nil {
				close(us.settledWait)
				us.settledWait = nil
			}
			us.lock.Unlock()
		}
	}
	rc.evaluatedKeysWait.Broadcast()
	rc.completedKeysWait.Broadcast()
	rc.heldKeysLock.Lock()
	rc.heldKeysWait.Broadcast()
	rc.heldKeysLock.Unlock()
}

// lookupResultKind indicates which kind of hit is stored in a lookup
// result that is written to the cache as a result tag.
type lookupResultKind int

const (
	lookupResultKindHitValue lookupResultKind = iota
	lookupResultKindHitGraphlet
)

// ReceiveResultTagOutcome is called when the cache has processed the
// write of a tag containing the graphlet or value of a key. If the
// cache kept a value written by another build, the key and all keys
// that consumed it are invalidated.
//
// In the common case the cache kept the value that was written. This
// is processed without acquiring the RecursiveComputer's lock, unless
// it was the last tag of the key for which an answer was outstanding.
func (w *tagWrite[TReference, TMetadata]) ReceiveResultTagOutcome(outcome model_tag.ResultTagOutcome[TReference]) {
	us := w.unsettled
	rc, ks := us.computer, us.keyState
	keptOwnReference := false
	if outcome.Err == nil {
		if !outcome.Reported {
			resultTagUpdatesNotReported.Inc()
		} else if outcome.Kept.GetLocalReference() == w.reference.GetLocalReference() {
			keptOwnReference = true
			if w.replacing {
				resultTagUpdatesReplaced.Inc()
			} else if outcome.Own {
				resultTagUpdatesStored.Inc()
			} else {
				resultTagUpdatesKeptSameReference.Inc()
			}
		} else {
			resultTagUpdatesKeptDifferentReference.Inc()
		}
	}
	if us.valueIsStored {
		// The value of the key was obtained from the cache.
		// There is nothing to confirm, even if the cache kept
		// another cache entry that yields the same value.
		return
	}
	if outcome.Err == nil {
		if keptOwnReference || rc.cacheResultTagMode == model_tag.ResultTagModeMutable {
			// Either the value of the key is the one stored
			// in the cache, or the cache keeps the value
			// that was written last, meaning that values
			// written by other builds are not adopted.
			// Graphlets are written after the key is
			// settled, so there is nothing to confirm.
			if w.graphletPhase {
				if keptOwnReference && w.graphletHitIndexUpdate != nil {
					// The cache kept the graphlet
					// that was written. Add it to
					// the index of graphlet hits
					// before announcing that the
					// graphlet is written, so that
					// the update is flushed along
					// with the other tags.
					go func() {
						rc.updateGraphletHitIndex(w)
						rc.releasePendingGraphlet()
					}()
				} else {
					rc.releasePendingGraphlet()
				}
			} else {
				rc.confirmResultTag(us)
			}
			return
		}
	}

	rc.lock.Lock()
	defer rc.lock.Unlock()
	if ks.generation.Load() != us.generation {
		// The key was invalidated.
		return
	}
	if outcome.Err != nil {
		rc.abortLocked(util.StatusWrap(outcome.Err, "Failed to write cached evaluation result"))
		return
	}
	if !outcome.Reported {
		rc.abortLocked(status.Error(codes.FailedPrecondition, "Storage did not report which value it kept for a cached evaluation result, which is required when writing results"))
		return
	}

	// Another build stored a different value first. Only treat
	// this as lost if the cache entry is of the same kind. Read it
	// to find out.
	go rc.checkLostResultTag(w, outcome.Kept)
}

// confirmResultTag is called when the cache confirmed that it kept a
// result tag of a key, or that the value it kept instead is of another
// kind. Once all result tags are confirmed, the key is settled.
func (rc *RecursiveComputer[TReference, TMetadata]) confirmResultTag(us *keyUnsettledState[TReference, TMetadata]) {
	if us.pendingResultTagsCount.Add(-1) == 0 {
		rc.maybeSettleComputedKeyState(us)
	}
}

// checkLostResultTag is called if the cache kept a value written by
// another build instead of the value of a key. If the value written by
// the other build contains a hit of the same kind, the key is
// invalidated, so that the value of the other build is adopted.
// Otherwise, the cache entry is of a different kind (e.g., an index of
// dependencies), and the key is settled.
func (rc *RecursiveComputer[TReference, TMetadata]) checkLostResultTag(w *tagWrite[TReference, TMetadata], kept TReference) {
	us := w.unsettled
	ctx := keyGenerationTagContext[TReference, TMetadata]{uploadContext: &us.uploadContext}
	sameKind := true
	keptValueClass := ValueClassUnknown
	keyTypeName := ""
	if lookupResult, err := rc.lookupResultReader.ReadObject(ctx, model_core.CopyDecodable(w.tagKeyHash, kept)); err == nil {
		switch w.kind {
		case lookupResultKindHitValue:
			sameKind = lookupResult.Message.GetHitValue().IsSet()
		case lookupResultKindHitGraphlet:
			sameKind = lookupResult.Message.GetHitGraphlet().IsSet()
		}
		if sameKind && !w.graphletPhase && us.valueClass != ValueClassUnknown {
			keptValueClass, keyTypeName = rc.classifyLookupResultValue(ctx, us.keyState, lookupResult)
		}
	}

	if w.graphletPhase {
		// Graphlets are only written once the cache confirmed
		// that it kept the value of the key, meaning that the
		// value of the key is the one stored in the cache. The
		// graphlet stored by another build is either of a
		// different kind, or contains a different value whose
		// value entry has since been displaced (e.g., because
		// its lease expired). Replace it once.
		if !w.replacing {
			w.replacing = true
			if err := rc.writeTag(w); err != nil {
				rc.abort(util.StatusWrap(err, "Failed to write cached evaluation result"))
			}
			return
		}
		// Another build replaced the graphlet once more. Don't
		// keep replacing it.
		rc.releasePendingGraphlet()
		return
	}
	// Successes are preferred over failures, regardless of which
	// one was stored first, as failures may not be reproducible.
	if !us.isCurrent() {
		// The key was invalidated.
		return
	}
	if us.valueClass == ValueClassSuccess && keptValueClass == ValueClassFailure {
		if !w.replacing {
			if us.claimFlake() {
				rc.recordFlake(us.keyState, keyTypeName, true, w.reference, kept)
			}
			w.replacing = true
			if err := rc.writeTag(w); err != nil {
				rc.abort(util.StatusWrap(err, "Failed to write cached evaluation result"))
			}
			return
		}
		// Another build replaced the success once more. Treat
		// this as a regular conflict.
	}
	isFlake := us.valueClass == ValueClassFailure && keptValueClass == ValueClassSuccess
	if sameKind && !us.claimLoss() {
		// Another result tag of this generation of the key
		// was lost already, causing it to be invalidated.
		return
	}
	if isFlake && us.claimFlake() {
		// Adopt the success that is stored in the cache, as
		// opposed to the failure computed by this build.
		rc.recordFlake(us.keyState, keyTypeName, false, w.reference, kept)
	}
	if !sameKind {
		if w.replacing {
			// The cache entry was replaced by one of a
			// different kind once more. Don't keep
			// replacing it.
			rc.confirmResultTag(w.unsettled)
			return
		}
		// The cache contains an entry of a different kind
		// (e.g., a list of dependencies) for which the last
		// value written is kept. It can only be replaced by
		// writing a replacement.
		w.replacing = true
		if err := rc.writeTag(w); err != nil {
			rc.abort(util.StatusWrap(err, "Failed to write cached evaluation result"))
		}
		return
	}

	rc.lock.Lock()
	defer rc.lock.Unlock()
	ks := w.unsettled.keyState
	if ks.generation.Load() != w.unsettled.generation {
		return
	}
	if !isFlake {
		rc.cacheConflicts = append(rc.cacheConflicts, CacheConflict[TReference, TMetadata]{
			KeyState:                ks,
			HasVariableDependencies: ks.valueState.isVariableDependency(),
		})
	}
	if ks.adopted {
		// The key already adopted a value stored by another
		// build, and that value has been replaced since.
		evaluationRestartAbortsAdoptedTwice.Inc()
		rc.abortLocked(NestedError[TReference, TMetadata]{
			KeyState: ks,
			Err:      status.Error(codes.Aborted, "Results of this key keep changing between builds"),
		})
		return
	}
	ks.adopted = true
	evaluationAdoptionsEvaluationCache.Inc()

	rc.invalidateKeyStateLocked(ks)
	if float64(rc.restartedKeysCount) > rc.maximumRestartedKeysRatio*float64(len(rc.keys)) {
		evaluationRestartAbortsRestartLimit.Inc()
		rc.abortLocked(NestedError[TReference, TMetadata]{
			KeyState: ks,
			Err:      status.Errorf(codes.Aborted, "Results of this build were superseded by another build, causing %d keys to be evaluated again, which exceeds the limit", rc.restartedKeysCount),
		})
	}
}

func (rc *RecursiveComputer[TReference, TMetadata]) forceUnblockKeyState(ks *KeyState[TReference, TMetadata], blockedOn []*KeyState[TReference, TMetadata]) {
	if ks.blockedCount != uint(len(blockedOn)) {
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

func (rc *RecursiveComputer[TReference, TMetadata]) getOrCreateKeyStateLocked(keyReference object.LocalReference, keyMessageFetcher messageFetcher[TReference, TMetadata], keyTypeName string) *KeyState[TReference, TMetadata] {
	ks, ok := rc.keys[keyReference]
	if !ok {
		// Brand new key.
		tier := rc.frontier.getTier(keyTypeName)
		ks = &KeyState[TReference, TMetadata]{
			keyReference:      keyReference,
			keyMessageFetcher: keyMessageFetcher,
			frontierKeyState: frontierKeyState[TReference, TMetadata]{
				tier:               tier,
				repoCutPassThrough: rc.isRepoCutPassThroughLocked(keyMessageFetcher, keyTypeName, tier),
			},
			neverCachedPlacement: rc.neverCached.getPlacement(keyTypeName),
			evaluationQueue:      rc.evaluationQueuePicker.PickQueue(keyTypeName, false),
			cacheLookupQueue:     rc.evaluationQueuePicker.PickQueue(keyTypeName, true),
		}
		ks.valueState = newInitialValueState(ks)
		rc.keys[keyReference] = ks
		countKeyCreated(keyTypeName)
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
	ks := rc.getOrCreateKeyStateLocked(keyReference, keyMessageFetcher, internKeyTypeName(key.Message.GetType()))
	rc.lock.Unlock()
	return ks, nil
}

// GetCacheConflicts returns the keys for which another build stored a
// different value in the cache first. These keys adopted the values
// stored by the other builds.
func (rc *RecursiveComputer[TReference, TMetadata]) GetCacheConflicts() []CacheConflict[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return slices.Clone(rc.cacheConflicts)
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
			SetKeyReference(keyReference.GetRawReference()).
			SetValue(model_core.EmbedTopLevelOpaque(patcher, model_core.NewDiscardingObjectCapturer[TReference](), value).Build()).
			Build()
	}))
	return util.Must(object.NewLocalReferenceFromData(rc.referenceFormat, dependenciesHashRecord.OutgoingReferences, dependenciesHashRecord.Message.Raw()))
}

// newVariableDependencyValueState creates the part of a value state
// that is shared by all keys whose values can be used as a variable
// dependency of other keys.
func (rc *RecursiveComputer[TReference, TMetadata]) newVariableDependencyValueState(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) variableDependencyValueState[TReference, TMetadata] {
	return variableDependencyValueState[TReference, TMetadata]{
		dependenciesHashRecordReference: rc.computeDependenciesHashRecordReference(keyReference, value),
	}
}

// OverrideKeyState overrides the value for a given key. This prevents
// the key from getting evaluated, and causes evaluation of keys that
// depend on it to receive the injected value.
func (rc *RecursiveComputer[TReference, TMetadata]) OverrideKeyState(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) error {
	variableDependencyValueState := rc.newVariableDependencyValueState(keyReference, value)
	rc.lock.Lock()
	if _, ok := rc.keys[keyReference]; !ok {
		ks := &KeyState[TReference, TMetadata]{
			keyReference: keyReference,
			frontierKeyState: frontierKeyState[TReference, TMetadata]{
				tier: -1,
			},
			valueState: &overriddenValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState,
				value:                        value,
			},
		}
		// Values provided by the client are never replaced by
		// values stored in the cache.
		ks.settled.Store(true)
		rc.keys[keyReference] = ks
		rc.overriddenKeys[ks] = struct{}{}
	}
	rc.lock.Unlock()
	return nil
}

// WaitForEvaluation blocks until a given key has evaluated. Once
// evaluated, any errors evaluating the key are returned.
func (rc *RecursiveComputer[TReference, TMetadata]) WaitForEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata]) error {
	rc.lock.Lock()
	for !ks.valueState.isEvaluated() {
		// PROTOTYPE: if evaluation depends on keys that are
		// evaluated by other builders, the key cannot be
		// evaluated at this time.
		if rc.stalled {
			rc.lock.Unlock()
			return ErrStalled
		}
		stalledWait := rc.getStalledWaitLocked()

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
		case <-stalledWait:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}
		rc.lock.Lock()
	}
	valueState := ks.valueState
	rc.lock.Unlock()
	return valueState.getError()
}

// WaitForSettled blocks until a given key is settled. Keys are settled
// once their values are known to be the ones that are stored in the
// cache, and all keys whose values they consumed are settled as well.
// Results derived from the values of settled keys can therefore be
// returned to the client, as they will not be invalidated.
//
// Once settled, any errors evaluating the key are returned. If
// evaluation cannot complete because values stored by other builds
// keep changing, an error with code ABORTED is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) WaitForSettled(ctx context.Context, ks *KeyState[TReference, TMetadata]) error {
	for {
		rc.lock.Lock()
		if err := rc.abortErr; err != nil {
			rc.lock.Unlock()
			return AbortedError{Err: err}
		}
		if ks.settled.Load() {
			valueState := ks.valueState
			rc.lock.Unlock()
			return valueState.getError()
		}

		// Obtain a channel that is closed when the key is
		// evaluated, settled, or invalidated.
		var wait, stalledWait chan struct{}
		if us := ks.unsettled.Load(); us == nil {
			if ks.valueState.isEvaluated() {
				// Settled concurrently.
				rc.lock.Unlock()
				continue
			}
			// PROTOTYPE: if evaluation depends on keys
			// that are evaluated by other builders, the
			// key cannot be evaluated at this time. Keys
			// that are evaluated settle regardless, as
			// settling does not depend on waiting keys.
			if rc.stalled {
				rc.lock.Unlock()
				return ErrStalled
			}
			stalledWait = rc.getStalledWaitLocked()
			if ks.evaluatedWait == nil {
				ks.evaluatedWait = make(chan struct{})
			}
			wait = ks.evaluatedWait
		} else {
			us.lock.Lock()
			if us.settled || us.dead {
				us.lock.Unlock()
				rc.lock.Unlock()
				continue
			}
			if us.settledWait == nil {
				us.settledWait = make(chan struct{})
			}
			wait = us.settledWait
			us.lock.Unlock()
		}
		rc.lock.Unlock()

		select {
		case <-wait:
		case <-stalledWait:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}
	}
}

// AbortedError is returned by WaitForSettled() if evaluation cannot
// complete, regardless of the key that is being waited on. The
// contained error describes the cause.
type AbortedError struct {
	Err error
}

func (e AbortedError) Error() string {
	return e.Err.Error()
}

func (e AbortedError) Unwrap() error {
	return e.Err
}

// GetProgress returns a Protobuf message containing counters on the
// number of keys that have been evaluated, are currently queued, or are
// currently blocked on other keys. In addition to that, it returns the
// list of keys that are currently being evaluated. This message can be
// returned to clients to display progress.
func (rc *RecursiveComputer[TReference, TMetadata]) GetProgress(ctx context.Context) (model_core.PatchedMessage[*model_evaluation_pb.ProgressBuilder, TMetadata], error) {
	// Copy the fields of the keys being evaluated and the counters
	// while holding the lock, as they are updated by other
	// goroutines.
	type evaluatingKey struct {
		keyState               *KeyState[TReference, TMetadata]
		firstEvaluationStart   time.Time
		currentEvaluationStart time.Time
		restarts               uint32
		progress               []byte
	}
	rc.lock.RLock()
	evaluatingKeys := make([]evaluatingKey, 0, rc.evaluatingKeys.count)
	for ks := rc.evaluatingKeys.head.nextKey; ks != &rc.evaluatingKeys.head; ks = ks.nextKey {
		evaluatingKeys = append(evaluatingKeys, evaluatingKey{
			keyState:               ks,
			firstEvaluationStart:   ks.firstEvaluationStart,
			currentEvaluationStart: ks.currentEvaluationStart,
			restarts:               ks.restarts,
			progress:               ks.progress,
		})
	}
	blockedKeysCount := rc.blockedKeys.count
	evaluatableKeysCount := rc.evaluatableKeysCount
	evaluatedKeysCount := rc.evaluatedKeys.count
	uploadingKeysCount := rc.uploadingKeys.count + uint64(rc.heldKeysCount.Load())
	restartedKeysCount := rc.restartedKeysCount
	completedKeysCount := rc.completedKeys.count
	rc.lock.RUnlock()

	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_evaluation_pb.ProgressBuilder, error) {
		// TODO: Set additional_evaluating_keys_count if we have
		// too many keys to fit in a message.
		oldestEvaluatingKeys := make([]protorecord.Built[model_evaluation_pb.Progress_EvaluatingKeyView], 0, len(evaluatingKeys))
		for _, ek := range evaluatingKeys {
			key, err := ek.keyState.keyMessageFetcher.getAny(ctx, rc)
			if err != nil {
				return nil, err
			}

			evaluatingKey := (&model_evaluation_pb.Progress_EvaluatingKeyBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(patcher, rc.objectManager, key).Build()).
				SetFirstEvaluationStart(wellknown.NewTimestampBuilderFromTime(ek.firstEvaluationStart).Build()).
				SetCurrentEvaluationStart(wellknown.NewTimestampBuilderFromTime(ek.currentEvaluationStart).Build()).
				SetRestarts(ek.restarts)
			if ek.progress != nil {
				evaluatingKey.SetProgress(ek.progress)
			}
			oldestEvaluatingKeys = append(oldestEvaluatingKeys, evaluatingKey.Build())
		}
		return (&model_evaluation_pb.ProgressBuilder{}).
			SetOldestEvaluatingKeys(protorecord.BuildRepeatedMessage(oldestEvaluatingKeys...)).
			SetBlockedKeysCount(blockedKeysCount).
			SetEvaluatableKeysCount(evaluatableKeysCount).
			SetEvaluatedKeysCount(evaluatedKeysCount).
			SetUploadingKeysCount(uploadingKeysCount).
			SetRestartedKeysCount(restartedKeysCount).
			SetCompletedKeysCount(completedKeysCount), nil
	})
}

func (rc *RecursiveComputer[TReference, TMetadata]) enqueueForEvaluation(ks *KeyState[TReference, TMetadata]) {
	rceq := ks.evaluationQueue
	if ks.valueState.isCacheLookup() {
		rceq = ks.cacheLookupQueue
	}
	if rc.depthFirstAdmission {
		rceq.queuedKeys.pushFirst(ks)
	} else {
		rceq.queuedKeys.pushLast(ks)
	}
	rc.stalled = false
	rc.evaluatableKeysCount++
	rceq.queuedKeysWait.Broadcast()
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
//
// PROTOTYPE: if stopAtUnits is set, the walk stops at units of fan-out
// that evaluated successfully. Their evaluations are included, but not
// those of their dependencies, as the graphlets of units are stored in
// the cache, and clients can obtain the evaluations below them from
// there. Units that failed are expanded, so that the errors of their
// dependencies are reported.
func gatherTopLevelKeyStates[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](out, expanded map[*KeyState[TReference, TMetadata]]struct{}, ks *KeyState[TReference, TMetadata], stopAtUnits bool) {
	out[ks] = struct{}{}
	if _, ok := expanded[ks]; ok {
		return
	}
	expanded[ks] = struct{}{}
	for _, ksDep := range ks.valueState.getHoistedDependencies() {
		if stopAtUnits && ksDep.isNeverNested() && ksDep.valueState.isEvaluated() && ksDep.valueState.getError() == nil {
			out[ksDep] = struct{}{}
		} else {
			gatherTopLevelKeyStates(out, expanded, ksDep, stopAtUnits)
		}
	}
}

// GetEvaluations returns a B-tree of evaluations, including graphlets
// for all provided KeyStates, including all of their transitive
// dependencies.
func (rc *RecursiveComputer[TReference, TMetadata]) GetEvaluations(ctx context.Context, keyStates []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[[]evaluationsNode, TMetadata], error) {
	rc.lock.RLock()
	topLevelKeyStates := map[*KeyState[TReference, TMetadata]]struct{}{}
	expandedKeyStates := map[*KeyState[TReference, TMetadata]]struct{}{}
	stopAtUnits := rc.frontier != nil
	for _, ks := range keyStates {
		// Include requested keys even if their values are
		// constant, as the caller needs to be able to obtain
		// the values of all keys that it requested.
		if ks.valueState.isEvaluated() {
			gatherTopLevelKeyStates(topLevelKeyStates, expandedKeyStates, ks, stopAtUnits)
		}
	}
	rc.lock.RUnlock()

	return rc.getEvaluationsForSortedList(ctx, sortedKeyStates(topLevelKeyStates))
}

func (rc *RecursiveComputer[TReference, TMetadata]) getCacheLookupTagKeyHash(ks *KeyState[TReference, TMetadata], subsequentLookup *model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder) (model_tag.DecodableKeyHash, error) {
	tagKeyData, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_evaluation_cache_pb.LookupTagKeyDataView] {
		return (&model_evaluation_cache_pb.LookupTagKeyDataBuilder{}).
			SetActionTagKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: rc.actionTagKeyReference,
			})).
			SetEvaluationKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: ks.keyReference,
			})).
			SetSubsequentLookup(subsequentLookup.Build()).
			Build()
	}))
	return model_tag.NewDecodableKeyHash(tagKeyData, rc.lookupResultReader.GetDecodingParametersSizeBytes())
}

// storeLookupResult writes an object containing a LookupResult message
// to the object store and associates a tag with it. The reference of
// the resulting object is returned, making it possible to read the
// object's contents without resolving the tag.
//
// If not all keys whose values were consumed by the key are settled,
// writing the tag is deferred until they are.
//
// If graphletPhase is set, the tag leads to the graphlet of the key.
// When writing results, such tags of keys whose values were computed
// are only written once the cache has confirmed that it kept the value
// of the key. This ensures that a build whose value loses never
// publishes a graphlet, nor redirects lookups of the graphlet.
func (rc *RecursiveComputer[TReference, TMetadata]) storeLookupResult(ctx context.Context, ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], graphletPhase bool) (TReference, error) {
	return rc.storeLookupResultWithTag(ctx, ks, tagKeyHash, lookupResult, false, lookupResultKindHitValue, graphletPhase)
}

// storeHitLookupResult is identical to storeLookupResult(), except
// that it is used to store a LookupResult message containing the
// graphlet or value of a key. The tag is written as a result tag, and
// the key is only settled once the cache confirms that it kept its
// value.
func (rc *RecursiveComputer[TReference, TMetadata]) storeHitLookupResult(ctx context.Context, ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, kind lookupResultKind, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]) (TReference, error) {
	return rc.storeLookupResultWithTag(ctx, ks, tagKeyHash, lookupResult, true, kind, kind == lookupResultKindHitGraphlet)
}

func (rc *RecursiveComputer[TReference, TMetadata]) storeLookupResultWithTag(ctx context.Context, ks *KeyState[TReference, TMetadata], tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], isResult bool, kind lookupResultKind, graphletPhase bool) (TReference, error) {
	var badReference TReference
	lookupResultReference, err := rc.createLookupResult(ctx, tagKeyHash, lookupResult)
	if err != nil {
		return badReference, err
	}
	uploadContext := getKeyGenerationContext(ctx, ks)
	if uploadContext == nil {
		// The key was already settled when uploading started,
		// meaning that the tag can be written immediately.
		// The value of the key is known to be stored, so
		// there is nothing to confirm.
		// Tags are written even if the upload completes
		// before they are sent, as the executor waits for them
		// through FlushTags().
		ctx := context.WithoutCancel(ctx)
		if !isResult {
			return lookupResultReference, rc.tagStore.UpdateTag(ctx, tagKeyHash.Value, lookupResultReference)
		}
		return lookupResultReference, rc.tagStore.UpdateResultTag(ctx, tagKeyHash.Value, lookupResultReference, rc.cacheResultTagMode, discardingResultTagOutcomeReceiver[TReference]{})
	}

	// Collect the tag, so that it can be written after the upload
	// completes, once all keys whose values were consumed are
	// settled.
	if err := uploadContext.Err(); err != nil {
		return badReference, status.Error(codes.Canceled, "Key was invalidated")
	}
	us := uploadContext.unsettled
	us.lock.Lock()
	us.tagWrites = append(us.tagWrites, tagWrite[TReference, TMetadata]{
		unsettled:  us,
		tagKeyHash: tagKeyHash,
		reference:  lookupResultReference,
		isResult:   isResult,
		kind:       kind,
		// Only defer tags leading to the graphlet if the value
		// of the key is written as a result.
		graphletPhase: graphletPhase && !us.valueIsStored && rc.cacheResultTagMode != model_tag.ResultTagModeMutable,
	})
	us.lock.Unlock()
	return lookupResultReference, nil
}

// isUploadingLocked returns whether the upload of a key is still
// valid, meaning that the key has not been invalidated since its upload
// started.
func (ks *KeyState[TReference, TMetadata]) isUploadingLocked(ctx context.Context) bool {
	uploadContext := getKeyGenerationContext(ctx, ks)
	return uploadContext == nil || uploadContext.unsettled.isCurrent()
}

// tagWrite is a tag of a key that needs to be written to storage. Tags
// are written once all keys whose values the key consumed are settled.
// If the tag is a result tag, it also receives the outcome.
type tagWrite[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// The state of the generation of the key to which the tag
	// belongs, which also provides the context for writing it.
	unsettled  *keyUnsettledState[TReference, TMetadata]
	tagKeyHash model_tag.DecodableKeyHash
	reference  TReference
	isResult   bool
	kind       lookupResultKind
	// If set, the tag is written as a replacement, meaning that it
	// replaces any value that was written before.
	replacing bool
	// If set, the tag leads to the graphlet of the key, and is only
	// written once the key is settled, meaning that the cache
	// confirmed that it kept the value of the key.
	graphletPhase bool
	// If set, the tag contains the graphlet hit of the key, which
	// is added to the index of graphlet hits in the initial lookup
	// result once the cache confirms that it kept it.
	graphletHitIndexUpdate *graphletHitIndexUpdate[TReference, TMetadata]
}

// writeTags writes the tags of a key that were collected while
// uploading it, after all keys whose values the key consumed were
// settled.
func (rc *RecursiveComputer[TReference, TMetadata]) writeTags(us *keyUnsettledState[TReference, TMetadata]) error {
	if checkInvariants && len(us.tagWrites) > 0 {
		us.lock.Lock()
		dead := us.dead
		us.lock.Unlock()
		if !dead {
			checkWriteInvariants(us)
		}
	}
	// Write lists of dependencies and other cache entries that
	// only contain keys before writing graphlets and values. If
	// storage reports that another build stored a different
	// graphlet or value first, the key is invalidated, causing
	// tags that have not been sent to storage to be dropped. The
	// key can only adopt the value stored by the other build if the
	// entries that lead to it are present.
	//
	// Tags leading to the graphlet are written once the key is
	// settled.
	if err := rc.writeTagsOfPhase(us, false); err != nil {
		return err
	}
	// Keys whose value was computed, but don't have any result
	// tags, are settled once their tags are written.
	rc.maybeSettleComputedKeyState(us)
	return nil
}

// writeTagsOfPhase writes the tags of a key that lead to its value
// (graphletPhase == false) or its graphlet (graphletPhase == true).
// Cache entries that only contain keys are written first.
func (rc *RecursiveComputer[TReference, TMetadata]) writeTagsOfPhase(us *keyUnsettledState[TReference, TMetadata], graphletPhase bool) error {
	writes := us.tagWrites
	for _, isResult := range [...]bool{false, true} {
		for i := range writes {
			if w := &writes[i]; w.isResult == isResult && w.graphletPhase == graphletPhase {
				if err := rc.writeTag(w); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// writeTag writes a single tag of a key to storage.
func (rc *RecursiveComputer[TReference, TMetadata]) writeTag(w *tagWrite[TReference, TMetadata]) error {
	ctx := keyGenerationTagContext[TReference, TMetadata]{uploadContext: &w.unsettled.uploadContext}
	if !w.isResult {
		return rc.tagStore.UpdateTag(ctx, w.tagKeyHash.Value, w.reference)
	}
	mode := rc.cacheResultTagMode
	if w.replacing {
		mode = model_tag.ResultTagModeReplacement
	}
	return rc.tagStore.UpdateResultTag(ctx, w.tagKeyHash.Value, w.reference, mode, w)
}

// discardingResultTagOutcomeReceiver is used to write result tags of
// keys whose values are known to be stored, for which there is nothing
// to confirm.
type discardingResultTagOutcomeReceiver[TReference any] struct{}

func (discardingResultTagOutcomeReceiver[TReference]) ReceiveResultTagOutcome(model_tag.ResultTagOutcome[TReference]) {
}

// keyGenerationContext is the context that is used to write the tags of
// a key. It is cancelled when the key is invalidated, causing tags that
// have not been sent to storage to be dropped. Checking the generation
// of the key is cheaper than creating a context that can be cancelled
// explicitly for every key that is uploaded.
type keyGenerationContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context.Context
	unsettled *keyUnsettledState[TReference, TMetadata]
}

// keyGenerationTagContext is the context that is used to write the
// tags of a key that were collected during its upload. Unlike the
// context of the upload itself, it is only cancelled when the key is
// invalidated, as tags may be sent to storage after the upload has
// completed. The executor waits for them through FlushTags(). It
// contains a single pointer, so that it can be converted to an
// interface without allocating memory.
type keyGenerationTagContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	uploadContext *keyGenerationContext[TReference, TMetadata]
}

func (keyGenerationTagContext[TReference, TMetadata]) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

func (keyGenerationTagContext[TReference, TMetadata]) Done() <-chan struct{} {
	return nil
}

func (ctx keyGenerationTagContext[TReference, TMetadata]) Err() error {
	if !ctx.uploadContext.unsettled.isCurrent() {
		return context.Canceled
	}
	return nil
}

func (ctx keyGenerationTagContext[TReference, TMetadata]) Value(key any) any {
	return ctx.uploadContext.Value(key)
}

// keyGenerationContextKey is the key under which a keyGenerationContext
// returns itself from Value(), allowing code running as part of the
// upload of a key to obtain the state of the generation being uploaded.
type keyGenerationContextKey struct{}

func (ctx *keyGenerationContext[TReference, TMetadata]) Err() error {
	if !ctx.unsettled.isCurrent() {
		return context.Canceled
	}
	return ctx.Context.Err()
}

func (ctx *keyGenerationContext[TReference, TMetadata]) Value(key any) any {
	if key == (keyGenerationContextKey{}) {
		return ctx
	}
	return ctx.Context.Value(key)
}

// getKeyGenerationContext returns the keyGenerationContext of the
// upload of a key, if the key was not settled when its upload started.
func getKeyGenerationContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, ks *KeyState[TReference, TMetadata]) *keyGenerationContext[TReference, TMetadata] {
	if uploadContext, ok := ctx.Value(keyGenerationContextKey{}).(*keyGenerationContext[TReference, TMetadata]); ok && uploadContext.unsettled.keyState == ks {
		return uploadContext
	}
	return nil
}

// createLookupResult writes an object containing a LookupResult
// message to the object store.
func (rc *RecursiveComputer[TReference, TMetadata]) createLookupResult(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash, lookupResult model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]) (TReference, error) {
	lookupResultMetadataEntry, err := rc.lookupResultWriter.WriteObject(
		ctx,
		rc.objectManager,
		model_core.BuildPatched(lookupResult),
		tagKeyHash.GetDecodingParameters(),
	)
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
	lookupResult, lookupResultReference, found, _, err := rc.readLookupResultWithCacheControl(ctx, tagKeyHash, tag.CacheControl{})
	return lookupResult, lookupResultReference, found, err
}

// readLookupResultForUpdate is identical to readLookupResult, except
// that it should be used if the tag is about to be updated based on
// its current value. It ensures that the tag is resolved against
// storage, and that tag resolvers that cache results don't retain the
// value that is about to be replaced.
func (rc *RecursiveComputer[TReference, TMetadata]) readLookupResultForUpdate(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, error) {
	lookupResult, lookupResultReference, found, _, err := rc.readLookupResultWithCacheControl(ctx, tagKeyHash, tag.CacheControl{Bypass: true, NoStore: true})
	return lookupResult, lookupResultReference, found, err
}

// readLookupResultWithCacheControl is identical to readLookupResult,
// except that it interacts with tag resolvers that cache results. It
// returns whether the tag was served from a cache, in which case the
// lookup result may be outdated.
//
// If the object referenced by a tag that was served from a cache is
// absent, the tag is resolved once more against storage. This causes
// the cache entry to be replaced or evicted.
func (rc *RecursiveComputer[TReference, TMetadata]) readLookupResultWithCacheControl(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash, cacheControl tag.CacheControl) (model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference], model_core.Decodable[TReference], bool, bool, error) {
	var badLookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]
	var badReference model_core.Decodable[TReference]
	for {
		cacheControl.ServedFromCache = false
		lookupResultReference, err := model_tag.ResolveDecodableTag(tag.NewContextWithCacheControl(ctx, &cacheControl), rc.tagStore, tagKeyHash)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return badLookupResult, badReference, false, false, nil
			}
			return badLookupResult, badReference, false, false, err
		}
		lookupResult, err := rc.lookupResultReader.ReadObject(ctx, lookupResultReference)
		if err == nil {
			return lookupResult, lookupResultReference, true, cacheControl.ServedFromCache, nil
		}
		if status.Code(err) != codes.NotFound {
			return badLookupResult, badReference, false, false, err
		}
		if !cacheControl.ServedFromCache {
			return badLookupResult, badReference, false, false, nil
		}
		cacheControl.Bypass = true
	}
}

// maximumGraphletHitsCount is the maximum number of entries of the
// index of graphlet hits that is stored in an initial lookup result.
//
// TODO: This is a constant in the prototype. It bounds both the size
// of the initial lookup result and the number of graphlets that are
// kept alive through the lease of the initial tag.
const maximumGraphletHitsCount = 8

// graphletHit is an entry of the index of graphlet hits that is stored
// in an initial lookup result. It associates the hash of the key of
// the tag that would be resolved by the subsequent lookup with the
// object that is stored under that tag.
type graphletHit[TReference any] struct {
	tagKeyHash            [sha256.Size]byte
	lookupResultReference TReference
}

// getGraphletHits extracts the index of graphlet hits from an initial
// lookup result. As the index is merely an optimization, nil is
// returned if it is malformed, causing lookups to fall back to
// resolving tags.
func getGraphletHits[TReference any](initial model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]) []graphletHit[TReference] {
	entries := initial.Message.GetGraphletHits()
	if entries.Len() == 0 || entries.Len() > maximumGraphletHitsCount {
		return nil
	}
	hits := make([]graphletHit[TReference], 0, entries.Len())
	for entry := range entries.Values() {
		tagKeyHash := entry.GetTagKeyHash()
		if len(tagKeyHash) != sha256.Size {
			return nil
		}
		index, err := model_core.GetIndexFromReference(entry.GetLookupResultReference())
		if err != nil {
			return nil
		}
		if len(hits) > 0 && bytes.Compare(hits[len(hits)-1].tagKeyHash[:], tagKeyHash) >= 0 {
			return nil
		}
		hits = append(hits, graphletHit[TReference]{
			tagKeyHash:            *(*[sha256.Size]byte)(tagKeyHash),
			lookupResultReference: initial.OutgoingReferences.GetOutgoingReference(index),
		})
	}
	return hits
}

// findGraphletHit looks up a tag key hash in an index of graphlet
// hits, which is sorted by tag key hash.
func findGraphletHit[TReference any](hits []graphletHit[TReference], tagKeyHash *[sha256.Size]byte) (TReference, bool) {
	if i, ok := sort.Find(len(hits), func(i int) int {
		return bytes.Compare(tagKeyHash[:], hits[i].tagKeyHash[:])
	}); ok {
		return hits[i].lookupResultReference, true
	}
	var badReference TReference
	return badReference, false
}

// addGraphletHit adds an entry to an index of graphlet hits, replacing
// any existing entry having the same tag key hash. The resulting index
// is the set of at most maximumGraphletHitsCount entries having the
// largest tag key hashes. This makes the contents of the index a
// function of the set of hits that were added to it, not of the order
// in which they were added. The returned boolean indicates whether the
// resulting index differs from the existing one.
//
// This only holds if hits are added one at a time. Builders that store
// hits concurrently each add their hit to the index they read, and the
// last one to store the initial lookup result wins. As hits obtained
// from the cache are not stored again, a hit that is lost this way is
// not added later on. The index then contains a subset of the entries
// it would have contained otherwise, which only causes lookups of the
// missing hits to resolve their tags.
func addGraphletHit[TReference object.BasicReference](existing []graphletHit[TReference], hit graphletHit[TReference]) ([]graphletHit[TReference], bool) {
	i, found := sort.Find(len(existing), func(i int) int {
		return bytes.Compare(hit.tagKeyHash[:], existing[i].tagKeyHash[:])
	})
	if found {
		if existing[i].lookupResultReference.GetLocalReference() == hit.lookupResultReference.GetLocalReference() {
			return existing, false
		}
		merged := slices.Clone(existing)
		merged[i] = hit
		return merged, true
	}
	if len(existing) >= maximumGraphletHitsCount && i == 0 {
		// The index is full, and the new entry has the
		// smallest tag key hash.
		return existing, false
	}
	merged := slices.Insert(slices.Clone(existing), i, hit)
	if excess := len(merged) - maximumGraphletHitsCount; excess > 0 {
		merged = merged[excess:]
	}
	return merged, true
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
			ks = rc.getOrCreateKeyStateLocked(keyReference, keyMessageFetcher, internKeyTypeName(key.Message.GetType()))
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

	// Set if the evaluation function was told that a dependency
	// failed, or if it obtained the value of a tainted dependency.
	// The value of the key then cannot be written to the cache.
	tainted bool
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

// getValueState returns the key state and value state of a key on which
// the current key depends. The type URL of the key is returned as well.
//
// If tolerant is set and the dependency failed with an error that may
// be tolerated, the error is returned and the current key is tainted.
// Otherwise the failure is recorded in the environment, causing the
// current key to fail.
func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getValueState(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], tolerant bool) (*KeyState[TReference, TMetadata], valueState[TReference, TMetadata], string, error) {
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

	ks := rc.getOrCreateKeyStateLocked(keyReference, keyMessageFetcher, internKeyTypeName(key.Message.GetType()))
	vs := ks.valueState
	if !vs.isEvaluated() {
		e.missingDependencies[ks] = struct{}{}
		return nil, nil, "", nil
	}
	rc.recordConsumedDependencyLocked(e.keyState, ks)
	if err := vs.getError(); err != nil {
		// In case of failures we always assume that the
		// dependency is variable. This is done to ensure that
		// the evaluation results always contain all keys
		// leading up to the failure.
		e.directVariableDependencies[ks] = struct{}{}
		nestedErr := NestedError[TReference, TMetadata]{
			KeyState: ks,
			Err:      err,
		}
		if tolerant && rc.keepGoing && isToleratedError[TReference, TMetadata](err) {
			e.tainted = true
			return nil, nil, "", nestedErr
		}
		e.setError(nestedErr)
		return nil, nil, "", nil
	}
	if vs.isVariableDependency() {
		e.directVariableDependencies[ks] = struct{}{}
		if _, ok := vs.(*taintedValueState[TReference, TMetadata]); ok {
			e.tainted = true
		}
	}
	return ks, vs, internKeyTypeName(key.Message.GetType()), nil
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
	value, _ := e.getValue(patchedKey, valueUnmarshaler, false)
	return value
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) GetValueTolerantly(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], valueUnmarshaler model_core.Unmarshaler[any]) (model_core.TopLevelMessage[any, TReference], error) {
	return e.getValue(patchedKey, valueUnmarshaler, true)
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getValue(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata], valueUnmarshaler model_core.Unmarshaler[any], tolerant bool) (model_core.TopLevelMessage[any, TReference], error) {
	ks, vs, _, errTolerated := e.getValueState(patchedKey, tolerant)
	if vs == nil {
		return model_core.TopLevelMessage[any, TReference]{}, errTolerated
	}
	marshaledValue, err := vs.getValue(e.context, e.computer)
	if err != nil {
		e.setError(err)
		return model_core.TopLevelMessage[any, TReference]{}, nil
	}
	value, err := valueUnmarshaler.Unmarshal(marshaledValue.Message, marshaledValue.OutgoingReferences.GetDegree())
	if err != nil {
		e.setDependencyError(ks, err)
		return model_core.TopLevelMessage[any, TReference]{}, nil
	}
	return model_core.NewTopLevelMessage(value, marshaledValue.OutgoingReferences), nil
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) TolerateError(err error) error {
	if errors.Is(err, ErrMissingDependency) {
		panic("missing dependencies cannot be tolerated, as they are not failures")
	}
	if e.computer.keepGoing && isToleratedError[TReference, TMetadata](err) {
		return nil
	}
	return err
}

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) GetObject(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata]) (any, bool) {
	ks, vs, keyTypeName, _ := e.getValueState(patchedKey, false)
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

// nestableKeyStatesHeap is a binary heap of keys that have been
// evaluated, sorted by the references of their DependenciesHashRecord
// messages. Keys having the largest and deepest values are returned
// first.
type nestableKeyStatesHeap[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	ds.Slice[*KeyState[TReference, TMetadata]]
}

func (h nestableKeyStatesHeap[TReference, TMetadata]) Less(i, j int) bool {
	return h.Slice[i].valueState.getDependenciesHashRecordReference().CompareByHeight(h.Slice[j].valueState.getDependenciesHashRecordReference()) > 0
}

// compareKeyStatesByHeight compares two keys by the references of their
// DependenciesHashRecord messages.
func compareKeyStatesByHeight[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](a, b *KeyState[TReference, TMetadata]) int {
	return a.valueState.getDependenciesHashRecordReference().CompareByHeight(b.valueState.getDependenciesHashRecordReference())
}

// computeSettledDependencies computes the settled dependencies of a
// key, given its hoisted dependencies.
//
// The hoisted dependencies of a key may contain ones that come after
// the key itself when comparing the references of their
// DependenciesHashRecord messages. This happens if nesting
// them would have caused the key to have too many hoisted dependencies.
// If a parent were to nest the key, it would end up hoisting
// dependencies that are worse than the key it nested.
//
// The settled dependencies of a key are the ones that are obtained by
// taking the key's hoisted dependencies, and repeatedly replacing all
// dependencies that come after the key by their settled dependencies.
// As a result, all of them come before the key. Because any dependency
// that comes after the key also comes after any parent that is
// permitted to nest the key, the outcome does not depend on the parent.
// This means it can be computed once.
//
// Nil is returned if the key cannot be settled, meaning that parents
// must always hoist it. This is the case if:
//
//   - A dependency is encountered that is overridden and comes after
//     the key. As overridden keys cannot be nested, nesting the key
//     would unavoidably cause the parent to depend on a key that is
//     worse. This is typically the case for keys that extract a small
//     value from a large input of the build.
//
//   - A dependency is encountered that cannot be settled itself.
//
//   - A dependency is encountered that is part of the frontier and
//     comes after the key. Keys that are part of the frontier are
//     never nested, so they cannot be replaced by their settled
//     dependencies either.
//
//   - Settling requires replacing more dependencies than the maximum
//     number of hoisted dependencies, or yields more dependencies than
//     that. This bounds the amount of work and memory needed per key.
//
// As this requires access to the value states of the dependencies,
// this function must be called with the RecursiveComputer's lock held.
func computeSettledDependencies[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](dependenciesHashRecordReference object.LocalReference, hoistedVariableDependencies []*KeyState[TReference, TMetadata], maximumHoistedDependenciesCount int) []*KeyState[TReference, TMetadata] {
	settledVariableDependencies := map[*KeyState[TReference, TMetadata]]struct{}{}
	replacedVariableDependencies := map[*KeyState[TReference, TMetadata]]struct{}{}
	pendingVariableDependencies := slices.Clone(hoistedVariableDependencies)
	for len(pendingVariableDependencies) > 0 {
		ksDep := pendingVariableDependencies[len(pendingVariableDependencies)-1]
		pendingVariableDependencies = pendingVariableDependencies[:len(pendingVariableDependencies)-1]
		if _, ok := settledVariableDependencies[ksDep]; ok {
			continue
		}
		if _, ok := replacedVariableDependencies[ksDep]; ok {
			continue
		}
		if !ksDep.valueState.isEvaluated() {
			// The dependency was invalidated after its value
			// was consumed. The key is evaluated again.
			return nil
		}
		switch c := ksDep.valueState.getDependenciesHashRecordReference().CompareByHeight(dependenciesHashRecordReference); {
		case c < 0:
			settledVariableDependencies[ksDep] = struct{}{}
		case c > 0:
			if ksDep.valueState.isOverridden() || ksDep.isAlwaysHoisted() {
				// PROTOTYPE: keys that are part of the
				// frontier, or that are never cached and
				// placed hoisted, are treated like
				// overridden keys. They are never
				// replaced by their settled dependencies.
				return nil
			}
			settledDependencies := ksDep.valueState.getSettledDependencies()
			if settledDependencies == nil || len(replacedVariableDependencies) >= maximumHoistedDependenciesCount {
				return nil
			}
			replacedVariableDependencies[ksDep] = struct{}{}
			pendingVariableDependencies = append(pendingVariableDependencies, settledDependencies...)
		default:
			// Cyclic dependency on the key itself.
		}
	}
	if len(replacedVariableDependencies) == 0 {
		// All hoisted dependencies already come before the
		// key. There is no need to store a separate list.
		return hoistedVariableDependencies
	}
	if len(settledVariableDependencies) > max(maximumHoistedDependenciesCount, 1) {
		return nil
	}
	return sortedKeyStates(settledVariableDependencies)
}

// variableDependenciesGatherer can be used to compute the hoisted and
// nested variable dependencies of a graphlet. In other words, it
// implements a strategy for determining which dependencies are stored
// above or below a given key.
//
// Dependencies are ordered by comparing the references of their
// DependenciesHashRecord messages using
// object.LocalReference.CompareByHeight(). This means that they are
// ordered by the height and maximum total parents size of their
// values, followed by the degree and size of their values. The hash
// acts as a tie breaker. Small and shallow values are less likely to change
// than large and deep ones, and changes to them are more likely to be
// relevant. Looking up graphlets by such values therefore yields
// higher cache hit rates. The goal is thus to end up with a set of
// hoisted dependencies whose values are as small and shallow as
// possible.
//
// Initially, all direct variable dependencies of the key are hoisted.
// Nesting a hoisted dependency replaces it by its settled dependencies
// (see computeSettledDependencies()), all of which come before it
// along the order described above. Dependencies are nested if all of
// the following conditions hold:
//
//   - The dependency comes after the key to which the graphlet belongs
//     along the order described above. As this is a total order,
//     graphlets are guaranteed not to nest each other cyclically.
//
//   - The dependency is not a key that is overridden. As those are
//     inputs of the build that don't have any dependencies of their
//     own, nesting them would cause cache lookups for the graphlet to
//     no longer depend on their values.
//
//   - The dependency can be settled.
//
//   - Nesting the dependency should not cause the number of hoisted
//     dependencies of the graphlet to exceed a configured maximum,
//     unless it does not cause the number to grow. This bounds the
//     amount of data that needs to be stored per graphlet, and the
//     number of keys whose values need to be known to perform a cache
//     lookup.
//
// Dependencies are considered largest and deepest values first. As
// nesting a dependency only yields ones that come before it, each
// dependency is considered exactly once. If the maximum prevents some
// of them from being nested, the ones having the smallest and
// shallowest values are thus the ones that were not replaced by
// something else.
//
// The nested variable dependencies differ from the hoisted variable
// dependencies in that these are only needed when actually constructing
// the graphlet of the current key. The hoisted variable dependencies
// need to be tracked in the value state permanently, as those are also
// used when constructing graphlets for parents.
type variableDependenciesGatherer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyState                        *KeyState[TReference, TMetadata]
	dependenciesHashRecordReference object.LocalReference
	maximumHoistedDependenciesCount int
	hoistedVariableDependencies     map[*KeyState[TReference, TMetadata]]struct{}
	nestedVariableDependencies      map[*KeyState[TReference, TMetadata]]struct{}
	nestableVariableDependencies    nestableKeyStatesHeap[TReference, TMetadata]
	// Set if a dependency was invalidated after its value was
	// consumed. The outcome of the evaluation is then discarded.
	dependencyInvalidated bool
}

// newVariableDependenciesGatherer creates a variableDependenciesGatherer
// for the graphlet belonging to a given key, whose
// DependenciesHashRecord message has a given reference. The maximum
// number of hoisted dependencies may be exceeded if the key has more
// direct dependencies that cannot be nested.
func newVariableDependenciesGatherer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ks *KeyState[TReference, TMetadata], dependenciesHashRecordReference object.LocalReference, maximumHoistedDependenciesCount int) *variableDependenciesGatherer[TReference, TMetadata] {
	return &variableDependenciesGatherer[TReference, TMetadata]{
		keyState:                        ks,
		dependenciesHashRecordReference: dependenciesHashRecordReference,
		maximumHoistedDependenciesCount: maximumHoistedDependenciesCount,
		hoistedVariableDependencies:     map[*KeyState[TReference, TMetadata]]struct{}{},
		nestedVariableDependencies:      map[*KeyState[TReference, TMetadata]]struct{}{},
	}
}

// isNew returns whether a dependency is neither hoisted nor nested.
func (g *variableDependenciesGatherer[TReference, TMetadata]) isNew(ksDep *KeyState[TReference, TMetadata]) bool {
	if ksDep == g.keyState {
		// Cyclic dependency. Neither hoist nor nest it, as
		// storing it once is enough.
		return false
	}
	if _, ok := g.hoistedVariableDependencies[ksDep]; ok {
		return false
	}
	_, ok := g.nestedVariableDependencies[ksDep]
	return !ok
}

// hoistDependency hoists a dependency that is neither hoisted nor
// nested, and queues it if it is eligible for nesting.
func (g *variableDependenciesGatherer[TReference, TMetadata]) hoistDependency(ksDep *KeyState[TReference, TMetadata]) {
	g.hoistedVariableDependencies[ksDep] = struct{}{}
	if !ksDep.valueState.isEvaluated() {
		// The dependency was invalidated after its value was
		// consumed, meaning its value can no longer be compared.
		g.dependencyInvalidated = true
		return
	}
	if ksDep.isAlwaysNested() ||
		(!ksDep.valueState.isOverridden() &&
			!ksDep.isAlwaysHoisted() &&
			ksDep.valueState.getDependenciesHashRecordReference().CompareByHeight(g.dependenciesHashRecordReference) > 0 &&
			ksDep.valueState.getSettledDependencies() != nil) {
		heap.Push(&g.nestableVariableDependencies, ksDep)
	}
}

// isHoisted returns whether a dependency is currently hoisted.
func (g *variableDependenciesGatherer[TReference, TMetadata]) isHoisted(ksDep *KeyState[TReference, TMetadata]) bool {
	_, ok := g.hoistedVariableDependencies[ksDep]
	return ok
}

// nestDependency nests a hoisted dependency, replacing it by its
// settled dependencies. All dependencies that had to be replaced to
// settle it are nested as well.
func (g *variableDependenciesGatherer[TReference, TMetadata]) nestDependency(ksDep *KeyState[TReference, TMetadata]) {
	delete(g.hoistedVariableDependencies, ksDep)
	g.nestedVariableDependencies[ksDep] = struct{}{}
	pendingVariableDependencies := []*KeyState[TReference, TMetadata]{ksDep}
	for len(pendingVariableDependencies) > 0 {
		ksNested := pendingVariableDependencies[len(pendingVariableDependencies)-1]
		pendingVariableDependencies = pendingVariableDependencies[:len(pendingVariableDependencies)-1]
		for _, ksHoisted := range ksNested.valueState.getHoistedDependencies() {
			if g.isNew(ksHoisted) {
				// PROTOTYPE: keys that are part of the
				// frontier are never nested. As the
				// dependency was settled, this should
				// not occur. Check it nonetheless, so
				// that the frontier does not depend on
				// the settling rules.
				//
				// Keys that are never cached and placed
				// nested are always nested, even if they
				// cannot be settled. Their dependencies
				// are then walked in turn, but keys that
				// are overridden are never nested.
				if ksHoisted.valueState.isEvaluated() &&
					!ksHoisted.valueState.isOverridden() &&
					(ksHoisted.isAlwaysNested() || (compareKeyStatesByHeight(ksHoisted, ksDep) > 0 && !ksHoisted.isAlwaysHoisted())) {
					g.nestedVariableDependencies[ksHoisted] = struct{}{}
					pendingVariableDependencies = append(pendingVariableDependencies, ksHoisted)
				} else {
					g.hoistDependency(ksHoisted)
				}
			}
		}
	}
}

// gatherDependencies gathers variable dependencies that should either
// be hoisted or nested, given the direct variable dependencies of a
// key. As this requires access to the value states of the dependencies,
// this method must be called with the RecursiveComputer's lock held.
func (g *variableDependenciesGatherer[TReference, TMetadata]) gatherDependencies(directVariableDependencies []*KeyState[TReference, TMetadata]) {
	for _, ksDep := range directVariableDependencies {
		if g.isNew(ksDep) {
			g.hoistDependency(ksDep)
		}
	}
	for g.nestableVariableDependencies.Len() > 0 {
		ksDep := heap.Pop(&g.nestableVariableDependencies).(*KeyState[TReference, TMetadata])
		if ksDep.isAlwaysNested() {
			// Keys that are never cached have no cache
			// entries of their own. Nest them regardless of
			// the number of hoisted dependencies, so that
			// lookups of the graphlet never need their
			// values.
			if g.isHoisted(ksDep) {
				g.nestDependency(ksDep)
			}
			continue
		}

		// Determine how many hoisted dependencies the graphlet
		// would have if the dependency were nested. This may be
		// an overestimation if some of the dependencies that
		// need to be replaced to settle it are already hoisted.
		currentCount := len(g.hoistedVariableDependencies)
		newCount := currentCount - 1
		for _, ksSettled := range ksDep.valueState.getSettledDependencies() {
			if g.isNew(ksSettled) {
				newCount++
			}
		}

		if newCount <= g.maximumHoistedDependenciesCount || newCount <= currentCount {
			g.nestDependency(ksDep)
		}
	}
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
	// Gathering dependencies requires access to the value states
	// of other keys, which may be replaced concurrently.
	variableDependencyValueState := rc.newVariableDependencyValueState(ks.keyReference, value)
	gatherer := newVariableDependenciesGatherer(ks, variableDependencyValueState.dependenciesHashRecordReference, rc.maximumHoistedDependenciesCount)
	rc.lock.RLock()
	gatherer.gatherDependencies(directVariableDependencies)
	hoistedVariableDependencies := sortedKeyStates(gatherer.hoistedVariableDependencies)
	var settledVariableDependencies []*KeyState[TReference, TMetadata]
	if !gatherer.dependencyInvalidated {
		settledVariableDependencies = computeSettledDependencies(variableDependencyValueState.dependenciesHashRecordReference, hoistedVariableDependencies, rc.maximumHoistedDependenciesCount)
	}
	rc.lock.RUnlock()
	if len(hoistedVariableDependencies) == 0 && !gatherer.dependencyInvalidated {
		// Keys that consumed the value of an invalidated key
		// are invalidated as well, causing the evaluation to
		// be discarded.
		panic("key does not have any hoisted variable dependencies")
	}

	return &variableDependenciesComputedValueState[TReference, TMetadata]{
		variableDependencyValueState: variableDependencyValueState,
		computedValueState: computedValueState[TReference, TMetadata]{
			value: value,
		},
		directVariableDependencies:  directVariableDependencies,
		hoistedVariableDependencies: hoistedVariableDependencies,
		settledVariableDependencies: settledVariableDependencies,
	}
}

type keyStateList[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	head  KeyState[TReference, TMetadata]
	count uint64
	// PROTOTYPE: the highest value count has had.
	peakCount uint64
}

func (ksl *keyStateList[TReference, TMetadata]) init() {
	ksl.head.previousKey = &ksl.head
	ksl.head.nextKey = &ksl.head
}

func (ksl *keyStateList[TReference, TMetadata]) empty() bool {
	return ksl.head.nextKey == &ksl.head
}

func (ksl *keyStateList[TReference, TMetadata]) popFirst() *KeyState[TReference, TMetadata] {
	ks := ksl.head.nextKey
	ksl.remove(ks)
	return ks
}

func (ksl *keyStateList[TReference, TMetadata]) pushFirst(ks *KeyState[TReference, TMetadata]) {
	if ks.previousKey != nil || ks.nextKey != nil {
		panic("element is already in a list")
	}

	ks.previousKey = &ksl.head
	ks.nextKey = ksl.head.nextKey
	ks.previousKey.nextKey = ks
	ks.nextKey.previousKey = ks
	ks.list = ksl
	ksl.count++
	ksl.peakCount = max(ksl.peakCount, ksl.count)
}

func (ksl *keyStateList[TReference, TMetadata]) pushLast(ks *KeyState[TReference, TMetadata]) {
	if ks.previousKey != nil || ks.nextKey != nil {
		panic("element is already in a list")
	}

	ks.previousKey = ksl.head.previousKey
	ks.nextKey = &ksl.head
	ks.previousKey.nextKey = ks
	ks.nextKey.previousKey = ks
	ks.list = ksl
	ksl.count++
	ksl.peakCount = max(ksl.peakCount, ksl.count)
}

func (ksl *keyStateList[TReference, TMetadata]) remove(ks *KeyState[TReference, TMetadata]) {
	if ksl.count == 0 {
		panic("invalid list element count")
	}

	ks.previousKey.nextKey = ks.nextKey
	ks.nextKey.previousKey = ks.previousKey
	ks.previousKey = nil
	ks.nextKey = nil
	ks.list = nil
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
	// Keys that are overridden are created without a message
	// fetcher. It is set with the RecursiveComputer's lock held
	// when the key is first requested as a dependency, which is
	// before any code that reads it can obtain the KeyState.
	keyMessageFetcher messageFetcher[TReference, TMetadata]
	// PROTOTYPE: properties of the key that pertain to the frontier.
	frontierKeyState[TReference, TMetadata]
	// How the key is placed in the graphlets of its parents if its
	// type is never cached, or NeverCachedDisabled if it is cached.
	neverCachedPlacement NeverCachedPlacement

	// Pointers to siblings in the keyStateList, and the list
	// itself.
	previousKey *KeyState[TReference, TMetadata]
	nextKey     *KeyState[TReference, TMetadata]
	list        *keyStateList[TReference, TMetadata]

	// The number of keys on which this key depends that have not
	// been computed yet. Keys may not be queued if this field is
	// non-zero.
	blockedCount uint

	// If this key has not been evaluated, this field contains the
	// list of other keys whose execution currently is blocked on
	// the value of this key.
	blocking []*KeyState[TReference, TMetadata]

	evaluationQueue  *RecursiveComputerEvaluationQueue[TReference, TMetadata]
	cacheLookupQueue *RecursiveComputerEvaluationQueue[TReference, TMetadata]
	evaluatedWait    chan struct{}
	valueState       valueState[TReference, TMetadata]
	// PROTOTYPE: whether the key is evaluated by this
	// RecursiveComputer, even if it is a unit of fan-out that the
	// FanOutRouter would delegate.
	evaluateLocally bool

	// The object derived from the value, if requested. It is
	// stored here instead of in valueState, as the value state is
	// replaced when values are marshaled and uploaded.
	object atomic.Pointer[any]

	firstEvaluationStart   time.Time
	currentEvaluationStart time.Time
	restarts               uint32

	// Whether the key is settled, meaning that its value is known
	// to be the one stored in the cache, and all keys whose values
	// it consumed are settled as well. Settled keys are never
	// invalidated.
	settled atomic.Bool
	// Incremented every time the key is invalidated. This allows
	// references to the key that were recorded before it was
	// invalidated to be ignored. It is atomic, so that contexts
	// used to write tags can be checked without holding the
	// RecursiveComputer's lock.
	generation atomic.Uint32
	// Whether the key was invalidated during this build, because
	// another build stored a different value for it in the cache.
	adopted bool
	// Whether the key was invalidated during this build, either
	// because it adopted a value or because it consumed the value
	// of a key that was invalidated.
	invalidated bool
	// State that is only tracked while the key has been evaluated,
	// but is not settled yet.
	unsettled atomic.Pointer[keyUnsettledState[TReference, TMetadata]]
	// Keys that are not settled whose values were consumed by the
	// current evaluation of this key, and their generation at the
	// time they were consumed. It may contain duplicates.
	consumedDependencies []keyStateGeneration[TReference, TMetadata]
	// Whether consumedDependencies contains values hashed by a
	// cache lookup that yielded a miss, which need to be retained
	// until the key is evaluated.
	consumedDependenciesCarried bool
	// Storage for consumedDependencies, so that keys that consume
	// few values that are not settled don't need a separate
	// allocation.
	consumedDependenciesStorage [2]keyStateGeneration[TReference, TMetadata]

	// The progress that the evaluation function reported most
	// recently while evaluating the key. This field is cleared when
	// the evaluation function returns.
	progress []byte
}

// keyUnsettledState contains the state of a generation of a key that
// has been evaluated, but is not settled yet.
type keyUnsettledState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	computer   *RecursiveComputer[TReference, TMetadata]
	keyState   *KeyState[TReference, TMetadata]
	generation uint32
	// If set, the value of the key is known to be stored (e.g.,
	// because it was obtained from the cache). Otherwise, the key
	// is only settled after its tags are written, and the cache has
	// confirmed that it kept them.
	valueIsStored bool
	// Whether the value of the key records a success or a failure.
	valueClass ValueClass

	// The number of keys whose values were consumed that are not
	// settled. Tags of the key are written once it reaches zero.
	unsettledDependenciesCount atomic.Int64
	// The number of result tags of the key for which the cache has
	// not confirmed that it kept them.
	pendingResultTagsCount atomic.Int64

	// The context that is used to write the tags of the key.
	uploadContext keyGenerationContext[TReference, TMetadata]

	lock sync.Mutex
	// Fields below are protected by lock.
	settled        bool
	dead           bool
	uploadFinished bool
	held           bool
	// Whether a loss of one of the result tags of the key has
	// been handled. A key may lose multiple result tags, but only
	// adopts the value of another build once.
	lossHandled bool
	// Whether a flake has been recorded for this generation of the
	// key.
	flakeRecorded bool
	// Keys that consumed the value of this key while it was not
	// settled. They are counted down once this key is settled, and
	// are invalidated if this key is invalidated.
	consumers   []*keyUnsettledState[TReference, TMetadata]
	settledWait chan struct{}
	// Tags of the key that were collected while uploading it.
	tagWrites []tagWrite[TReference, TMetadata]

	// Storage for the slices above, so that keys having few
	// consumers or tags don't need separate allocations.
	consumersStorage [4]*keyUnsettledState[TReference, TMetadata]
	tagWritesStorage [3]tagWrite[TReference, TMetadata]
}

// keyStateGeneration is a reference to a specific generation of a key.
type keyStateGeneration[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyState   *KeyState[TReference, TMetadata]
	generation uint32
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
// This function must be called with the RecursiveComputer's lock held,
// and may only be called against dependencies that have been evaluated
// successfully and are variable.
func computeDependenciesHash[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](dependencies []*KeyState[TReference, TMetadata]) [sha256.Size]byte {
	hasher := sha256.New()
	for _, ksDep := range dependencies {
		hasher.Write(ksDep.valueState.getDependenciesHashRecordReference().GetRawReference())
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
	// getSettledDependencies returns the dependencies by which
	// this key is replaced if a parent nests it into its graphlet
	// (see computeSettledDependencies()). Nil is returned if the
	// key cannot be nested.
	getSettledDependencies() []*KeyState[TReference, TMetadata]

	// Get a reference of a DependenciesHashRecord message
	// containing the key and value. This reference is necessary
	// when performing cache lookups for keys that depend on this
	// one. It is also used to determine whether this key is hoisted
	// or nested by keys that depend on it.
	getDependenciesHashRecordReference() object.LocalReference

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

func (computingValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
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

func (earlyFailedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not evaluated successfully")
}

func (vs *earlyFailedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (earlyFailedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (earlyFailedValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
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

func (evaluationFailedValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// taintedValueState is the value state of a key whose evaluation
// function was told that one of its dependencies failed, or that
// obtained the value of a tainted key. Such values are not written to
// the cache. The dependencies that were recorded don't determine the
// value, as a failed key has no value to look up an entry with. If such
// an entry were written, it would still be used after the failure is
// fixed.
type taintedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]
	computedValueState[TReference, TMetadata]

	directVariableDependencies []*KeyState[TReference, TMetadata]
	// The direct variable dependencies that were evaluated
	// successfully and are not tainted. Only these have values by
	// which they can be ordered, meaning that only these can be
	// nested. The others are always hoisted.
	orderableVariableDependencies []*KeyState[TReference, TMetadata]
	hoistedVariableDependencies   []*KeyState[TReference, TMetadata]
}

func (rc *RecursiveComputer[TReference, TMetadata]) newTaintedValueState(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) *taintedValueState[TReference, TMetadata] {
	variableDependencyValueState := rc.newVariableDependencyValueState(ks.keyReference, value)
	gatherer := newVariableDependenciesGatherer(ks, variableDependencyValueState.dependenciesHashRecordReference, rc.maximumHoistedDependenciesCount)
	var orderableVariableDependencies []*KeyState[TReference, TMetadata]
	rc.lock.RLock()
	for _, ksDep := range directVariableDependencies {
		if vsDep := ksDep.valueState; vsDep.getError() != nil || isTainted(vsDep) {
			gatherer.hoistedVariableDependencies[ksDep] = struct{}{}
		} else {
			orderableVariableDependencies = append(orderableVariableDependencies, ksDep)
		}
	}
	gatherer.gatherDependencies(orderableVariableDependencies)
	rc.lock.RUnlock()
	return &taintedValueState[TReference, TMetadata]{
		variableDependencyValueState: variableDependencyValueState,
		computedValueState: computedValueState[TReference, TMetadata]{
			value: value,
		},
		directVariableDependencies:    directVariableDependencies,
		orderableVariableDependencies: orderableVariableDependencies,
		hoistedVariableDependencies:   sortedKeyStates(gatherer.hoistedVariableDependencies),
	}
}

// isTainted returns whether the value of a key is tainted, meaning that
// it may not be used to look up cache entries of keys that depend on
// it.
func isTainted[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](vs valueState[TReference, TMetadata]) bool {
	_, ok := vs.(*taintedValueState[TReference, TMetadata])
	return ok
}

func (vs *taintedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

func (vs *taintedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// The graphlet is only needed to return the value to the
	// client, as it is never written to the cache.
	gatherer := newVariableDependenciesGatherer(ks, vs.dependenciesHashRecordReference, rc.maximumHoistedDependenciesCount)
	rc.lock.RLock()
	gatherer.gatherDependencies(vs.orderableVariableDependencies)
	rc.lock.RUnlock()
	dependencyEvaluations, err := rc.getEvaluationsForSortedList(ctx, sortedKeyStates(gatherer.nestedVariableDependencies))
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	patchedGraphlet, err := rc.buildGraphlet(ctx, vs.value, vs.directVariableDependencies, dependencyEvaluations)
	if err != nil {
		return vs, model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return vs, model_core.Unpatch(rc.objectManager, model_core.BuildPatched(patchedGraphlet)).Decay(), nil
}

func (vs *taintedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

func (taintedValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	// Tainted keys are never nested, as they are never stored.
	return nil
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

func (noDependenciesValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (noDependenciesValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("key cannot be used as a dependency, as its value is not variable")
}

func (noDependenciesValueState[TReference, TMetadata]) isVariableDependency() bool {
	return false
}

type variableDependencyValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	dependenciesHashRecordReference object.LocalReference
}

func (vs *variableDependencyValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	return vs.dependenciesHashRecordReference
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
	settledVariableDependencies []*KeyState[TReference, TMetadata]

	// If set, the value was obtained from a cache entry having the
	// same set of direct variable dependencies. This means that
	// there is no need to upload it to the cache once more.
	valueIsCached bool
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return vs.settledVariableDependencies
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) buildGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) (variableDependenciesMarshaledValueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// Attach evaluations of direct and transitive dependencies that
	// did not get hoisted to the parent.
	gatherer := newVariableDependenciesGatherer(ks, vs.dependenciesHashRecordReference, rc.maximumHoistedDependenciesCount)
	rc.lock.RLock()
	gatherer.gatherDependencies(vs.directVariableDependencies)
	rc.lock.RUnlock()
	nestedVariableDependencies := sortedKeyStates(gatherer.nestedVariableDependencies)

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
		settledVariableDependencies:  vs.settledVariableDependencies,
		directVariableDependencies:   vs.directVariableDependencies,
		valueIsCached:                vs.valueIsCached,
	}, graphlet, nil
}

type variableDependenciesMarshaledValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	graphlet                    model_core.Message[model_evaluation_pb.GraphletView, TReference]
	hoistedVariableDependencies []*KeyState[TReference, TMetadata]
	settledVariableDependencies []*KeyState[TReference, TMetadata]
	directVariableDependencies  []*KeyState[TReference, TMetadata]
	valueIsCached               bool
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return vs.settledVariableDependencies
}

type initialValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]
}

// newInitialValueState returns the value state of a key that has not
// been evaluated yet. Keys that are never cached are computed without
// performing any cache lookups.
func newInitialValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ks *KeyState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	if ks.isNeverCached() {
		return &computingValueState[TReference, TMetadata]{}
	}
	return initialValueState[TReference, TMetadata]{}
}

func (initialValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	// PROTOTYPE: keys having deep entries first attempt to obtain
	// a hit on those, coarse to fine.
	if len(rc.getDeepStopSets(ks)) > 0 {
		return (&deepLookingUpValueState[TReference, TMetadata]{}).evaluate(ctx, rc, ks)
	}
	return evaluateInitialLookup(ctx, rc, ks /* bypassTagCache = */, false)
}

// evaluateInitialLookup performs the initial cache lookup of a key.
//
// If the initial lookup result is served from a tag resolver that
// caches results, it may be outdated. This is harmless if it leads to
// a hit, as hits are keyed by the values of all of their dependencies.
// If it leads to a miss, lookingUpValueState calls this function once
// more with bypassTagCache set, so that the lookup is repeated using
// the initial lookup result that is present in storage.
func evaluateInitialLookup[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], bypassTagCache bool) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: newEvaluatorError(err),
		}, nil
	}
	rootLookupResult, rootLookupResultReference, found, initialServedFromTagCache, err := rc.readLookupResultWithCacheControl(ctx, rootTagKeyHash, tag.CacheControl{Bypass: bypassTagCache})
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: newEvaluatorError(err),
		}, nil
	}
	if !found {
		return &computingValueState[TReference, TMetadata]{}, nil
	}

	switch rootLookupResult.Message.WhichResult() {
	case model_evaluation_cache_pb.LookupResult_Initial_case:
		// Start off by attempting to obtain a cache hit on the
		// graphlet. Retain the expected direct dependencies of
		// the key, so that we can fall back to obtaining a
		// cache hit on the value.
		initial := model_core.Nested(rootLookupResult, rootLookupResult.Message.GetInitial())
		graphletVariableDependencyKeys, err := spill.GetList(ctx, rc.lookupResultInitialReader, initial, model_evaluation_cache_pb.LookupResult_InitialView.GetGraphletVariableDependencyKeys)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: newEvaluatorError(err),
			}, nil
		}
		dependencies, ok, err := rc.resolveCachedKeys(ctx, graphletVariableDependencyKeys)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: newEvaluatorError(err),
			}, nil
		}
		valueVariableDependencyKeys, err := spill.GetList(ctx, rc.lookupResultInitialReader, initial, model_evaluation_cache_pb.LookupResult_InitialView.GetValueVariableDependencyKeys)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: newEvaluatorError(err),
			}, nil
		}
		if !ok {
			// Malformed list of graphlet dependencies.
			// Attempt a lookup of the value instead.
			return (&lookingUpValueState[TReference, TMetadata]{
				scope:                       model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET,
				valueVariableDependencyKeys: valueVariableDependencyKeys,
				initialServedFromTagCache:   initialServedFromTagCache,
			}).fallBackToValueLookup(ctx, rc, ks)
		}
		return (&lookingUpValueState[TReference, TMetadata]{
			scope:                       model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET,
			dependencies:                dependencies,
			valueVariableDependencyKeys: valueVariableDependencyKeys,
			graphletHits:                getGraphletHits(initial),
			initialServedFromTagCache:   initialServedFromTagCache,
		}).evaluate(ctx, rc, ks)
	case model_evaluation_cache_pb.LookupResult_HitValue_case:
		// It turns out the current key does not have any
		// dependencies. This means that the initial lookup
		// returned a value immediately.
		return &noDependenciesUploadedValueState[TReference, TMetadata]{
			hitValueLookupResultReference: rootLookupResultReference,
		}, nil
	default:
		// Malformed cache entry.
		return &computingValueState[TReference, TMetadata]{}, nil
	}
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
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (initialValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (initialValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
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
	scope model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_Scope

	// Dependencies gathered for the current scope up to this point,
	// sorted by key reference.
	dependencies []*KeyState[TReference, TMetadata]

	// If the graphlet is being looked up, the keys of the direct
	// dependencies of the key that should be used to perform a
	// lookup of the value in case the graphlet cannot be found.
	valueVariableDependencyKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference]

	// If the graphlet is being looked up and no lookup result
	// returning missing dependencies has been processed yet, the
	// index of graphlet hits that was stored in the initial lookup
	// result. If the tag that needs to be resolved is contained in
	// the index, the lookup result can be read directly.
	graphletHits []graphletHit[TReference]

	// Whether the initial lookup result was served from a tag
	// resolver that caches results. If so, it may be outdated,
	// meaning that a miss needs to be confirmed by repeating the
	// lookup against storage.
	initialServedFromTagCache bool
}

func (vs *lookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	dependencies := vs.dependencies
	graphletHits := vs.graphletHits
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
			} else if vsDep.getError() != nil || !vsDep.isVariableDependency() || isTainted(vsDep) {
				// Failed dependencies have no value to
				// look up an entry with. Tainted ones have
				// a value that merely reflects that some
				// key failed. Compute the key, so that its
				// evaluation function may tolerate the
				// failure, and the key gets tainted.
				usable = false
				break
			}
		}
		if usable && len(unevaluatedDependencies) == 0 {
			dependenciesHash = computeDependenciesHash(dependencies)
			for _, ksDep := range dependencies {
				rc.recordConsumedDependencyLocked(ks, ksDep)
			}
		}
		rc.lock.RUnlock()
		if !usable {
			return vs.fallBackToValueLookup(ctx, rc, ks)
		}
		if len(unevaluatedDependencies) > 0 {
			return &lookingUpValueState[TReference, TMetadata]{
				scope:                       vs.scope,
				dependencies:                dependencies,
				valueVariableDependencyKeys: vs.valueVariableDependencyKeys,
				graphletHits:                graphletHits,
				initialServedFromTagCache:   vs.initialServedFromTagCache,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, (&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).SetScope(vs.scope).SetDependenciesHash(dependenciesHash[:]))
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: newEvaluatorError(err),
			}, nil
		}

		// If the initial lookup result's index of graphlet hits
		// contains the tag, read the lookup result directly.
		// The object is kept alive by the initial tag, and the
		// tag key hash provides its decoding parameters. Fall
		// back to resolving the tag if this fails for whatever
		// reason, or if the object does not contain a graphlet.
		var lookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]
		var lookupResultReference model_core.Decodable[TReference]
		found := false
		if indexedReference, ok := findGraphletHit(graphletHits, &tagKeyHash.Value); ok {
			indexedLookupResultReference := model_core.CopyDecodable(tagKeyHash, indexedReference)
			if indexedLookupResult, err := rc.lookupResultReader.ReadObject(ctx, indexedLookupResultReference); err == nil && indexedLookupResult.Message.WhichResult() == model_evaluation_cache_pb.LookupResult_HitGraphlet_case {
				lookupResult, lookupResultReference, found = indexedLookupResult, indexedLookupResultReference, true
				graphletHitIndexLookupsHit.Inc()
			} else if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: newEvaluatorError(util.StatusFromContext(ctx)),
				}, nil
			}
		}
		if !found && graphletHits != nil {
			graphletHitIndexLookupsMiss.Inc()
		}
		graphletHits = nil
		if !found {
			lookupResult, lookupResultReference, found, err = rc.readLookupResult(ctx, tagKeyHash)
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: newEvaluatorError(err),
				}, nil
			}
			if !found {
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
		}

		switch lookupResult.Message.WhichResult() {
		case model_evaluation_cache_pb.LookupResult_HitGraphlet_case:
			if vs.scope != model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET {
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
			evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(lookupResult, lookupResult.Message.GetHitGraphlet()))
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: newEvaluatorError(err),
				}, nil
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
			if err != nil {
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
			variableDependencyValueState := rc.newVariableDependencyValueState(ks.keyReference, value)
			rc.lock.RLock()
			settledVariableDependencies := computeSettledDependencies(variableDependencyValueState.dependenciesHashRecordReference, dependencies, rc.maximumHoistedDependenciesCount)
			rc.lock.RUnlock()
			return &variableDependenciesUploadedValueState[TReference, TMetadata]{
				variableDependencyValueState:     variableDependencyValueState,
				hitGraphletLookupResultReference: lookupResultReference,
				hoistedVariableDependencies:      dependencies,
				settledVariableDependencies:      settledVariableDependencies,
			}, nil
		case model_evaluation_cache_pb.LookupResult_HitValue_case:
			if vs.scope != model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_VALUE {
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
			if err != nil {
				return vs.fallBackToValueLookup(ctx, rc, ks)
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
					err: newEvaluatorError(err),
				}, nil
			}
			if !ok {
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
			dependencies, ok = mergeSortedKeyStates(dependencies, additionalDependencies)
			if !ok {
				// Additional dependencies overlap with
				// the ones gathered previously.
				return vs.fallBackToValueLookup(ctx, rc, ks)
			}
		default:
			// Malformed cache entry.
			return vs.fallBackToValueLookup(ctx, rc, ks)
		}
	}
}

// fallBackToValueLookup is called when a cache lookup of the current
// scope yields a miss. If the graphlet was being looked up, a lookup of
// the value is attempted. Otherwise, the key is evaluated.
func (vs *lookingUpValueState[TReference, TMetadata]) fallBackToValueLookup(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	if vs.scope == model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET && !vs.valueVariableDependencyKeys.Message.IsEmpty() {
		dependencies, ok, err := rc.resolveCachedKeys(ctx, vs.valueVariableDependencyKeys)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{
				err: newEvaluatorError(err),
			}, nil
		}
		if ok {
			return (&lookingUpValueState[TReference, TMetadata]{
				scope:                     model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_VALUE,
				dependencies:              dependencies,
				initialServedFromTagCache: vs.initialServedFromTagCache,
			}).evaluate(ctx, rc, ks)
		}
	}
	if vs.initialServedFromTagCache {
		// The miss may have been caused by an outdated
		// initial lookup result. Repeat the lookup, using the
		// initial lookup result that is present in storage.
		return evaluateInitialLookup(ctx, rc, ks /* bypassTagCache = */, true)
	}
	return &computingValueState[TReference, TMetadata]{}, nil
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
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (lookingUpValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (lookingUpValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (vs *computingValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	key, err := ks.keyMessageFetcher.getAny(ctx, rc)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: newEvaluatorError(err),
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
	if e.tainted {
		return rc.newTaintedValueState(ks, sortedKeyStates(e.directVariableDependencies), marshaledValue), nil
	}
	valueClass := rc.classifyValue(key, marshaledValue)
	if len(e.directVariableDependencies) == 0 {
		return &noDependenciesComputedValueState[TReference, TMetadata]{
			computedValueState: computedValueState[TReference, TMetadata]{
				value:      marshaledValue,
				valueClass: valueClass,
			},
		}, nil
	}
	newValueState := e.getVariableDependenciesComputedValueState(ks, marshaledValue)
	newValueState.valueClass = valueClass
	return newValueState, nil
}

func (vs *computingValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// In principle it would be possible to return a graphlet that
	// contains information on the dependencies gathered up to this
	// point. However, this would lead to non-deterministic results.
	// Return an empty graphlet instead.
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

type computedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	value model_core.TopLevelMessage[[]byte, TReference]
	// Whether the value records a success or a failure, as
	// determined by the ValueClassifier.
	valueClass ValueClass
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
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
	if err != nil {
		return vs, err
	}

	rootLookupResultReference, err := rc.storeHitLookupResult(
		ctx,
		ks,
		rootTagKeyHash,
		lookupResultKindHitValue,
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
		computed:                      true,
	}, nil
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	// Uploading the value requires us to have it in graphlet form
	// anyway. Compute the graphlet and then call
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
	buildHitGraphlet := func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
		return model_core.MustBuildPatchedMessage(
			func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).
					SetHitGraphlet(model_core.Patch(rc.objectManager, vs.graphlet).Merge(patcher))
			},
		), nil
	}

	// Only upload a "hit value" lookup result if the value's
	// dependencies differ from the graphlet's. Given that we
	// always attempt to look up the graphlet first, a "hit value"
	// lookup result entry having the same dependencies would never
	// be requested. There is also no need to upload it if the
	// value was obtained from the cache in the first place.
	var buildHitValue lookupResultBuilder[TMetadata]
	//
	// When writing results, always upload it. Which dependencies
	// are hoisted depends on the value of the key, meaning that
	// builds that computed different values may store their
	// graphlets under different tags. The "hit value" lookup result
	// only depends on the direct dependencies, meaning that such
	// builds are guaranteed to store it under the same tag, causing
	// one of them to adopt the value of the other.
	if !vs.valueIsCached && (rc.cacheResultTagMode != model_tag.ResultTagModeMutable || !slices.Equal(vs.hoistedVariableDependencies, vs.directVariableDependencies)) {
		buildHitValue = func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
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
	}

	hitGraphletLookupResultReference, err := rc.uploadVariableDependenciesLookupResults(
		ctx,
		ks,
		vs.hoistedVariableDependencies,
		vs.directVariableDependencies,
		buildHitGraphlet,
		buildHitValue,
	)
	if err != nil {
		return vs, err
	}

	// Subsequent attempts to access the graphlet may use the copy
	// that has been written to storage.
	return &variableDependenciesUploadedValueState[TReference, TMetadata]{
		variableDependencyValueState:     vs.variableDependencyValueState,
		hitGraphletLookupResultReference: hitGraphletLookupResultReference,
		hoistedVariableDependencies:      vs.hoistedVariableDependencies,
		settledVariableDependencies:      vs.settledVariableDependencies,
		computed:                         !vs.valueIsCached,
	}, nil
}

// lookupResultBuilder is invoked to construct the LookupResult message
// that needs to be stored at the end of a chain of lookup results,
// containing the graphlet or value of a key.
type lookupResultBuilder[TMetadata model_core.ReferenceMetadata] func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error)

// uploadVariableDependenciesLookupResults stores lookup results for a
// key having a non-empty set of variable dependencies, so that
// subsequent builds may obtain cache hits on the key's graphlet and
// value.
//
// As the set of dependencies of a key may vary between evaluations,
// existing lookup results are merged with the ones that are being
// stored. The initial lookup result is reduced to the dependencies
// that are shared by all evaluations, and subsequent lookup results
// returning missing dependencies are used to discriminate between
// evaluations. The reference of the lookup result containing the
// graphlet is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadVariableDependenciesLookupResults(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	graphletVariableDependencies []*KeyState[TReference, TMetadata],
	valueVariableDependencies []*KeyState[TReference, TMetadata],
	buildHitGraphlet lookupResultBuilder[TMetadata],
	buildHitValue lookupResultBuilder[TMetadata],
) (model_core.Decodable[TReference], error) {
	var badReference model_core.Decodable[TReference]
	rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
	if err != nil {
		return badReference, err
	}
	rootLookupResult, rootLookupResultReference, found, err := rc.readLookupResultForUpdate(ctx, rootTagKeyHash)
	if err != nil {
		return badReference, err
	}

	// If an initial lookup result already exists, reduce its sets
	// of dependencies to the ones shared with the current
	// evaluation. If the existing lookup result contains
	// indirection that has been present for too long, discard it
	// and start from scratch. This ensures that the amount of
	// indirection does not continue to grow over time.
	graphletInitialDependencies, valueInitialDependencies := graphletVariableDependencies, valueVariableDependencies
	containsIndirectionSince := model_core.NewSimplePatchedMessage[TMetadata](protorecord.Built[wellknown.TimestampView]{})
	var containsIndirectionSinceTime time.Time
	rootNeedsUpdate := true
	var graphletHits []graphletHit[TReference]
	if found {
		if initial := model_core.Nested(rootLookupResult, rootLookupResult.Message.GetInitial()); initial.Message.IsSet() {
			since := initial.Message.GetContainsIndirectionSince()
			if sinceTime, valid := since.Time(); !since.IsSet() || (valid && rc.clock.Now().Sub(sinceTime) < rc.cacheLookupResultIndirectionMaximumAge) {
				graphletVariableDependencyKeys, err := spill.GetList(ctx, rc.lookupResultInitialReader, initial, model_evaluation_cache_pb.LookupResult_InitialView.GetGraphletVariableDependencyKeys)
				if err != nil {
					return badReference, err
				}
				valueVariableDependencyKeys, err := spill.GetList(ctx, rc.lookupResultInitialReader, initial, model_evaluation_cache_pb.LookupResult_InitialView.GetValueVariableDependencyKeys)
				if err != nil {
					return badReference, err
				}
				var graphletChanged, valueChanged bool
				graphletInitialDependencies, graphletChanged, err = rc.intersectCachedKeys(
					ctx,
					graphletVariableDependencyKeys,
					graphletVariableDependencies,
				)
				if err != nil {
					return badReference, err
				}
				valueInitialDependencies, valueChanged, err = rc.intersectCachedKeys(
					ctx,
					valueVariableDependencyKeys,
					valueVariableDependencies,
				)
				if err != nil {
					return badReference, err
				}
				containsIndirectionSince = model_core.Patch(rc.objectManager, model_core.Nested(initial, since))
				containsIndirectionSinceTime = sinceTime
				rootNeedsUpdate = graphletChanged || valueChanged
				if !graphletChanged {
					// Existing index entries were stored
					// under the same set of dependencies,
					// meaning they remain reachable.
					graphletHits = getGraphletHits(initial)
				}
			}
		}
	}

	// Store the chains of subsequent lookup results for the
	// graphlet and value.
	group, groupCtx := errgroup.WithContext(ctx)
	var hitGraphletLookupResultReference model_core.Decodable[TReference]
	var graphletContainsIndirection, valueContainsIndirection bool
	group.Go(func() error {
		var err error
		hitGraphletLookupResultReference, graphletContainsIndirection, err = rc.uploadLookupResultChain(
			groupCtx,
			ks,
			model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET,
			graphletInitialDependencies,
			graphletVariableDependencies,
			buildHitGraphlet,
		)
		return err
	})
	if buildHitValue != nil {
		group.Go(func() error {
			var err error
			_, valueContainsIndirection, err = rc.uploadLookupResultChain(
				groupCtx,
				ks,
				model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_VALUE,
				valueInitialDependencies,
				valueVariableDependencies,
				buildHitValue,
			)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return badReference, err
	}

	// If the graphlet hit is stored directly under the initial
	// set of dependencies, add it to the initial lookup result's
	// index of graphlet hits. This allows subsequent lookups
	// yielding the same dependencies hash to skip resolving the
	// tag of the hit.
	//
	// If the tag leading to the graphlet is only written once the
	// cache confirms that it kept the value of the key, the entry
	// is only added once the cache confirms that it kept the
	// graphlet as well. Adding it now would let lookups follow the
	// index to a graphlet containing a value that may lose.
	graphletHitsChanged := false
	var deferredIndexUpdate *graphletHitIndexUpdate[TReference, TMetadata]
	if len(graphletInitialDependencies) == len(graphletVariableDependencies) {
		u := &graphletHitIndexUpdate[TReference, TMetadata]{
			keyState:                    ks,
			rootTagKeyHash:              rootTagKeyHash,
			rootLookupResultFound:       found,
			rootLookupResultReference:   rootLookupResultReference.Value,
			graphletInitialDependencies: graphletInitialDependencies,
			valueInitialDependencies:    valueInitialDependencies,
			graphletHits:                graphletHits,
		}
		if rc.attachGraphletHitIndexUpdate(ctx, ks, u) {
			deferredIndexUpdate = u
		}
	}
	if len(graphletInitialDependencies) == len(graphletVariableDependencies) && deferredIndexUpdate == nil {
		rc.lock.RLock()
		if !ks.isUploadingLocked(ctx) {
			rc.lock.RUnlock()
			return badReference, status.Error(codes.Canceled, "Key was invalidated")
		}
		dependenciesHash := computeDependenciesHash(graphletVariableDependencies)
		rc.lock.RUnlock()
		hitTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, (&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).SetScope(model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET).SetDependenciesHash(dependenciesHash[:]))
		if err != nil {
			return badReference, err
		}
		graphletHits, graphletHitsChanged = addGraphletHit(graphletHits, graphletHit[TReference]{
			tagKeyHash:            hitTagKeyHash.Value,
			lookupResultReference: hitGraphletLookupResultReference.Value,
		})
	}

	if (graphletContainsIndirection || valueContainsIndirection) && !containsIndirectionSince.Message.IsSet() {
		containsIndirectionSinceTime = rc.clock.Now()
		containsIndirectionSince = model_core.NewSimplePatchedMessage[TMetadata](wellknown.NewTimestampBuilderFromTime(containsIndirectionSinceTime).Build())
		rootNeedsUpdate = true
	}

	if !rootNeedsUpdate && graphletHitsChanged {
		// The initial lookup result only needs to be updated
		// to add an entry to the index of graphlet hits. As
		// tags cannot be updated atomically, another builder
		// may have stored an initial lookup result having a
		// different set of dependencies or indirection
		// timestamp while the hit was being stored. Don't
		// overwrite it with the one that was read at the
		// start, as that would discard its changes for the
		// sake of an optimization. Losing the entry merely
		// causes lookups of the hit to resolve its tag.
		// The tag is resolved against storage, as a tag
		// resolver that caches results may hold an outdated
		// value.
		currentRootLookupResultReference, err := model_tag.ResolveDecodableTag(
			tag.NewContextWithCacheControl(ctx, &tag.CacheControl{Bypass: true, NoStore: true}),
			rc.tagStore,
			rootTagKeyHash,
		)
		if err != nil && status.Code(err) != codes.NotFound {
			return badReference, err
		}
		rootNeedsUpdate = err == nil && currentRootLookupResultReference.Value.GetLocalReference() == rootLookupResultReference.Value.GetLocalReference()
	}
	if deferredIndexUpdate != nil {
		// Once the graphlet is confirmed, the index of
		// graphlet hits is written along with the sets of
		// dependencies and the indirection timestamp that are
		// stored now.
		deferredIndexUpdate.containsIndirectionSince = containsIndirectionSinceTime
		deferredIndexUpdate.containsIndirectionSinceSet = containsIndirectionSince.Message.IsSet()
	}
	if rootNeedsUpdate {
		writtenRootLookupResultReference, err := rc.storeInitialLookupResult(
			ctx,
			ks,
			rootTagKeyHash,
			graphletInitialDependencies,
			valueInitialDependencies,
			containsIndirectionSince,
			graphletHits,
		)
		if err != nil {
			return badReference, err
		}
		if deferredIndexUpdate != nil {
			deferredIndexUpdate.rootLookupResultWritten = true
			deferredIndexUpdate.writtenRootLookupResultReference = writtenRootLookupResultReference
		}
	}
	return hitGraphletLookupResultReference, nil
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
// for a single scope (i.e., graphlet or value). Starting with the
// initial set of dependencies, it traverses existing lookup results
// returning missing dependencies for as long as these are consistent
// with the current evaluation. Lookup results are added or reduced
// where needed. At the end of the chain, a lookup result containing
// the hit is stored.
//
// Both initialDependencies and allDependencies must be sorted by key
// reference, and initialDependencies must be a subset of
// allDependencies. The reference of the lookup result containing the
// hit is returned, and whether the chain contains any indirection.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadLookupResultChain(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	scope model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_Scope,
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
		if !ks.isUploadingLocked(ctx) {
			// The key was invalidated while it was being
			// uploaded, meaning that the values of its
			// dependencies may have been discarded.
			rc.lock.RUnlock()
			return badReference, false, status.Error(codes.Canceled, "Key was invalidated")
		}
		dependenciesHash := computeDependenciesHash(sortedGatheredDependencies)
		rc.lock.RUnlock()
		tagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, (&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).SetScope(scope).SetDependenciesHash(dependenciesHash[:]))
		if err != nil {
			return badReference, false, err
		}

		if len(gatheredDependencies) == len(allDependencies) {
			// All dependencies have been gathered. Store
			// the hit, overwriting any existing entry.
			lookupResult, err := buildHit()
			if err != nil {
				return badReference, false, err
			}
			kind := lookupResultKindHitValue
			if scope == model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET {
				kind = lookupResultKindHitGraphlet
			}
			lookupResultReference, err := rc.storeHitLookupResult(ctx, ks, tagKeyHash, kind, lookupResult)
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
		existingLookupResult, _, found, err := rc.readLookupResultForUpdate(ctx, tagKeyHash)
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
			if err := rc.storeMissingDependenciesLookupResult(ctx, ks, tagKeyHash, additionalDependencies, scope == model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_GRAPHLET); err != nil {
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
// the expected sets of dependencies of a key's graphlet and value.
func (rc *RecursiveComputer[TReference, TMetadata]) storeInitialLookupResult(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	tagKeyHash model_tag.DecodableKeyHash,
	graphletVariableDependencies []*KeyState[TReference, TMetadata],
	valueVariableDependencies []*KeyState[TReference, TMetadata],
	containsIndirectionSince model_core.PatchedMessage[protorecord.Built[wellknown.TimestampView], TMetadata],
	graphletHits []graphletHit[TReference],
) (TReference, error) {
	var badReference TReference
	graphletVariableDependencyKeys, err := rc.getKeysForSortedList(ctx, graphletVariableDependencies)
	if err != nil {
		return badReference, err
	}
	valueVariableDependencyKeys, err := rc.getKeysForSortedList(ctx, valueVariableDependencies)
	if err != nil {
		graphletVariableDependencyKeys.Discard()
		return badReference, err
	}
	// The index of graphlet hits refers to objects that already
	// exist in storage. By adding these as outgoing references,
	// the lease of the initial tag covers them.
	graphletHitEntries := make([]protorecord.Built[model_evaluation_cache_pb.LookupResult_Initial_GraphletHitView], 0, len(graphletHits))
	for _, hit := range graphletHits {
		graphletHitEntries = append(
			graphletHitEntries,
			(&model_evaluation_cache_pb.LookupResult_Initial_GraphletHitBuilder{}).
				SetTagKeyHash(hit.tagKeyHash[:]).
				SetLookupResultReference(containsIndirectionSince.Patcher.AddReference(
					model_core.CaptureExistingObject(rc.objectManager, hit.lookupResultReference),
				)).
				Build(),
		)
	}
	lookupResultInitial, err := spill.Build(
		ctx,
		rc.spillOptions,
		model_core.NewPatchedMessage(
			(&model_evaluation_cache_pb.LookupResult_InitialBuilder{}).
				SetContainsIndirectionSince(containsIndirectionSince.Message).
				SetGraphletHits(protorecord.BuildRepeatedMessage(graphletHitEntries...)),
			containsIndirectionSince.Patcher,
		),
		spill.NewListField(
			(*model_evaluation_cache_pb.LookupResult_InitialBuilder).SetGraphletVariableDependencyKeys,
			model_core.NewPatchedMessage(btree.BuildAll(graphletVariableDependencyKeys.Message), graphletVariableDependencyKeys.Patcher),
		),
		spill.NewListField(
			(*model_evaluation_cache_pb.LookupResult_InitialBuilder).SetValueVariableDependencyKeys,
			model_core.NewPatchedMessage(btree.BuildAll(valueVariableDependencyKeys.Message), valueVariableDependencyKeys.Patcher),
		),
	)
	if err != nil {
		return badReference, err
	}

	return rc.storeLookupResult(
		ctx,
		ks,
		tagKeyHash,
		model_core.NewPatchedMessage(
			(&model_evaluation_cache_pb.LookupResultBuilder{}).SetInitial(lookupResultInitial.Message.Build()),
			lookupResultInitial.Patcher,
		),
		// The initial lookup result is also needed to look up
		// the value of the key, which a key that loses a race
		// needs to adopt the value of another build. It only
		// contains keys, meaning that a build that loses can
		// at most cause lookups of the graphlet to miss, after
		// which they fall back to looking up the value.
		/* graphletPhase = */
		false,
	)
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
	ks *KeyState[TReference, TMetadata],
	tagKeyHash model_tag.DecodableKeyHash,
	additionalVariableDependencies []*KeyState[TReference, TMetadata],
	graphletPhase bool,
) error {
	keys, err := rc.getKeysForSortedList(ctx, additionalVariableDependencies)
	if err != nil {
		return err
	}
	_, err = rc.storeLookupResult(
		ctx,
		ks,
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
		graphletPhase,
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
	// PROTOTYPE: whether the value was computed by this
	// RecursiveComputer, as opposed to obtained from the cache.
	computed bool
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
	settledVariableDependencies      []*KeyState[TReference, TMetadata]
	// PROTOTYPE: if the value was obtained through a hit on a deep
	// entry, the stop set of that entry. The hoisted dependencies
	// are then the keys in the cut, as opposed to the dependencies
	// under which the graphlet was stored.
	deepStopSet *StopSet
	// PROTOTYPE: whether the value was computed by this
	// RecursiveComputer, as opposed to obtained from the cache.
	computed bool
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
			hitGraphletLookupResult.Message.GetHitGraphlet(),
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
		hitGraphletLookupResult.Message.GetHitGraphlet(),
	), nil
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.hoistedVariableDependencies
}

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return vs.settledVariableDependencies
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

// graphletView wraps the bytes emitted by the graphlet builder.
func graphletView(builder *model_evaluation_pb.GraphletBuilder) model_evaluation_pb.GraphletView {
	return protorecord.ToView(builder.Build())
}

func (overriddenValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (overriddenValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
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
