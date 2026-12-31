package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/maphash"
	"log"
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
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"
	bonanza_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	recursiveComputerPrometheusMetrics sync.Once

	recursiveComputerSupersededTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "recursive_computer_superseded_total",
			Help:      "Number of evaluations that were superseded, as storage keeps a claim of an impure key with another identity than one that was used",
		},
	)
	recursiveComputerClaimsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "recursive_computer_claims_total",
			Help:      "Number of values of impure keys that were claimed, partitioned by whether storage kept the claim, or another claim with the same or another identity",
		},
		[]string{"outcome"},
	)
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
	// The keys that are queued, in the order in which they were
	// queued, or by priority once keys are evaluated newest
	// requests first (see boundedResidentKeys).
	queuedKeys     keyStateList[TReference, TMetadata]
	queuedKeysHeap keyOrderHeap[TReference, TMetadata]
	queuedKeysWait bonanza_sync.ConditionVariable
}

// NewRecursiveComputerEvaluationQueue creates a new
// RecursiveComputerEvaluationQueue that does not have any queues keys.
func NewRecursiveComputerEvaluationQueue[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata]() *RecursiveComputerEvaluationQueue[TReference, TMetadata] {
	var rceq RecursiveComputerEvaluationQueue[TReference, TMetadata]
	rceq.queuedKeys.init(keyListQueued)
	return &rceq
}

func (rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) empty() bool {
	return rceq.queuedKeys.empty() && len(rceq.queuedKeysHeap) == 0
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
	impureEvaluationsReader            model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]]
	evaluationReader                   model_parser.MessageObjectReader[TReference, model_evaluation_pb.EvaluationView]
	footprintHitReader                 model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_FootprintHitView]
	hoistedDependenciesReader          model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]]
	lookupResultCreator                model_core.KeyedMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResultView]
	clock                              clock.Clock
	hoistedKeys                        *HoistedKeys
	footprints                         footprints[TReference, TMetadata]

	claimsOwn                  prometheus.Counter
	claimsAdoptedSameIdentity  prometheus.Counter
	claimsAdoptedOtherIdentity prometheus.Counter

	// Options and creators that are needed to construct B-trees and
	// messages containing Spillable fields that are stored in
	// evaluation results.
	btreeOptions               btree.Options[TMetadata]
	impureEvaluationsOptions   btree.Options[TMetadata]
	spillOptions               spill.Options[TMetadata]
	evaluationCreator          model_core.DeterministicMessageObjectCreator[TMetadata, model_evaluation_pb.EvaluationView]
	evaluationsCreator         model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_pb.EvaluationsView]]
	graphletCreator            model_core.DeterministicMessageObjectCreator[TMetadata, model_evaluation_pb.GraphletView]
	keysCreator                model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_pb.KeysView]]
	impureEvaluationsCreator   model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]]
	lookupResultInitialCreator model_core.DeterministicMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResult_InitialView]
	footprintHitCreator        model_core.DeterministicMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResult_FootprintHitView]
	hoistedDependenciesCreator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]]

	// The maximum amount of time an initial lookup result may
	// indicate that it contains indirection. After this amount of
	// time has passed, lookup results are no longer merged.
	// Instead, they are overwritten with ones only describing the
	// current evaluation.
	cacheLookupResultIndirectionMaximumAge time.Duration

	// The minimum height that graphlets need to have to be written
	// to the cache, if there is no other reason to do so (see
	// KeyState.mustUploadGraphlet). Increasing it reduces the
	// number of graphlets that are written, but causes subsequent
	// builds to look up more keys individually.
	minimumCachedGraphletHeight uint32

	// The maximum number of keys that may await upload before
	// evaluation of further keys is paused. If zero, evaluation is
	// never paused.
	maximumAwaitingUploadKeys uint64

	// If set, impure keys are only bound to claims that storage
	// names, instead of the ones named by lists of graphlets that
	// are hit. This is done by the second attempt of a build whose
	// first attempt was superseded.
	verifyListedClaims bool

	// Seed of the hashes by which equal sets of impure keys are
	// found (see impureKeySets).
	impureKeySetsSeed maphash.Seed

	lock sync.RWMutex

	// The states of the keys that have been requested.
	residentKeys residentKeys[TReference, TMetadata]

	// Keys which are currently blocked on one or more other keys.
	blockedKeys keyStateList[TReference, TMetadata]

	// Keys that are currently being evaluated, which is at most
	// equal to the number of goroutines calling
	// ProcessNextEvaluatableKey().
	evaluatingKeys keyStateList[TReference, TMetadata]

	// Total number of keys for which evaluation should be attempted.
	evaluatableKeysCount uint64

	evaluatedKeys       keyStateList[TReference, TMetadata]
	shouldStopUploading bool
	evaluatedKeysWait   bonanza_sync.ConditionVariable
	uploadingKeys       keyStateList[TReference, TMetadata]
	// Woken up whenever an upload completes, so that evaluation
	// paused by maximumAwaitingUploadKeys may continue.
	uploadedKeysWait bonanza_sync.ConditionVariable
	// Keys whose upload is done, or that don't need to be
	// uploaded. In builds with a bound on resident keys, the most
	// recently used keys come first, and the least recently used
	// ones are forgotten once the bound is exceeded (see
	// boundedResidentKeys).
	completedKeys keyStateList[TReference, TMetadata]
	// The number of keys that are completed, regardless of whether
	// completedKeys still contains them.
	completedKeysCount uint64

	// The claims to which impure keys are bound, by key reference.
	impureClaims map[object.LocalReference]*impureClaim[TReference]
	// The number of times an impure key that was bound got bound
	// to another claim. Lists of claims that were written before
	// may name claims to which keys are no longer bound.
	claimRebinds uint64
	// Lists of claims of graphlets that were hit and accepted, by
	// reference of the object holding the list, with their impure
	// keys. They are not read or checked again.
	acceptedImpureEvaluations map[object.LocalReference]*impureKeySet[TReference]
	// The identities of claims that were read, by reference of the
	// claim object.
	claimIdentities map[object.LocalReference]claimIdentity[TReference]
	// Set if storage keeps a claim of an impure key that has another
	// identity than a listed claim that the evaluation used. No new
	// keys are evaluated, and graphlets of which these impure keys
	// are impure keys are not written.
	superseded      bool
	supersedingKeys map[object.LocalReference]struct{}
	// Closed once the evaluation is superseded, and no keys are being
	// evaluated anymore.
	drained       chan struct{}
	drainedClosed bool

	// Sets of impure keys that are the union of other sets, by
	// hash, so that equal sets are usually represented by one
	// impureKeySet, sharing their list of claims. A set whose hash
	// equals that of another set replaces it, as sets are interned
	// to share them, not to compare them. Sets are held through
	// weak pointers, so that sets that no value state refers to
	// anymore, such as those of keys that are forgotten, are
	// garbage collected.
	impureKeySetsLock sync.Mutex
	impureKeySets     weakMap[uint64, impureKeySet[TReference]]
}

// errSuperseded is the error of keys whose evaluation finds that
// storage keeps a claim of an impure key that has another identity
// than the listed claim to which the evaluation is bound. Values that
// were derived from the listed claim may already be in use.
var errSuperseded = status.Error(codes.Aborted, "Storage keeps a claim of an impure key that has another identity than the claim that this evaluation used")

// impureClaim is the claim of an impure key to which an evaluation is
// bound. Graphlets written by the evaluation list it for the impure
// key. Its fields are protected by the RecursiveComputer's lock.
type impureClaim[TReference any] struct {
	keyReference object.LocalReference
	// The tag holding claims of the key. The decoding parameters
	// of objects referenced by it are those of claimReference.
	tagKeyHash     [sha256.Size]byte
	claimReference model_core.Decodable[TReference]
	// If set, storage named the claim to this evaluation. If not, the
	// claim is listed: only a list of a graphlet that was hit named
	// it.
	confirmed bool
	// If set, the key failed or got tainted before it was bound to
	// a claim. The fields above are unset.
	failed bool
}

// impureKeySet is a set of impure keys, sorted by key reference. Sets
// are immutable, and shared between value states. A nil set is empty.
type impureKeySet[TReference any] struct {
	claims []*impureClaim[TReference]

	// The object holding the list of claims of the impure keys,
	// once it has been written or a graphlet that was hit has been
	// found to list exactly these claims. Graphlets having the set
	// refer to it, so that the claims are listed by one object.
	list atomic.Pointer[impureEvaluationsObject[TReference]]
}

// impureEvaluationsObject is an object holding a list of claims.
type impureEvaluationsObject[TReference any] struct {
	reference model_core.Decodable[TReference]
	// The value of RecursiveComputer.claimRebinds when the list
	// was built. If it changed, the list may name claims to which
	// impure keys are no longer bound.
	claimRebinds uint64
}

// getClaims returns the claims of the impure keys in a set.
func (s *impureKeySet[TReference]) getClaims() []*impureClaim[TReference] {
	if s == nil {
		return nil
	}
	return s.claims
}

// compareImpureClaims orders claims of impure keys by key reference.
func compareImpureClaims[TReference any](a, b *impureClaim[TReference]) int {
	return bytes.Compare(a.keyReference.GetRawReference(), b.keyReference.GetRawReference())
}

// mergeImpureClaims returns the union of two sorted lists of claims. If
// the union is equal to a, a is returned.
func mergeImpureClaims[TReference any](a, b []*impureClaim[TReference]) []*impureClaim[TReference] {
	// Count the claims of b that are absent in a, so that no
	// allocation is made if there are none.
	extra := 0
	for i, j := 0, 0; j < len(b); {
		if i == len(a) {
			extra += len(b) - j
			break
		}
		if c := compareImpureClaims(a[i], b[j]); c < 0 {
			i++
		} else if c > 0 {
			extra++
			j++
		} else {
			i++
			j++
		}
	}
	if extra == 0 {
		return a
	}

	union := make([]*impureClaim[TReference], 0, len(a)+extra)
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if c := compareImpureClaims(a[i], b[j]); c < 0 {
			union = append(union, a[i])
			i++
		} else if c > 0 {
			union = append(union, b[j])
			j++
		} else {
			union = append(union, a[i])
			i++
			j++
		}
	}
	union = append(union, a[i:]...)
	return append(union, b[j:]...)
}

// unionImpureKeySets merges non-empty sets of impure keys. If the union
// is equal to one of the sets, that set is returned. Otherwise the set
// that represents the union in this evaluation is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) unionImpureKeySets(sets []*impureKeySet[TReference]) *impureKeySet[TReference] {
	if len(sets) == 0 {
		return nil
	}

	// Merge the other sets into the largest one, as it is the most
	// likely to contain all others.
	largest := sets[0]
	for _, set := range sets[1:] {
		if len(set.claims) > len(largest.claims) {
			largest = set
		}
	}
	union := largest.claims
	for _, set := range sets {
		if set != largest {
			union = mergeImpureClaims(union, set.claims)
		}
	}
	if len(union) == len(largest.claims) {
		return largest
	}
	return rc.internImpureKeySet(union)
}

// internImpureKeySet returns the set of impure keys having the provided
// claims, sorted by key reference. If an equal set was returned before,
// that set is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) internImpureKeySet(claims []*impureClaim[TReference]) *impureKeySet[TReference] {
	var hash maphash.Hash
	hash.SetSeed(rc.impureKeySetsSeed)
	for _, claim := range claims {
		hash.Write(claim.keyReference.GetRawReference())
	}
	sum := hash.Sum64()

	rc.impureKeySetsLock.Lock()
	defer rc.impureKeySetsLock.Unlock()
	if set := rc.impureKeySets.get(sum); set != nil && slices.Equal(set.claims, claims) {
		return set
	}
	set := &impureKeySet[TReference]{claims: claims}
	rc.impureKeySets.store(sum, set)
	return set
}

// NewRecursiveComputer creates a new RecursiveComputer that is in the
// initial state (i.e., having no queued or evaluated keys).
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
	impureEvaluationsReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]],
	evaluationReader model_parser.MessageObjectReader[TReference, model_evaluation_pb.EvaluationView],
	footprintHitReader model_parser.MessageObjectReader[TReference, model_evaluation_cache_pb.LookupResult_FootprintHitView],
	hoistedDependenciesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]],
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder,
	cacheKeyedEncoder model_encoding.KeyedBinaryEncoder,
	clock clock.Clock,
	cacheLookupResultIndirectionMaximumAge time.Duration,
	minimumCachedGraphletHeight uint32,
	maximumAwaitingUploadKeys uint64,
	maximumResidentKeys uint64,
	footprintLimits FootprintLimits,
	hoistedKeys *HoistedKeys,
	verifyListedClaims bool,
) *RecursiveComputer[TReference, TMetadata] {
	recursiveComputerPrometheusMetrics.Do(func() {
		prometheus.MustRegister(recursiveComputerClaimsTotal)
		prometheus.MustRegister(recursiveComputerSupersededTotal)
	})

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
		impureEvaluationsReader:            impureEvaluationsReader,
		evaluationReader:                   evaluationReader,
		footprintHitReader:                 footprintHitReader,
		hoistedDependenciesReader:          hoistedDependenciesReader,
		lookupResultCreator:                model_core.NewKeyedMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResultView](referenceFormat, cacheKeyedEncoder),
		clock:                              clock,
		hoistedKeys:                        hoistedKeys,

		claimsOwn:                  recursiveComputerClaimsTotal.WithLabelValues("own"),
		claimsAdoptedSameIdentity:  recursiveComputerClaimsTotal.WithLabelValues("adopted_same_identity"),
		claimsAdoptedOtherIdentity: recursiveComputerClaimsTotal.WithLabelValues("adopted_other_identity"),

		cacheLookupResultIndirectionMaximumAge: cacheLookupResultIndirectionMaximumAge,
		minimumCachedGraphletHeight:            minimumCachedGraphletHeight,
		maximumAwaitingUploadKeys:              maximumAwaitingUploadKeys,
		verifyListedClaims:                     verifyListedClaims,

		btreeOptions: btree.Options[TMetadata]{
			Capturer:           objectManager,
			ChunkingParameters: chunkingParameters,
		},
		impureEvaluationsOptions: btree.Options[TMetadata]{
			Capturer:           objectManager,
			ChunkingParameters: getImpureEvaluationsChunkingParameters(chunkingParameters),
		},
		spillOptions: spill.Options[TMetadata]{
			Capturer:         objectManager,
			MinimumSizeBytes: chunkingParameters.GetMinimumSizeBytes(),
		},
		evaluationCreator:          model_core.NewDeterministicMessageObjectCreator[TMetadata, model_evaluation_pb.EvaluationView](referenceFormat, cacheDeterministicEncoder),
		evaluationsCreator:         model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_pb.EvaluationsView]](referenceFormat, cacheDeterministicEncoder),
		graphletCreator:            model_core.NewDeterministicMessageObjectCreator[TMetadata, model_evaluation_pb.GraphletView](referenceFormat, cacheDeterministicEncoder),
		keysCreator:                model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_pb.KeysView]](referenceFormat, cacheDeterministicEncoder),
		impureEvaluationsCreator:   model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]](referenceFormat, cacheDeterministicEncoder),
		lookupResultInitialCreator: model_core.NewDeterministicMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResult_InitialView](referenceFormat, cacheDeterministicEncoder),
		footprintHitCreator:        model_core.NewDeterministicMessageObjectCreator[TMetadata, model_evaluation_cache_pb.LookupResult_FootprintHitView](referenceFormat, cacheDeterministicEncoder),
		hoistedDependenciesCreator: model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]](referenceFormat, cacheDeterministicEncoder),

		impureClaims:              map[object.LocalReference]*impureClaim[TReference]{},
		acceptedImpureEvaluations: map[object.LocalReference]*impureKeySet[TReference]{},
		claimIdentities:           map[object.LocalReference]claimIdentity[TReference]{},
		supersedingKeys:           map[object.LocalReference]struct{}{},
		drained:                   make(chan struct{}),
		impureKeySetsSeed:         maphash.MakeSeed(),
		impureKeySets:             newWeakMap[uint64, impureKeySet[TReference]](),
	}
	if footprintLimits.MaximumSourceKeys == 0 {
		rc.footprints = disabledFootprints[TReference, TMetadata]{}
	} else {
		rc.footprints = newEnabledFootprints(rc, footprintLimits)
	}
	if maximumResidentKeys == 0 {
		rc.residentKeys = &unboundedResidentKeys[TReference, TMetadata]{
			rc:   rc,
			keys: map[object.LocalReference]*KeyState[TReference, TMetadata]{},
		}
	} else {
		rc.residentKeys = newBoundedResidentKeys(rc, maximumResidentKeys)
	}
	rc.blockedKeys.init(keyListBlocked)
	rc.evaluatingKeys.init(keyListEvaluating)
	rc.evaluatedKeys.init(keyListEvaluated)
	rc.uploadingKeys.init(keyListUploading)
	rc.completedKeys.init(keyListCompleted)
	return rc
}

// ProcessNextEvaluatableKey blocks until one or more keys are queued for
// evaluation. After that it will attempt to evaluate it.
func (rc *RecursiveComputer[TReference, TMetadata]) ProcessNextEvaluatableKey(ctx context.Context, rceq *RecursiveComputerEvaluationQueue[TReference, TMetadata]) bool {
	rc.lock.Lock()
	for {
		if rc.superseded {
			// The evaluation is going to be restarted.
			// Goroutines waiting for keys to be queued are
			// not woken up, as their context is cancelled
			// once WaitForEvaluation() returns.
			rc.lock.Unlock()
			return false
		}
		if !rceq.empty() {
			// One or more keys are available for evaluation.
			// If too many keys await upload, wait for
			// uploads to complete first. Uploads never wait
			// for evaluation, and a bound requires keys to
			// be uploaded concurrently, so this cannot
			// deadlock.
			if rc.maximumAwaitingUploadKeys == 0 || rc.evaluatedKeys.count+rc.uploadingKeys.count < rc.maximumAwaitingUploadKeys {
				break
			}
			if err := rc.uploadedKeysWait.Wait(ctx, &rc.lock); err != nil {
				return false
			}
			continue
		}

		if rc.evaluatableKeysCount == 0 && rc.evaluatingKeys.empty() && !rc.blockedKeys.empty() {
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

	// Extract the key that should be evaluated next.
	ks := rc.residentKeys.popQueuedLocked(rceq)
	rc.evaluatableKeysCount--
	rc.evaluatingKeys.pushLast(ks)
	ks.currentEvaluationStart = rc.clock.Now()
	if ks.restarts == 0 {
		ks.firstEvaluationStart = ks.currentEvaluationStart
	}
	valueState := ks.valueState

	// An impure key that is bound to a claim obtains the value of
	// the claim, instead of being looked up or computed. This is the
	// case if storage named the claim to this evaluation, or if the
	// key is about to be computed and a list named it.
	if _, isAdopting := valueState.(*adoptingValueState[TReference, TMetadata]); ks.isImpure && !isAdopting {
		_, isComputing := valueState.(*computingValueState[TReference, TMetadata])
		if claim, ok := rc.impureClaims[ks.keyReference]; ok && !claim.failed && (claim.confirmed || isComputing) {
			valueState = &adoptingValueState[TReference, TMetadata]{}
		}
	}
	rc.lock.Unlock()

	newValueState, missingDependencies := valueState.evaluate(ctx, rc, ks)
	if len(missingDependencies) == 0 {
		keyFootprint := rc.footprints.computeKeyFootprint(ctx, ks, newValueState)
		newValueState = rc.footprints.wrapEvaluated(rc.residentKeys.finishEvaluation(ctx, ks, newValueState), keyFootprint)
	}

	rc.lock.Lock()
	rc.evaluatingKeys.remove(ks)
	ks.progress = nil
	if oldValueState := ks.valueState; !oldValueState.isEvaluated() {
		if ks.isImpure && newValueState.isEvaluated() && (newValueState.getError() != nil || isTainted(newValueState)) {
			// An impure key that fails or gets tainted while
			// it is not bound to a claim is marked as such,
			// so that graphlets listing a claim for it are
			// not used. If it was bound in the meantime, it
			// takes the claim.
			if claim, ok := rc.impureClaims[ks.keyReference]; !ok {
				rc.impureClaims[ks.keyReference] = &impureClaim[TReference]{
					keyReference: ks.keyReference,
					failed:       true,
				}
			} else if _, wasAdopting := valueState.(*adoptingValueState[TReference, TMetadata]); !claim.failed && !wasAdopting && !errors.Is(newValueState.getError(), errSuperseded) {
				newValueState = &adoptingValueState[TReference, TMetadata]{}
			}
		}
		ks.valueState = newValueState
		if len(missingDependencies) == 0 && !newValueState.isEvaluated() {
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
			} else {
				rc.residentKeys.blockLocked(ks, missingDependencies)
			}
		}
	}
	if rc.superseded && rc.evaluatingKeys.empty() && !rc.drainedClosed {
		close(rc.drained)
		rc.drainedClosed = true
	}
	rc.lock.Unlock()
	return true
}

// ProcessNextUploadableKey processes one of the recently evaluated keys
// and uploads its results into storage, so that subsequent builds can
// reuse cached results. Failures to upload are wrapped in NestedError,
// so that the key is included in stack traces.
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
	mustUploadGraphlet := ks.mustUploadGraphlet
	rc.lock.Unlock()

	newValueState, err := valueState.upload(ctx, rc, ks, mustUploadGraphlet)
	if err != nil {
		return false, NestedError[TReference, TMetadata]{
			KeyState: ks,
			Err:      util.StatusWrap(err, "Failed to upload evaluation results"),
		}
	}

	rc.lock.Lock()
	ks.valueState = newValueState
	rc.uploadingKeys.remove(ks)
	rc.uploadedKeysWait.Broadcast()
	if ks.mustUploadGraphlet != mustUploadGraphlet {
		// While uploading, it was discovered that the graphlet
		// of the key needs to be uploaded as well. Process it
		// once more if that writes anything.
		rc.enqueueForUploadLocked(ks)
	} else {
		rc.completeKeyStateLocked(ks)
	}
	rc.lock.Unlock()
	return true, nil
}

// enqueueForUploadLocked queues a key that has been evaluated for
// uploading if its upload writes anything into the cache. Otherwise the
// key is completed right away. This function must be called with the
// RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) enqueueForUploadLocked(ks *KeyState[TReference, TMetadata]) {
	if !ks.valueState.writesOnUpload(rc, ks, ks.mustUploadGraphlet) {
		rc.completeKeyStateLocked(ks)
		return
	}
	rc.evaluatedKeys.pushLast(ks)
	rc.evaluatedKeysWait.Broadcast()
}

// completeKeyStateLocked adds a key whose upload is done, or that does
// not need to be uploaded, to the list of completed keys. This function
// must be called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) completeKeyStateLocked(ks *KeyState[TReference, TMetadata]) {
	rc.completedKeysCount++
	rc.residentKeys.completeLocked(ks)
}

// GracefullyStopUploading can be used to ensure that calls to
// ProcessNextUploadableKey() no longer block, but immediately return if
// no keys need to be uploaded.
//
// This method should be called with the same KeyStates as the ones
// provided to GetEvaluations(). Now that these have been evaluated, it
// is known which keys end up at the top level of the results. These are
// the keys that subsequent builds need to look up, even if nothing
// changed. Ensure that the graphlets of all of these keys are uploaded.
func (rc *RecursiveComputer[TReference, TMetadata]) GracefullyStopUploading(keyStates []*KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	for _, ks := range keyStates {
		rc.requireGraphletUpload(ks)
	}
	rc.shouldStopUploading = true
	rc.evaluatedKeysWait.Broadcast()
	rc.lock.Unlock()
}

// requireGraphletUpload ensures that the graphlet of a key is uploaded,
// even if it does not have the minimum height. If the key has already
// been processed by ProcessNextUploadableKey(), it is processed once
// more.
//
// Graphlets can only be reused if the values of all of their hoisted
// dependencies are known, meaning that subsequent builds need to look
// up those as well. This is why the same is done for the graphlets of
// hoisted dependencies. If the key has not been evaluated yet, these are
// not known. evaluatedKeyState() then takes care of this.
//
// This function must be called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) requireGraphletUpload(ks *KeyState[TReference, TMetadata]) {
	if ks.mustUploadGraphlet {
		return
	}
	ks.mustUploadGraphlet = true
	if ks.valueState.isEvaluated() {
		// Keys that are completed are uploaded once more. In
		// builds with a bound on resident keys, they may have
		// been forgotten while still being referenced.
		if (ks.list == keyListCompleted || ks.list == keyListNone) && ks.valueState.writesOnUpload(rc, ks, true) {
			if ks.list == keyListCompleted {
				rc.completedKeys.remove(ks)
			}
			rc.completedKeysCount--
			rc.evaluatedKeys.pushLast(ks)
			rc.evaluatedKeysWait.Broadcast()
		}
		for _, ksDep := range ks.valueState.getHoistedDependencies() {
			rc.requireGraphletUpload(ksDep)
		}
	}
}

func (rc *RecursiveComputer[TReference, TMetadata]) evaluatedKeyState(ks *KeyState[TReference, TMetadata]) {
	if !ks.valueState.isEvaluated() {
		panic("value state does not indicate the current key is evaluated")
	}
	rc.residentKeys.evaluatedLocked(ks)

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

	rc.footprints.evaluatedLocked(ks)
	if ks.mustUploadGraphlet {
		for _, ksDep := range ks.valueState.getHoistedDependencies() {
			rc.requireGraphletUpload(ksDep)
		}
	}

	rc.enqueueForUploadLocked(ks)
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

// isHoistedKey returns whether keys depending on a given key should
// hoist it, as opposed to nesting it into their graphlets.
func (rc *RecursiveComputer[TReference, TMetadata]) isHoistedKey(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) bool {
	// As the reference of the key could be computed, the same
	// holds for those of its type, and after erasing its links.
	return util.Must(HoistedKeysContainsKey(rc.hoistedKeys, keyReference, key, rc.referenceFormat))
}

// getOrCreateKeyStateLocked returns the key state of a key, creating it
// if it does not exist. If the key is requested by another key, that
// key is provided, so that keys that are created are evaluated in the
// order of the keys requesting them. The request mode decides how a key
// that is created obtains its value. This function must be called with
// the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) getOrCreateKeyStateLocked(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], keyMessageFetcher messageFetcher[TReference, TMetadata], requester *KeyState[TReference, TMetadata], requestMode keyRequestMode) *KeyState[TReference, TMetadata] {
	var initialValueState valueState[TReference, TMetadata] = initialValueState[TReference, TMetadata]{}
	if requestMode == keyRequestModeNarrowed {
		// Paths narrowed from other paths are computed
		// without a lookup.
		initialValueState = &computingValueState[TReference, TMetadata]{}
	}
	return rc.getOrCreateKeyStateWithValueStateLocked(keyReference, key, keyMessageFetcher, requester, requestMode, initialValueState)
}

// getOrCreateKeyStateWithValueStateLocked is identical to
// getOrCreateKeyStateLocked(), except that the value state of a key that
// is created is provided. This function must be called with the
// RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) getOrCreateKeyStateWithValueStateLocked(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], keyMessageFetcher messageFetcher[TReference, TMetadata], requester *KeyState[TReference, TMetadata], requestMode keyRequestMode, initialValueState valueState[TReference, TMetadata]) *KeyState[TReference, TMetadata] {
	ks, ok := rc.residentKeys.lookupLocked(keyReference)
	if ok && ks.valueState.isEvaluated() {
		rc.residentKeys.reuseLocked(ks)
	}
	if !ok {
		// Brand new key, or one that was forgotten.
		keyTypeName := key.Message.GetType().String()
		hoisted := rc.isHoistedKey(keyReference, key)
		properties := rc.base.GetKeyProperties(key)
		ks = &KeyState[TReference, TMetadata]{
			keyReference:       keyReference,
			hoisted:            hoisted,
			isLookup:           properties.IsLookup,
			isImpure:           properties.IsImpure,
			identifiesImpure:   properties.IdentifiesImpure,
			requestMode:        requestMode,
			mustUploadGraphlet: hoisted,
			keyMessageFetcher:  keyMessageFetcher,
			valueState:         initialValueState,
			evaluationQueue:    rc.evaluationQueuePicker.PickQueue(keyTypeName, false),
			cacheLookupQueue:   rc.evaluationQueuePicker.PickQueue(keyTypeName, true),
		}
		rc.residentKeys.addUnevaluatedLocked(ks, requester)
	} else if ks.keyMessageFetcher == nil {
		// Key for which an override was created, but the key
		// message itself was up to this point still unknown.
		rc.attachKeyMessageFetcherLocked(ks, key, keyMessageFetcher)
	}
	return ks
}

// attachKeyMessageFetcherLocked attaches the message fetcher to a key
// for which an override was created, as the key message was unknown
// when the override was created. This function must be called with the
// RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) attachKeyMessageFetcherLocked(ks *KeyState[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], keyMessageFetcher messageFetcher[TReference, TMetadata]) {
	ks.keyMessageFetcher = keyMessageFetcher
	properties := rc.base.GetKeyProperties(key)
	ks.isImpure = properties.IsImpure
	ks.identifiesImpure = properties.IdentifiesImpure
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
	ks := rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher, nil, keyRequestModeResult)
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

// checkValueObjectSizeBytes returns an error if an object embedding a
// value, having a given number of outgoing references and a given
// amount of data, is too large to be stored.
//
// TODO: This checks the size of the object prior to encoding. Encoders
// may add padding and authentication tags, causing objects that are
// slightly smaller than the maximum object size to still fail to be
// uploaded. Values of keys with variable dependencies are also stored
// in Evaluation and Graphlet objects, which may be larger than the
// objects that are checked.
func (rc *RecursiveComputer[TReference, TMetadata]) checkValueObjectSizeBytes(degree, dataSizeBytes int) error {
	sizeBytes := degree*rc.referenceFormat.GetReferenceSizeBytes() + dataSizeBytes
	if maximumSizeBytes := rc.referenceFormat.GetMaximumObjectSizeBytes(); sizeBytes > maximumSizeBytes {
		return status.Errorf(
			codes.InvalidArgument,
			"Cannot store value: Size is %d bytes, which exceeds the maximum object size of %d bytes",
			sizeBytes,
			maximumSizeBytes,
		)
	}
	return nil
}

// computeDependenciesHashRecordReference computes the reference of a
// DependenciesHashRecord message containing the reference of a key and
// its value. As the message embeds the value, this fails if the value
// is too large to be stored in an object.
func (rc *RecursiveComputer[TReference, TMetadata]) computeDependenciesHashRecordReference(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) (object.LocalReference, error) {
	dependenciesHashRecord, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_evaluation_cache_pb.DependenciesHashRecordView] {
		return (&model_evaluation_cache_pb.DependenciesHashRecordBuilder{}).
			SetKeyReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
				LocalReference: keyReference,
			})).
			SetValue(model_core.EmbedTopLevelOpaque(patcher, model_core.NewDiscardingObjectCapturer[TReference](), value).Build()).
			Build()
	}))
	if err := rc.checkValueObjectSizeBytes(dependenciesHashRecord.OutgoingReferences.GetDegree(), len(dependenciesHashRecord.Message.Raw())); err != nil {
		return object.LocalReference{}, err
	}
	dependenciesHashRecordReference, err := object.NewLocalReferenceFromData(rc.referenceFormat, dependenciesHashRecord.OutgoingReferences, dependenciesHashRecord.Message.Raw())
	if err != nil {
		return object.LocalReference{}, util.StatusWrap(err, "Cannot store value")
	}
	return dependenciesHashRecordReference, nil
}

// OverrideKeyState overrides the value for a given key. This prevents
// the key from getting evaluated, and causes evaluation of keys that
// depend on it to receive the injected value.
func (rc *RecursiveComputer[TReference, TMetadata]) OverrideKeyState(keyReference object.LocalReference, value model_core.TopLevelMessage[[]byte, TReference]) error {
	dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(keyReference, value)
	if err != nil {
		return util.StatusWrapf(err, "Cannot override key with reference %s", keyReference)
	}
	rc.lock.Lock()
	if _, ok := rc.residentKeys.lookupLocked(keyReference); !ok {
		rc.residentKeys.addOverriddenLocked(&KeyState[TReference, TMetadata]{
			keyReference: keyReference,
			// Keys that are overridden must always be
			// hoisted. As they are inputs of the build that
			// don't have any dependencies of their own,
			// nesting them would cause cache lookups for
			// graphlets to no longer depend on their values.
			hoisted:            true,
			mustUploadGraphlet: true,
			valueState: &overriddenValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
					dependenciesHashRecordReference: dependenciesHashRecordReference,
					graphletHeight:                  0,
				},
				value: value,
			},
		})
	}
	rc.lock.Unlock()
	return nil
}

// WaitForEvaluation blocks until a given key has evaluated. Once
// evaluated, any errors evaluating the key are returned.
//
// If the evaluation is superseded, errSuperseded is returned once no
// keys are being evaluated anymore, as its results may have been
// derived from claims that storage does not keep.
func (rc *RecursiveComputer[TReference, TMetadata]) WaitForEvaluation(ctx context.Context, ks *KeyState[TReference, TMetadata]) error {
	rc.lock.Lock()
	if !ks.valueState.isEvaluated() && !rc.superseded {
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
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}
		rc.lock.Lock()
	}
	if rc.superseded {
		rc.lock.Unlock()
		select {
		case <-rc.drained:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}
		return errSuperseded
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
	for ks := rc.evaluatingKeys.head.nextKey; ks != &rc.evaluatingKeys.head; ks = ks.nextKey {
		evaluatingKeys = append(evaluatingKeys, ks)
		evaluatingKeysProgress = append(evaluatingKeysProgress, ks.progress)
	}
	progress := (&model_evaluation_pb.ProgressBuilder{}).
		SetBlockedKeysCount(rc.blockedKeys.count).
		SetEvaluatableKeysCount(rc.evaluatableKeysCount).
		SetEvaluatedKeysCount(rc.evaluatedKeys.count).
		SetUploadingKeysCount(rc.uploadingKeys.count).
		SetCompletedKeysCount(rc.completedKeysCount)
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
		return progress.SetOldestEvaluatingKeys(protorecord.BuildRepeatedMessage(oldestEvaluatingKeys...)), nil
	})
}

func (rc *RecursiveComputer[TReference, TMetadata]) enqueueForEvaluation(ks *KeyState[TReference, TMetadata]) {
	rceq := ks.evaluationQueue
	if ks.valueState.isCacheLookup() {
		rceq = ks.cacheLookupQueue
	}
	rc.residentKeys.pushQueuedLocked(rceq, ks)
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
		rc.evaluationsCreator,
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
		rc.keysCreator,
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

// getTopLevelKeyStates returns the keys that are part of the top level
// of the results if evaluations of a given list of keys are requested.
// This function must be called with the RecursiveComputer's lock held.
func (*RecursiveComputer[TReference, TMetadata]) getTopLevelKeyStates(keyStates []*KeyState[TReference, TMetadata]) map[*KeyState[TReference, TMetadata]]struct{} {
	topLevelKeyStates := map[*KeyState[TReference, TMetadata]]struct{}{}
	for _, ks := range keyStates {
		// Include requested keys even if their values are
		// constant, as the caller needs to be able to obtain
		// the values of all keys that it requested.
		if ks.valueState.isEvaluated() {
			gatherTopLevelKeyStates(topLevelKeyStates, ks)
		}
	}
	return topLevelKeyStates
}

// GetEvaluations returns a B-tree of evaluations, including graphlets
// for all provided KeyStates, including all of their transitive
// dependencies.
func (rc *RecursiveComputer[TReference, TMetadata]) GetEvaluations(ctx context.Context, keyStates []*KeyState[TReference, TMetadata]) (model_core.PatchedMessage[[]evaluationsNode, TMetadata], error) {
	rc.lock.RLock()
	topLevelKeyStates := rc.getTopLevelKeyStates(keyStates)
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
// up, or just its value. As the set of hoisted keys affects how
// graphlets are laid out, the tag key hashes of graphlets are derived
// from a separate GranularityTagKeyData message that also contains it.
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
	lookupResultMetadataEntry, err := rc.lookupResultCreator.WriteObject(
		ctx,
		rc.objectManager,
		model_core.BuildPatched(lookupResult),
		tagKeyHash.GetDecodingParameters(),
	)
	if err != nil {
		var badReference TReference
		return badReference, err
	}
	lookupResultReference := rc.objectManager.ReferenceObject(lookupResultMetadataEntry)
	return lookupResultReference, rc.tagStore.UpdateTag(ctx, tagKeyHash.Value, lookupResultReference)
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
// to be evaluated in the provided request mode.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveCachedKeys(ctx context.Context, keys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference], requester *KeyState[TReference, TMetadata], requestMode keyRequestMode) ([]*KeyState[TReference, TMetadata], bool, error) {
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
		ks, exists := rc.residentKeys.lookupLocked(keyReference)
		if exists && ks.keyMessageFetcher == nil {
			rc.attachKeyMessageFetcherLocked(ks, key, keyMessageFetcher)
		}
		rc.lock.Unlock()
		if !exists {
			// Key has not been requested before. Only
			// consult the base computer in this case.
			rc.lock.Lock()
			ks = rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher, requester, requestMode)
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
		rc.evaluationCreator,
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
		rc.graphletCreator,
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

	// Set if the evaluation function called TaintValue(), or if it
	// obtained the value of a tainted dependency. The value of the
	// key then cannot be written to the cache.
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
func (e *recursivelyComputingEnvironment[TReference, TMetadata]) getValueState(patchedKey model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], TMetadata]) (*KeyState[TReference, TMetadata], valueState[TReference, TMetadata], string) {
	rc := e.computer
	key := model_core.Unpatch(rc.objectManager, patchedKey)
	keyReference, err := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
	if err != nil {
		e.setError(util.StatusWrapf(err, "Cannot compute reference of key of type %s", key.Message.GetType().String()))
		return nil, nil, ""
	}
	keyMessageFetcher := &staticMessageFetcher[TReference, TMetadata]{
		message: key,
	}

	rc.lock.Lock()
	defer rc.lock.Unlock()

	ks := rc.getOrCreateKeyStateLocked(keyReference, key, keyMessageFetcher, e.keyState, rc.footprints.getRequestModeLocked(e.keyState, key))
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
		if isTainted(ks.valueState) {
			e.tainted = true
		}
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

func (e *recursivelyComputingEnvironment[TReference, TMetadata]) TaintValue() {
	e.tainted = true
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

// getGraphletLayoutLocked determines which dependencies of a key are
// stored above or below it. As this requires access to the value states
// of the dependencies, it must be called with the RecursiveComputer's
// lock held.
//
// Dependencies are hoisted if they are overridden, or if they are part
// of the set of hoisted keys that was provided by the client (see
// HoistedKeys). This allows clients to provide keys that are suitable
// for looking up graphlets. Whether other dependencies are hoisted or
// nested depends on the heights of their graphlets. Ones that are nested
// are replaced by their own hoisted dependencies.
//
// Results don't change once all dependencies have been evaluated. This
// function may thus be called once more when constructing the graphlet,
// so that the nested dependencies don't need to be tracked in the value
// state.
func (*RecursiveComputer[TReference, TMetadata]) getGraphletLayoutLocked(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata]) GraphletLayout[*KeyState[TReference, TMetadata]] {
	return NewGraphletLayout(ks, directVariableDependencies, &GraphletLayoutParameters[*KeyState[TReference, TMetadata]]{
		MustHoist: func(ksDep *KeyState[TReference, TMetadata]) bool {
			return ksDep.valueState.isOverridden() || ksDep.hoisted
		},
		GetHoistedDependencies: func(ksDep *KeyState[TReference, TMetadata]) []*KeyState[TReference, TMetadata] {
			return ksDep.valueState.getHoistedDependencies()
		},
		GetHeight: func(ksDep *KeyState[TReference, TMetadata]) uint32 {
			return ksDep.valueState.getGraphletHeight()
		},
	})
}

// newVariableDependenciesComputedValueState creates the value state of
// a key whose value has been obtained, and has a non-empty set of
// direct variable dependencies. The list of direct variable
// dependencies must be sorted by key reference. The caller computes
// the reference of the DependenciesHashRecord, as doing so fails if the
// value is too large to be stored.
func (rc *RecursiveComputer[TReference, TMetadata]) newVariableDependenciesComputedValueState(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference], dependenciesHashRecordReference object.LocalReference) *variableDependenciesComputedValueState[TReference, TMetadata] {
	if len(directVariableDependencies) == 0 {
		panic("key does not have any direct variable dependencies")
	}
	rc.lock.RLock()
	layout := rc.getGraphletLayoutLocked(ks, directVariableDependencies)
	impureKeys := rc.getImpureKeysLocked(ks, directVariableDependencies, layout.Nested)
	rc.lock.RUnlock()
	hoistedVariableDependencies := sortedKeyStates(layout.Hoisted)
	if len(hoistedVariableDependencies) == 0 {
		panic("key does not have any hoisted variable dependencies")
	}

	if ks.hasCachedGraphlets {
		// None of the graphlets in the cache could be reused,
		// meaning that all direct dependencies had to be looked
		// up. Upload the graphlets of the key and its direct
		// dependencies, so that builds containing similar
		// changes can reuse the ones that did not change.
		rc.lock.Lock()
		rc.requireGraphletUpload(ks)
		for _, ksDep := range directVariableDependencies {
			rc.requireGraphletUpload(ksDep)
		}
		rc.lock.Unlock()
	}

	return &variableDependenciesComputedValueState[TReference, TMetadata]{
		variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
			dependenciesHashRecordReference: dependenciesHashRecordReference,
			graphletHeight:                  layout.Height,
			impureKeys:                      impureKeys,
		},
		computedValueState: computedValueState[TReference, TMetadata]{
			value: value,
		},
		directVariableDependencies:  directVariableDependencies,
		hoistedVariableDependencies: hoistedVariableDependencies,
	}
}

// keyRequestMode describes how a key was first requested. It decides
// how the key obtains its value in builds that use footprints.
type keyRequestMode uint8

const (
	// The key was requested by the computation of another key, or
	// as a dependency of a key that is not one of the keys of the
	// result. It may obtain its graphlet by its footprint.
	keyRequestModeDefault keyRequestMode = iota
	// The key is one of the keys of the result: it was requested
	// by the client, or as a hoisted dependency by the lookup of the
	// graphlet of a key of the result. It obtains its value as it
	// would without footprints, so that builds without changes look
	// up the keys they would without footprints.
	keyRequestModeResult
	// The key is a path in a tree, narrowed from another path,
	// whose value is computed without a lookup. Its value is
	// computed from the value of the path it is narrowed from,
	// which is requested in the same way if it is narrowed too.
	keyRequestModeNarrowed
)

// getLookupRequestMode returns how keys are requested that a lookup of
// a key at a given granularity requests: the hoisted dependencies of a
// graphlet of a key of the result are keys of the result too.
func (ks *KeyState[TReference, TMetadata]) getLookupRequestMode(granularity cacheLookupGranularity) keyRequestMode {
	if ks.requestMode == keyRequestModeResult && granularity == cacheLookupGranularityGraphlet {
		return keyRequestModeResult
	}
	return keyRequestModeDefault
}

// keyList identifies the list of the RecursiveComputer by which a key
// is linked.
type keyList uint8

const (
	keyListNone keyList = iota
	keyListQueued
	keyListBlocked
	keyListEvaluating
	keyListEvaluated
	keyListUploading
	keyListCompleted
)

// keyStateList is a doubly linked list of keys. A key is linked by at
// most one list at a time, which KeyState.list names.
type keyStateList[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	head  KeyState[TReference, TMetadata]
	count uint64
	list  keyList
}

func (ksl *keyStateList[TReference, TMetadata]) init(list keyList) {
	ksl.head.previousKey = &ksl.head
	ksl.head.nextKey = &ksl.head
	ksl.list = list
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
	if ks.list != keyListNone {
		panic("element is already in a list")
	}
	ks.list = ksl.list

	ks.previousKey = &ksl.head
	ks.nextKey = ksl.head.nextKey
	ks.previousKey.nextKey = ks
	ks.nextKey.previousKey = ks
	ksl.count++
}

func (ksl *keyStateList[TReference, TMetadata]) pushLast(ks *KeyState[TReference, TMetadata]) {
	if ks.list != keyListNone {
		panic("element is already in a list")
	}
	ks.list = ksl.list

	ks.previousKey = ksl.head.previousKey
	ks.nextKey = &ksl.head
	ks.previousKey.nextKey = ks
	ks.nextKey.previousKey = ks
	ksl.count++
}

func (ksl *keyStateList[TReference, TMetadata]) remove(ks *KeyState[TReference, TMetadata]) {
	if ks.list != ksl.list {
		panic("element is not in this list")
	}
	if ksl.count == 0 {
		panic("invalid list element count")
	}
	ks.list = keyListNone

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
	// Keys that are overridden are created without a message
	// fetcher. It is set with the RecursiveComputer's lock held
	// when the key is first requested as a dependency, which is
	// before any code that reads it can obtain the KeyState.
	keyMessageFetcher messageFetcher[TReference, TMetadata]
	keyReference      object.LocalReference
	// Whether keys depending on this key hoist it, as opposed to
	// nesting it into their graphlets. This is the case if the
	// key is overridden, or if it is part of the set of hoisted
	// keys.
	hoisted bool
	// Whether computing the value of the key is trivial, meaning
	// that there is no point in looking up or storing its value in
	// the cache.
	isLookup bool
	// Whether the key is impure, meaning that its value is claimed
	// in storage before it is used. For keys that are overridden,
	// this is set together with the message fetcher.
	isImpure bool
	// Whether the key is the one through which all readers observe
	// the value of an impure key. For keys that are overridden,
	// this is set together with the message fetcher.
	identifiesImpure bool
	// How the key was first requested, which decides how its value
	// is obtained in builds that use footprints.
	requestMode keyRequestMode

	// Small variable fields. These are placed right after the small
	// constant fields, so that no space is wasted on padding. The
	// booleans must not be merged into a single bit field, as the
	// constant ones are read without holding the RecursiveComputer's
	// lock.

	// Whether the graphlet of the key must be uploaded, even if it
	// does not have the minimum height. This is the case if
	// subsequent builds are expected to look it up, which is when:
	//
	// - The key is part of the top level of the results, as opposed
	//   to being nested into the graphlets of other keys. Keys that
	//   must be hoisted always end up there. For other keys this is
	//   only known once all requested keys have been evaluated.
	// - The cache contained a graphlet of the key or one of the keys
	//   depending on it, but it could not be reused. If the build is
	//   repeated with similar changes, the same will happen again.
	// - It is hoisted from another graphlet for which this is set.
	mustUploadGraphlet bool
	// Whether the cache contains one or more graphlets of the key,
	// regardless of whether these can be reused. This field is only
	// accessed while evaluating the key.
	hasCachedGraphlets bool
	// The list by which the key is linked, if any.
	list     keyList
	restarts uint32

	// Pointers to siblings in the keyStateList. Both are nil if
	// list is keyListNone.
	previousKey *KeyState[TReference, TMetadata]
	nextKey     *KeyState[TReference, TMetadata]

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
// successfully, are variable, and are not tainted.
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
	// subsequent builds can skip computation. Results for which
	// having a cache entry is not worthwhile are not uploaded.
	//
	// This method is called once more if it is discovered that the
	// graphlet of the key must be uploaded after it has already
	// been processed. It should then only upload what was left out
	// previously.
	upload(
		ctx context.Context,
		rc *RecursiveComputer[TReference, TMetadata],
		ks *KeyState[TReference, TMetadata],
		mustUploadGraphlet bool,
	) (valueState[TReference, TMetadata], error)
	// Returns true if upload() writes anything into the cache,
	// given whether the graphlet of the key must be uploaded. The
	// result only changes if mustUploadGraphlet becomes set, or if
	// upload() returns a new value state. Keys for which it is
	// false don't need to be uploaded. This method is only called
	// against keys that have been evaluated.
	writesOnUpload(
		rc *RecursiveComputer[TReference, TMetadata],
		ks *KeyState[TReference, TMetadata],
		mustUploadGraphlet bool,
	) bool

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

	// Returns the keys that the previous attempt to evaluate the
	// key depended on, evaluated or not, if the key has not been
	// evaluated yet.
	getAttemptDependencies() []*KeyState[TReference, TMetadata]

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
	// one. This method may only be called if the key is not
	// tainted.
	getDependenciesHashRecordReference() object.LocalReference
	// Get the impure keys of the graphlet returned by getGraphlet().
	// Graphlets that are written list the claims to which they are
	// bound.
	getImpureKeys() *impureKeySet[TReference]
	// Get the number of levels of graphlets contained in the one
	// returned by getGraphlet(), including the graphlet itself. This
	// is used to prevent graphlets of keys that depend on this one
	// from becoming too tall. This method may only be called if
	// isVariableDependency() returns true and the key is not
	// tainted.
	getGraphletHeight() uint32

	// Returns true if the value state is an
	// injectedValueState, transitively depends on at
	// least one injectedValueState, or is a taintedValueState.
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

func (unevaluatedValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (unevaluatedValueState[TReference, TMetadata]) isEvaluated() bool {
	return false
}

func (unevaluatedValueState[TReference, TMetadata]) isOverridden() bool {
	return false
}

func (unevaluatedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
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

func (unevaluatedValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
	panic("key has not finished evaluating")
}

func (unevaluatedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not finished evaluating")
}

type computingValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// The dependencies that the previous attempt to compute the
	// value of the key obtained, evaluated or not. The first
	// directVariableDependenciesCount of them are the direct
	// variable dependencies that were evaluated, sorted by key
	// reference. They are followed by the dependencies that were
	// missing.
	dependencies                    []*KeyState[TReference, TMetadata]
	directVariableDependenciesCount int
}

func (vs *computingValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return vs.dependencies
}

func (computingValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return nil
}

func (vs *computingValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		hoistingValueState: hoistingValueState[TReference, TMetadata]{
			directVariableDependencies: vs.dependencies[:vs.directVariableDependenciesCount],
		},
		err: err,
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

func (evaluatedValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return nil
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

func (vs *earlyFailedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

// writesOnUpload returns false, as errors are never stored in the
// cache.
func (earlyFailedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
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

func (earlyFailedValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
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
	hoistingValueState[TReference, TMetadata]

	err error
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

// writesOnUpload returns false, as errors are never stored in the
// cache.
func (evaluationFailedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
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

func (evaluationFailedValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
	panic("key has not evaluated successfully")
}

func (evaluationFailedValueState[TReference, TMetadata]) isVariableDependency() bool {
	panic("key has not evaluated successfully")
}

func (vs *evaluationFailedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	graphlet, err := vs.buildHoistingGraphlet(ctx, rc, model_core.TopLevelMessage[[]byte, TReference]{})
	return vs, graphlet, err
}

// hoistingValueState is embedded into value states of keys whose value
// is never stored in the cache. As there is no point in giving the
// graphlets of such keys nested dependencies, all dependencies are
// hoisted.
type hoistingValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	directVariableDependencies []*KeyState[TReference, TMetadata]
}

// buildHoistingGraphlet builds a graphlet containing a given value, in
// which all dependencies are hoisted. Keys whose evaluation failed
// have no value, in which case the value is left empty.
func (vs *hoistingValueState[TReference, TMetadata]) buildHoistingGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) (model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	patchedGraphlet, err := rc.buildGraphlet(
		ctx,
		value,
		vs.directVariableDependencies,
		model_core.PatchedMessage[[]evaluationsNode, TMetadata]{},
	)
	if err != nil {
		return model_core.Message[model_evaluation_pb.GraphletView, TReference]{}, err
	}
	return model_core.Unpatch(rc.objectManager, model_core.BuildPatched(patchedGraphlet)).Decay(), nil
}

func (vs *hoistingValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return vs.directVariableDependencies
}

// taintedValueState is the value state of a key whose evaluation
// function called TaintValue(), or that obtained the value of a tainted
// key. Its value is returned to the keys that depend on it, but neither
// it nor anything derived from it is written to the cache: no initial
// lookup result, graphlet or value is uploaded, and no tag is written.
// It also cannot be used to look up cache entries of keys that depend
// on it, as subsequent builds would then obtain these entries without
// evaluating the tainted key.
type taintedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	computedValueState[TReference, TMetadata]
	hoistingValueState[TReference, TMetadata]
}

// isTainted returns whether the value of a key is tainted, meaning that
// it may not be written to the cache, nor be used to look up cache
// entries of keys that depend on it.
func isTainted[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](vs valueState[TReference, TMetadata]) bool {
	_, ok := vs.(*taintedValueState[TReference, TMetadata])
	return ok
}

func (vs *taintedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

// writesOnUpload returns false, as tainted values are never stored in
// the cache.
func (taintedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
}

func (vs *taintedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	// The graphlet is only needed to return the value to the
	// client, as it is never written to the cache.
	graphlet, err := vs.buildHoistingGraphlet(ctx, rc, vs.value)
	return vs, graphlet, err
}

func (taintedValueState[TReference, TMetadata]) getDependenciesHashRecordReference() object.LocalReference {
	panic("tainted keys cannot be used to look up cache entries")
}

func (taintedValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
	panic("tainted keys cannot be nested into graphlets of keys that depend on them")
}

func (taintedValueState[TReference, TMetadata]) getGraphletHeight() uint32 {
	panic("tainted keys cannot be nested into graphlets of keys that depend on them")
}

func (taintedValueState[TReference, TMetadata]) isVariableDependency() bool {
	return true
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

func (noDependenciesValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
	panic("key cannot be used as a dependency, as its value is not variable")
}

func (noDependenciesValueState[TReference, TMetadata]) isVariableDependency() bool {
	return false
}

type variableDependencyValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	dependenciesHashRecordReference object.LocalReference
	graphletHeight                  uint32
	// The impure keys of the graphlet (see getImpureKeysLocked()).
	impureKeys *impureKeySet[TReference]
}

func (vs *variableDependencyValueState[TReference, TMetadata]) getImpureKeys() *impureKeySet[TReference] {
	return vs.impureKeys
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
	rc.lock.RLock()
	layout := rc.getGraphletLayoutLocked(ks, vs.directVariableDependencies)
	rc.lock.RUnlock()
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
	if ks.isImpure {
		// The value of an impure key is its claim, and graphlets
		// of impure keys are never stored. This ensures a single
		// tag decides the value of the key.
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
	if granularity == cacheLookupGranularityValue && ks.isLookup {
		// Values of lookups are never written to the cache.
		return rc.fallBackCacheLookup(ctx, ks, granularity)
	}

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
		initial := model_core.Nested(rootLookupResult, rootLookupResult.Message.GetInitial())
		if granularity == cacheLookupGranularityGraphlet {
			ks.hasCachedGraphlets = true
			if newValueState, missingDependencies, ok := rc.footprints.startLookup(ctx, ks, initial); ok {
				return newValueState, missingDependencies
			}
		}
		return rc.continueCacheLookup(ctx, ks, granularity, initial)
	case model_evaluation_cache_pb.LookupResult_HitValue_case:
		if granularity != cacheLookupGranularityValue || ks.isImpure {
			// Impure keys always have variable
			// dependencies, and their values are claims.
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

// continueCacheLookup continues a cache lookup at a given granularity
// once the initial lookup result has been obtained, by obtaining the
// values of the dependencies it lists.
func (rc *RecursiveComputer[TReference, TMetadata]) continueCacheLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], granularity cacheLookupGranularity, initial model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	variableDependencyKeys, err := spill.GetList(
		ctx,
		rc.lookupResultInitialReader,
		initial,
		model_evaluation_cache_pb.LookupResult_InitialView.GetVariableDependencyKeys,
	)
	if err != nil {
		return &earlyFailedValueState[TReference, TMetadata]{
			err: err,
		}, nil
	}
	dependencies, ok, err := rc.resolveCachedKeys(ctx, variableDependencyKeys, ks, ks.getLookupRequestMode(granularity))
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

func (vs *lookingUpValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return vs.dependencies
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
			} else if vsDep.getError() != nil || !vsDep.isVariableDependency() || isTainted(vsDep) {
				// Tainted dependencies have a value that
				// may not be used to look up cache
				// entries. Fall back to a lookup at
				// value granularity, or to computing the
				// key, in which case it gets tainted as
				// well.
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
		lookupResult, lookupResultReference, found, err := rc.readLookupResult(ctx, tagKeyHash)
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
			dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			identifiedKeys, ok, err := rc.getIdentifiedKeys(ctx, ks, evaluation)
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			if !ok {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			impureKeys, ok, err := rc.bindListedClaims(
				ctx,
				model_core.Nested(hitGraphlet, hitGraphlet.Message.GetImpureEvaluations()),
				identifiedKeys,
				claimIdentity[TReference]{kind: IdentityIsIdentifyingValue, value: value},
			)
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			if !ok {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			return &variableDependenciesUploadedValueState[TReference, TMetadata]{
				variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
					dependenciesHashRecordReference: dependenciesHashRecordReference,
					graphletHeight:                  hitGraphlet.Message.GetHeight(),
					impureKeys:                      impureKeys,
				},
				hitGraphletLookupResultReference: lookupResultReference,
				hoistedVariableDependencies:      dependencies,
			}, nil
		case model_evaluation_cache_pb.LookupResult_HitImpureValue_case:
			if !ks.isImpure {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			// The claim that storage keeps.
			hitImpureValue, _, ok := rc.recordClaimIdentity(lookupResultReference, lookupResult)
			if !ok {
				// Malformed claim.
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(hitImpureValue, hitImpureValue.Message.GetEvaluation().GetValue()))
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			boundClaimReference, err := rc.settleClaim(ctx, ks.keyReference, tagKeyHash.Value, lookupResultReference)
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			if boundClaimReference.Value.GetLocalReference() != lookupResultReference.Value.GetLocalReference() {
				// Storage named another claim to this
				// evaluation while the tag was resolved
				// (e.g., when two lists disagreed). That
				// binding stays. Use its value.
				_, value, err = rc.readBoundClaim(ctx, boundClaimReference)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{
						err: err,
					}, nil
				}
			}
			dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
			if err != nil {
				return &earlyFailedValueState[TReference, TMetadata]{
					err: err,
				}, nil
			}
			newValueState := rc.newVariableDependenciesComputedValueState(ks, dependencies, value, dependenciesHashRecordReference)
			newValueState.valueIsCached = true
			return newValueState, nil
		case model_evaluation_cache_pb.LookupResult_HitValue_case:
			if vs.granularity != cacheLookupGranularityValue || ks.isImpure {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			value, err := model_core.FlattenOpaque(model_core.Nested(lookupResult, lookupResult.Message.GetHitValue()))
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}
			dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
			if err != nil {
				return rc.fallBackCacheLookup(ctx, ks, vs.granularity)
			}

			// We only obtained the value of the key, not its
			// graphlet. As we know the full set of direct
			// dependencies, the graphlet can be constructed
			// locally. There is no need to upload the value
			// to the cache once more.
			newValueState := rc.newVariableDependenciesComputedValueState(ks, dependencies, value, dependenciesHashRecordReference)
			newValueState.valueIsCached = true
			return newValueState, nil
		case model_evaluation_cache_pb.LookupResult_MissingDependencies_case:
			// The dependencies gathered up to this point
			// are insufficient to obtain a hit. Extend the
			// set of dependencies and perform another lookup.
			additionalDependencies, ok, err := rc.resolveCachedKeys(ctx, model_core.Nested(lookupResult, lookupResult.Message.GetMissingDependencies().GetElements()), ks, ks.getLookupRequestMode(vs.granularity))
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

func (*computingValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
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
					hoistingValueState: hoistingValueState[TReference, TMetadata]{
						directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
					},
					err: err,
				}, nil
			}
			// Return a new state instead of modifying this
			// one, as the state of a key may be read while it
			// is being evaluated.
			return &computingValueState[TReference, TMetadata]{
				dependencies:                    append(sortedKeyStates(e.directVariableDependencies), missingDependencies...),
				directVariableDependenciesCount: len(e.directVariableDependencies),
			}, missingDependencies
		}
		return &evaluationFailedValueState[TReference, TMetadata]{
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
			},
			err: err,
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
	// Values that are too large to be stored fail evaluation,
	// instead of failing the upload into the cache.
	if e.tainted {
		// Tainted values are not written to the cache, but are
		// still part of the graphlet that is returned to the
		// client. Apply the same limit as for other keys.
		hoistingValueState := hoistingValueState[TReference, TMetadata]{
			directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
		}
		if _, err := rc.computeDependenciesHashRecordReference(ks.keyReference, marshaledValue); err != nil {
			return &evaluationFailedValueState[TReference, TMetadata]{
				hoistingValueState: hoistingValueState,
				err:                err,
			}, nil
		}
		return &taintedValueState[TReference, TMetadata]{
			computedValueState: computedValueState[TReference, TMetadata]{
				value: marshaledValue,
			},
			hoistingValueState: hoistingValueState,
		}, nil
	}
	if len(e.directVariableDependencies) == 0 {
		if ks.isImpure {
			// Keys whose values are constant are not tracked
			// as dependencies. Keys depending on this one would
			// be cached without depending on its claim.
			return &evaluationFailedValueState[TReference, TMetadata]{
				err: status.Error(codes.InvalidArgument, "Key is impure, but does not depend on any keys for which overrides are present"),
			}, nil
		}
		// Check the size of the LookupResult that stores the
		// value in the cache. Its size can be computed without
		// marshaling it. This also applies to lookup keys,
		// whose values are not uploaded, so that the same limit
		// applies to every key.
		lookupResult := (&model_evaluation_cache_pb.LookupResultBuilder{}).
			SetHitValue(model_core.WrapTopLevelOpaque(marshaledValue).Message.Build()).
			Build()
		if err := rc.checkValueObjectSizeBytes(marshaledValue.OutgoingReferences.GetDegree(), int(lookupResult.SizeBytes())); err != nil {
			return &evaluationFailedValueState[TReference, TMetadata]{
				err: err,
			}, nil
		}
		return &noDependenciesComputedValueState[TReference, TMetadata]{
			computedValueState: computedValueState[TReference, TMetadata]{
				value: marshaledValue,
			},
		}, nil
	}
	if ks.isImpure {
		return rc.claimComputedValue(ctx, ks, key, e, marshaledValue), nil
	}
	if ks.identifiesImpure {
		// The value of the identifying key of an impure key must
		// be equal to the identity that the claim of the impure
		// key holds. If not, the claim object is corrupt.
		//
		// TODO: Replace such claims, so that subsequent builds
		// don't fail.
		rc.lock.RLock()
		var claims []impureClaim[TReference]
		var claimReferences []model_core.Decodable[TReference]
		for ksDep := range e.directVariableDependencies {
			if ksDep.isImpure && !ksDep.valueState.isOverridden() {
				claim := *rc.impureClaims[ksDep.keyReference]
				claims = append(claims, claim)
				claimReferences = append(claimReferences, claim.claimReference)
			}
		}
		rc.lock.RUnlock()
		err := rc.readClaimIdentities(ctx, claimReferences)
		if err == nil {
			valueIdentity := claimIdentity[TReference]{kind: IdentityIsIdentifyingValue, value: marshaledValue}
			rc.lock.RLock()
			for _, claim := range claims {
				if identity := rc.claimIdentities[claim.claimReference.Value.GetLocalReference()]; identity.kind == IdentityIsIdentifyingValue && !identity.equal(valueIdentity) {
					err = status.Errorf(codes.Internal, "Claim %s of impure key with reference %s holds another identity than the value of its identifying key", claim.claimReference.Value.GetLocalReference(), claim.keyReference)
					break
				}
			}
			rc.lock.RUnlock()
		}
		if err != nil {
			return &evaluationFailedValueState[TReference, TMetadata]{
				hoistingValueState: hoistingValueState[TReference, TMetadata]{
					directVariableDependencies: sortedKeyStates(e.directVariableDependencies),
				},
				err: err,
			}, nil
		}
	}

	// The DependenciesHashRecord contains the value and the
	// reference of the key, making it larger than the LookupResult
	// that stores the value in the cache. Computing its reference
	// therefore suffices to check the size of the value.
	directVariableDependencies := sortedKeyStates(e.directVariableDependencies)
	dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, marshaledValue)
	if err != nil {
		return &evaluationFailedValueState[TReference, TMetadata]{
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: directVariableDependencies,
			},
			err: err,
		}, nil
	}
	return rc.newVariableDependenciesComputedValueState(ks, directVariableDependencies, marshaledValue, dependenciesHashRecordReference), nil
}

// adoptingValueState is the value state of an impure key that is bound
// to a claim before it is computed. The value of the key is the value
// of the claim, which is used once the dependencies listed in the
// claim have been evaluated. If the claim is listed, it is written to
// storage first, together with the lookup results that lead to it, as
// storage may no longer hold it.
type adoptingValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// The direct variable dependencies listed in the claim, once
	// they have been read.
	directVariableDependencies []*KeyState[TReference, TMetadata]
}

func (vs *adoptingValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return vs.directVariableDependencies
}

func (vs *adoptingValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	fail := func(err error) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
		return &evaluationFailedValueState[TReference, TMetadata]{
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: vs.directVariableDependencies,
			},
			err: err,
		}, nil
	}
	claim, ok := rc.getImpureClaim(ks)
	if !ok || claim.failed {
		panic("key is not bound to a claim")
	}
	hitImpureValue, value, err := rc.readBoundClaim(ctx, claim.claimReference)
	if err != nil {
		return fail(err)
	}

	dependencies := vs.directVariableDependencies
	if dependencies == nil {
		dependencyKeys, err := spill.GetList(ctx, rc.evaluationReader, model_core.Nested(hitImpureValue, hitImpureValue.Message.GetEvaluation()), model_evaluation_pb.EvaluationView.GetDirectVariableDependencyKeys)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to read dependencies of claim"))
		}
		dependencies, ok, err = rc.resolveCachedKeys(ctx, dependencyKeys, ks, keyRequestModeDefault)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to read dependencies of claim"))
		}
		if !ok {
			return fail(status.Error(codes.Internal, "Claim to which the key is bound has malformed dependencies"))
		}
	}
	var unevaluatedDependencies []*KeyState[TReference, TMetadata]
	hasTaintedDependencies := false
	rc.lock.RLock()
	for _, ksDep := range dependencies {
		if vsDep := ksDep.valueState; !vsDep.isEvaluated() {
			unevaluatedDependencies = append(unevaluatedDependencies, ksDep)
		} else if isTainted(vsDep) {
			hasTaintedDependencies = true
		} else if err := vsDep.getError(); err != nil {
			rc.lock.RUnlock()
			return fail(NestedError[TReference, TMetadata]{
				KeyState: ksDep,
				Err:      err,
			})
		} else if !vsDep.isVariableDependency() {
			rc.lock.RUnlock()
			return fail(status.Error(codes.Internal, "Claim to which the key is bound has dependencies that are not variable"))
		}
	}
	rc.lock.RUnlock()
	if len(unevaluatedDependencies) > 0 {
		return &adoptingValueState[TReference, TMetadata]{
			directVariableDependencies: dependencies,
		}, unevaluatedDependencies
	}

	if hasTaintedDependencies {
		// Values of tainted keys can't be used to compute the
		// key of the tag that holds the claim. Use the value of
		// the claim, but taint the key, so that nothing derived
		// from it is written to the cache.
		return &taintedValueState[TReference, TMetadata]{
			computedValueState: computedValueState[TReference, TMetadata]{
				value: value,
			},
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: dependencies,
			},
		}, nil
	}

	if !claim.confirmed {
		// Storage did not name the claim to this evaluation.
		// Write it, so that subsequent lookups find it. The
		// lookup results leading to it are written when the key
		// is uploaded.
		tagKeyHash, err := rc.computeClaimTagKeyHash(ks, dependencies)
		if err != nil {
			return fail(err)
		}
		keptClaimReference, err := rc.writeListedClaim(ctx, &claim, tagKeyHash)
		if err != nil {
			return fail(err)
		}
		boundClaimReference, err := rc.settleClaim(ctx, ks.keyReference, claim.tagKeyHash, keptClaimReference)
		if err != nil {
			return fail(err)
		}
		if boundClaimReference.Value.GetLocalReference() != claim.claimReference.Value.GetLocalReference() {
			_, value, err = rc.readBoundClaim(ctx, boundClaimReference)
			if err != nil {
				return fail(err)
			}
		}
	}

	dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
	if err != nil {
		return fail(err)
	}
	newValueState := rc.newVariableDependenciesComputedValueState(ks, dependencies, value, dependenciesHashRecordReference)
	newValueState.valueIsCached = claim.confirmed
	return newValueState, nil
}

func (adoptingValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (adoptingValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	// The claim is to be used, even if the key is part of a cycle.
	return nil
}

func (vs *adoptingValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		hoistingValueState: hoistingValueState[TReference, TMetadata]{
			directVariableDependencies: vs.directVariableDependencies,
		},
		err: err,
	}
}

func (vs *adoptingValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (adoptingValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// computeClaimTagKeyHash computes the hash of the key of the tag
// holding the claims of an impure key. This is the tag at the end of
// the key's chain of lookup results, at which all direct variable
// dependencies have been gathered. It can thus be computed without
// reading the chain. The list of direct variable dependencies must be
// sorted by key reference.
func (rc *RecursiveComputer[TReference, TMetadata]) computeClaimTagKeyHash(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata]) (model_tag.DecodableKeyHash, error) {
	rc.lock.RLock()
	dependenciesHash := computeDependenciesHash(directVariableDependencies, cacheLookupGranularityValue)
	rc.lock.RUnlock()
	return rc.getCacheLookupTagKeyHash(ks, cacheLookupGranularityValue, dependenciesHash[:])
}

// claimComputedValue claims a value that was computed for an impure
// key in storage. It waits for storage to answer which claim it keeps,
// and returns a value state containing the value of the claim to which
// the key is bound afterwards (see settleClaim()). The value thus only
// becomes visible once storage has answered, and the value that is
// used is the one that storage keeps. Only the claim is awaited. The
// lookup results leading to it are written when the key is uploaded.
//
// If the key was bound to a listed claim while its value was computed,
// that claim is written instead, as values derived from it may be in
// use already.
//
// If storage keeps another claim than the computed value, the computed
// value is a run that lost. As nothing has read it, it is discarded.
func (rc *RecursiveComputer[TReference, TMetadata]) claimComputedValue(ctx context.Context, ks *KeyState[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], e *recursivelyComputingEnvironment[TReference, TMetadata], value model_core.TopLevelMessage[[]byte, TReference]) valueState[TReference, TMetadata] {
	directVariableDependencies := sortedKeyStates(e.directVariableDependencies)
	fail := func(err error) valueState[TReference, TMetadata] {
		return &evaluationFailedValueState[TReference, TMetadata]{
			hoistingValueState: hoistingValueState[TReference, TMetadata]{
				directVariableDependencies: directVariableDependencies,
			},
			err: err,
		}
	}
	identityKind, identity, err := rc.base.GetIdentity(ctx, key, value, e)
	if err != nil {
		return fail(util.StatusWrap(err, "Failed to compute identity of value"))
	}
	ownIdentity := claimIdentity[TReference]{kind: identityKind}
	switch identityKind {
	case IdentityIsValue, IdentityIsUnknown:
		ownIdentity.value = value
	case IdentityIsIdentifyingValue:
		ownIdentity.value = model_core.UnpatchPayload(rc.objectManager, identity)
	default:
		panic("unknown identity kind")
	}
	listed, isBound := rc.getImpureClaim(ks)
	writeListedClaim := isBound && !listed.confirmed && !listed.failed

	claimTagKeyHash, err := rc.computeClaimTagKeyHash(ks, directVariableDependencies)
	if err != nil {
		return fail(err)
	}
	var ownClaimReference, keptClaimReference model_core.Decodable[TReference]
	if writeListedClaim {
		keptClaimReference, err = rc.writeListedClaim(ctx, &listed, claimTagKeyHash)
		if err != nil {
			return fail(err)
		}
	} else {
		claim, err := rc.buildClaim(ctx, value, directVariableDependencies, ownIdentity)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to write claim"))
		}
		claimMetadataEntry, err := rc.lookupResultCreator.WriteObject(
			ctx,
			rc.objectManager,
			model_core.BuildPatched(claim),
			claimTagKeyHash.GetDecodingParameters(),
		)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to write claim"))
		}
		ownClaimReference = model_core.CopyDecodable(claimTagKeyHash, rc.objectManager.ReferenceObject(claimMetadataEntry))
		keptReference, err := rc.tagStore.ClaimTag(ctx, claimTagKeyHash.Value, ownClaimReference.Value)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to claim value"))
		}
		keptClaimReference = model_core.CopyDecodable(claimTagKeyHash, keptReference)
	}

	ownClaimIsKept := !writeListedClaim && keptClaimReference.Value.GetLocalReference() == ownClaimReference.Value.GetLocalReference()
	if ownClaimIsKept {
		rc.claimsOwn.Inc()
		rc.lock.Lock()
		rc.claimIdentities[ownClaimReference.Value.GetLocalReference()] = ownIdentity
		rc.lock.Unlock()
	} else {
		// Storage keeps another claim. The computed value is a
		// run that lost.
		_, keptIdentity, ok, err := rc.readClaim(ctx, keptClaimReference)
		if err != nil {
			return fail(util.StatusWrap(err, "Failed to read claim that storage keeps"))
		}
		if !ok {
			// TODO: Replace malformed claims.
			return fail(status.Error(codes.Internal, "Storage keeps a malformed claim"))
		}
		if keptIdentity.equal(ownIdentity) {
			rc.claimsAdoptedSameIdentity.Inc()
		} else {
			// TODO: Keep the provenance of the run that
			// lost, as its result differs.
			rc.claimsAdoptedOtherIdentity.Inc()
			log.Printf("Key with reference %s: claim %s is used, while this build computed a value with another identity", ks.keyReference, keptClaimReference.Value.GetLocalReference())
		}
	}

	boundClaimReference, err := rc.settleClaim(ctx, ks.keyReference, claimTagKeyHash.Value, keptClaimReference)
	if err != nil {
		return fail(err)
	}
	if boundClaimReference.Value.GetLocalReference() != keptClaimReference.Value.GetLocalReference() {
		// Storage named another claim to this evaluation before.
		// Use its value.
		//
		// TODO: Keep the provenance of the computed value if
		// it has another identity than that claim.
		ownClaimIsKept = false
	}
	if !ownClaimIsKept {
		_, value, err = rc.readBoundClaim(ctx, boundClaimReference)
		if err != nil {
			return fail(err)
		}
	}

	dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
	if err != nil {
		return fail(err)
	}

	// The lookup results leading to the claim are written when the
	// key is uploaded.
	return rc.newVariableDependenciesComputedValueState(ks, directVariableDependencies, value, dependenciesHashRecordReference)
}

// bindConfirmedClaimLocked binds an impure key to the claim that storage
// named to this evaluation. This function must be called with the
// RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) bindConfirmedClaimLocked(keyReference object.LocalReference, tagKeyHash [sha256.Size]byte, claimReference model_core.Decodable[TReference]) {
	claim, ok := rc.impureClaims[keyReference]
	if !ok {
		claim = &impureClaim[TReference]{keyReference: keyReference}
		rc.impureClaims[keyReference] = claim
	}
	if ok && !claim.failed && (claim.tagKeyHash != tagKeyHash || claim.claimReference.Value.GetLocalReference() != claimReference.Value.GetLocalReference()) {
		rc.claimRebinds++
	}
	claim.tagKeyHash = tagKeyHash
	claim.claimReference = claimReference
	claim.confirmed = true
	claim.failed = false
}

// getImpureClaim returns a copy of the claim to which an impure key is
// bound, if any.
func (rc *RecursiveComputer[TReference, TMetadata]) getImpureClaim(ks *KeyState[TReference, TMetadata]) (impureClaim[TReference], bool) {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	claim, ok := rc.impureClaims[ks.keyReference]
	if !ok {
		return impureClaim[TReference]{}, false
	}
	return *claim, true
}

// getClaimTagKeyHash returns the hash of the key of the tag holding the
// claims of an impure key, including the decoding parameters of
// objects that it references.
func (c *impureClaim[TReference]) getClaimTagKeyHash() model_tag.DecodableKeyHash {
	return model_core.CopyDecodable(c.claimReference, c.tagKeyHash)
}

// readClaim reads a claim object, and records its identity. If it is
// malformed, false is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) readClaim(ctx context.Context, claimReference model_core.Decodable[TReference]) (model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference], claimIdentity[TReference], bool, error) {
	lookupResult, err := rc.lookupResultReader.ReadObject(ctx, claimReference)
	if err != nil {
		return model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference]{}, claimIdentity[TReference]{}, false, err
	}
	hitImpureValue, identity, ok := rc.recordClaimIdentity(claimReference, lookupResult)
	return hitImpureValue, identity, ok, nil
}

// recordClaimIdentity records the identity of a claim object that has
// been read, and returns the HitImpureValue message that it contains.
// If it is malformed, false is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) recordClaimIdentity(claimReference model_core.Decodable[TReference], lookupResult model_core.Message[model_evaluation_cache_pb.LookupResultView, TReference]) (model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference], claimIdentity[TReference], bool) {
	hitImpureValue := model_core.Nested(lookupResult, lookupResult.Message.GetHitImpureValue())
	identity, ok := getClaimIdentity(hitImpureValue)
	if ok {
		rc.lock.Lock()
		rc.claimIdentities[claimReference.Value.GetLocalReference()] = identity
		rc.lock.Unlock()
	}
	return hitImpureValue, identity, ok
}

// readBoundClaim reads the claim to which an impure key is bound, and
// the value that it holds.
func (rc *RecursiveComputer[TReference, TMetadata]) readBoundClaim(ctx context.Context, claimReference model_core.Decodable[TReference]) (model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference], model_core.TopLevelMessage[[]byte, TReference], error) {
	hitImpureValue, _, ok, err := rc.readClaim(ctx, claimReference)
	if err != nil {
		return model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference]{}, model_core.TopLevelMessage[[]byte, TReference]{}, util.StatusWrap(err, "Failed to read claim to which the key is bound")
	}
	if !ok {
		return model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference]{}, model_core.TopLevelMessage[[]byte, TReference]{}, status.Error(codes.Internal, "Claim to which the key is bound is malformed")
	}
	value, err := model_core.FlattenOpaque(model_core.Nested(hitImpureValue, hitImpureValue.Message.GetEvaluation().GetValue()))
	if err != nil {
		return model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference]{}, model_core.TopLevelMessage[[]byte, TReference]{}, util.StatusWrap(err, "Invalid value in claim to which the key is bound")
	}
	return hitImpureValue, value, nil
}

// readClaimIdentities reads the identities of claim objects that have
// not been read before. Claim objects that are malformed or absent get
// an identity that is equal to no identity.
func (rc *RecursiveComputer[TReference, TMetadata]) readClaimIdentities(ctx context.Context, claimReferences []model_core.Decodable[TReference]) error {
	for _, claimReference := range claimReferences {
		rc.lock.RLock()
		_, ok := rc.claimIdentities[claimReference.Value.GetLocalReference()]
		rc.lock.RUnlock()
		if ok {
			continue
		}
		if _, _, ok, err := rc.readClaim(ctx, claimReference); err != nil && status.Code(err) != codes.NotFound {
			return err
		} else if !ok {
			rc.lock.Lock()
			rc.claimIdentities[claimReference.Value.GetLocalReference()] = claimIdentity[TReference]{malformed: true}
			rc.lock.Unlock()
		}
	}
	return nil
}

// settleClaim binds an impure key to the claim that storage named to
// this evaluation, s, and returns the claim to which the key is bound
// afterwards:
//
//   - If the key is not bound, it is bound to s.
//   - If the key is bound to a listed claim that has the identity of s,
//     the binding moves to s, as values derived from the listed claim
//     are the same. If the identity differs, the evaluation is
//     superseded.
//   - If storage named another claim to the evaluation before, that
//     binding stays.
func (rc *RecursiveComputer[TReference, TMetadata]) settleClaim(ctx context.Context, keyReference object.LocalReference, tagKeyHash [sha256.Size]byte, s model_core.Decodable[TReference]) (model_core.Decodable[TReference], error) {
	for {
		rc.lock.Lock()
		claim, ok := rc.impureClaims[keyReference]
		if !ok || claim.failed || (!claim.confirmed && claim.claimReference.Value.GetLocalReference() == s.Value.GetLocalReference()) {
			rc.bindConfirmedClaimLocked(keyReference, tagKeyHash, s)
			rc.lock.Unlock()
			return s, nil
		}
		if claim.confirmed {
			claimReference := claim.claimReference
			rc.lock.Unlock()
			return claimReference, nil
		}
		listedReference := claim.claimReference
		listedIdentity, okListed := rc.claimIdentities[listedReference.Value.GetLocalReference()]
		keptIdentity, okKept := rc.claimIdentities[s.Value.GetLocalReference()]
		if okListed && okKept {
			if listedIdentity.equal(keptIdentity) {
				rc.bindConfirmedClaimLocked(keyReference, tagKeyHash, s)
				rc.lock.Unlock()
				return s, nil
			}
			// Storage keeps a claim that has another
			// identity than the listed claim that the
			// evaluation used.
			if !rc.superseded {
				recursiveComputerSupersededTotal.Inc()
			}
			rc.superseded = true
			rc.supersedingKeys[keyReference] = struct{}{}
			rc.lock.Unlock()
			return model_core.Decodable[TReference]{}, errSuperseded
		}
		rc.lock.Unlock()
		if err := rc.readClaimIdentities(ctx, []model_core.Decodable[TReference]{listedReference, s}); err != nil {
			return model_core.Decodable[TReference]{}, err
		}
	}
}

// writeListedClaim writes a claim to which an impure key is bound, but
// that storage did not name to this evaluation, so that subsequent
// lookups find it. It is written under the tag computed from the
// dependencies of the key's value, to which the claim must belong.
// Otherwise a claim whose dependencies belong to another tag would be
// stored under it. The claim that storage keeps afterwards is returned.
func (rc *RecursiveComputer[TReference, TMetadata]) writeListedClaim(ctx context.Context, listed *impureClaim[TReference], tagKeyHash model_tag.DecodableKeyHash) (model_core.Decodable[TReference], error) {
	if tagKeyHash.Value != listed.tagKeyHash {
		return model_core.Decodable[TReference]{}, status.Error(codes.Internal, "Claim to which the key is bound belongs to another tag")
	}
	keptReference, err := rc.tagStore.ClaimTag(ctx, tagKeyHash.Value, listed.claimReference.Value)
	if err != nil {
		return model_core.Decodable[TReference]{}, util.StatusWrap(err, "Failed to claim value")
	}
	return model_core.CopyDecodable(tagKeyHash, keptReference), nil
}

// resolveClaim returns the claim that storage keeps for an impure key.
// If storage keeps no claim whose objects are present, the provided
// claim is written, and the claim that storage keeps afterwards is
// returned.
func (rc *RecursiveComputer[TReference, TMetadata]) resolveClaim(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash, claimReference model_core.Decodable[TReference]) (model_core.Decodable[TReference], error) {
	keptReference, err := model_tag.ResolveDecodableTag(ctx, rc.tagStore, tagKeyHash)
	if status.Code(err) == codes.NotFound {
		var reference TReference
		reference, err = rc.tagStore.ClaimTag(ctx, tagKeyHash.Value, claimReference.Value)
		keptReference = model_core.CopyDecodable(tagKeyHash, reference)
	}
	return keptReference, err
}

// getImpureKeysLocked returns the impure keys of a graphlet: the impure
// keys that are the root of the graphlet or nested in it at any depth,
// or whose identifying key is. These are the root itself if it is
// impure, the impure key that the root identifies, and the impure keys
// of the graphlets of nested dependencies. Overridden keys are not
// included, as their values are part of the tag keys of graphlets.
//
// This function must be called with the RecursiveComputer's lock
// held.
func (rc *RecursiveComputer[TReference, TMetadata]) getImpureKeysLocked(ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata], nestedDependencies map[*KeyState[TReference, TMetadata]]struct{}) *impureKeySet[TReference] {
	// Only allocate if the graphlet has impure keys, as most
	// graphlets don't.
	var sets []*impureKeySet[TReference]
	addBoundKey := func(ksImpure *KeyState[TReference, TMetadata]) {
		claim, ok := rc.impureClaims[ksImpure.keyReference]
		if !ok {
			panic("impure key in graphlet is not bound")
		}
		sets = append(sets, &impureKeySet[TReference]{claims: []*impureClaim[TReference]{claim}})
	}
	if ks.isImpure {
		addBoundKey(ks)
	} else if ks.identifiesImpure {
		for _, ksDep := range directVariableDependencies {
			if ksDep.isImpure && !ksDep.valueState.isOverridden() {
				addBoundKey(ksDep)
			}
		}
	}
	for ksDep := range nestedDependencies {
		if set := ksDep.valueState.getImpureKeys(); set != nil {
			sets = append(sets, set)
		}
	}
	return rc.unionImpureKeySets(sets)
}

// bindListedClaims reads the list of claims of a graphlet that was hit,
// and checks them against the claims to which the evaluation is bound.
// If all of them have the same identities, impure keys that are not
// bound yet are bound to the claims that the list names, and the impure
// keys of the graphlet are returned. Otherwise, or if the list is
// malformed, false is returned, meaning that the graphlet can't be
// used.
//
// The claims listed for identifiedKeys, the impure keys of which the
// root of the graphlet is the identifying key, must have the identity
// rootIdentity. Otherwise the graphlet can't be used either.
func (rc *RecursiveComputer[TReference, TMetadata]) bindListedClaims(ctx context.Context, impureEvaluations model_core.Message[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView], TReference], identifiedKeys map[object.LocalReference]struct{}, rootIdentity claimIdentity[TReference]) (*impureKeySet[TReference], bool, error) {
	if !impureEvaluations.Message.IsSet() {
		return nil, true, nil
	}

	// Lists of more than one claim are stored in an object, which
	// graphlets having the same impure keys share. If the list was
	// accepted before, its keys are bound to claims with the
	// identities it lists.
	elements := model_core.Nested(impureEvaluations, impureEvaluations.Message.GetElements())
	var listReference model_core.Decodable[TReference]
	isObject := false
	if elements.Message.Len() == 1 {
		if node := elements.Message.At(0); node.WhichLevel() == model_core_btree_pb.Node_Parent_case {
			parent := node.GetParent()
			var err error
			listReference, err = model_core.FlattenDecodableReference(model_core.Nested(elements, parent.GetReference()))
			if err != nil {
				return nil, false, nil
			}
			isObject = true
			rc.lock.RLock()
			impureKeys, ok := rc.acceptedImpureEvaluations[listReference.Value.GetLocalReference()]
			rc.lock.RUnlock()
			if ok {
				// The impure keys of which the root of
				// the graphlet is the identifying key
				// must still be bound to claims with the
				// identity of the root's value.
				var claimReferences []model_core.Decodable[TReference]
				rc.lock.RLock()
				for keyReference := range identifiedKeys {
					if i, ok := slices.BinarySearchFunc(impureKeys.claims, keyReference, func(claim *impureClaim[TReference], keyReference object.LocalReference) int {
						return bytes.Compare(claim.keyReference.GetRawReference(), keyReference.GetRawReference())
					}); ok {
						claimReferences = append(claimReferences, impureKeys.claims[i].claimReference)
					}
				}
				rc.lock.RUnlock()
				if err := rc.readClaimIdentities(ctx, claimReferences); err != nil {
					return nil, false, err
				}
				rc.lock.RLock()
				for _, claimReference := range claimReferences {
					if identity := rc.claimIdentities[claimReference.Value.GetLocalReference()]; !identity.equal(rootIdentity) {
						rc.lock.RUnlock()
						return nil, false, nil
					}
				}
				rc.lock.RUnlock()
				return impureKeys, true, nil
			}
		}
	}

	leaves, err := btree.AllLeavesByLevel(ctx, rc.impureEvaluationsReader, elements)
	if err != nil {
		return nil, false, err
	}
	listedClaims := make([]impureClaim[TReference], 0, len(leaves))
	var previousKeyReference []byte
	for _, impureEvaluation := range leaves {
		keyReference, err := rc.referenceFormat.NewLocalReference(impureEvaluation.Message.GetKeyReference())
		if err != nil {
			return nil, false, nil
		}
		rawKeyReference := keyReference.GetRawReference()
		if bytes.Compare(previousKeyReference, rawKeyReference) >= 0 {
			return nil, false, nil
		}
		previousKeyReference = rawKeyReference
		tagKeyHash := impureEvaluation.Message.GetClaimTagKeyHash()
		if len(tagKeyHash) != sha256.Size {
			return nil, false, nil
		}
		claimReference, err := model_core.FlattenDecodableReference(model_core.Nested(impureEvaluation, impureEvaluation.Message.GetClaimReference()))
		if err != nil {
			return nil, false, nil
		}
		listedClaims = append(listedClaims, impureClaim[TReference]{
			keyReference:   keyReference,
			tagKeyHash:     [sha256.Size]byte(tagKeyHash),
			claimReference: claimReference,
		})
	}
	if len(listedClaims) == 0 {
		return nil, true, nil
	}

	if rc.verifyListedClaims {
		// This is the second attempt of a build. Bind impure
		// keys listed by the graphlet that are not bound yet to
		// the claims that storage keeps, so that it uses no
		// listed claims.
		rc.lock.RLock()
		var unboundClaims []impureClaim[TReference]
		for _, listedClaim := range listedClaims {
			if ks, ok := rc.residentKeys.lookupLocked(listedClaim.keyReference); ok && ks.valueState.isOverridden() {
				continue
			}
			if _, ok := rc.impureClaims[listedClaim.keyReference]; !ok {
				unboundClaims = append(unboundClaims, listedClaim)
			}
		}
		rc.lock.RUnlock()

		keptReferences := make([]model_core.Decodable[TReference], len(unboundClaims))
		group, groupCtx := errgroup.WithContext(ctx)
		for i, unboundClaim := range unboundClaims {
			group.Go(func() error {
				var err error
				keptReferences[i], err = rc.resolveClaim(groupCtx, unboundClaim.getClaimTagKeyHash(), unboundClaim.claimReference)
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return nil, false, err
		}

		rc.lock.Lock()
		for i, unboundClaim := range unboundClaims {
			if _, ok := rc.impureClaims[unboundClaim.keyReference]; !ok {
				rc.bindConfirmedClaimLocked(unboundClaim.keyReference, unboundClaim.tagKeyHash, keptReferences[i])
			}
		}
		rc.lock.Unlock()
	}

	for {
		// Compare the listed claims against the ones to which
		// the evaluation is bound.
		var unknownIdentities []model_core.Decodable[TReference]
		var conflictingListedClaims []impureClaim[TReference]
		conflict := false
		rc.lock.Lock()
		for i := range listedClaims {
			listedClaim := &listedClaims[i]
			if ks, ok := rc.residentKeys.lookupLocked(listedClaim.keyReference); ok && ks.valueState.isOverridden() {
				// The graphlet was derived from a claim,
				// while this evaluation has another value.
				conflict = true
				continue
			}
			if _, ok := identifiedKeys[listedClaim.keyReference]; ok {
				if listedIdentity, ok := rc.claimIdentities[listedClaim.claimReference.Value.GetLocalReference()]; !ok {
					unknownIdentities = append(unknownIdentities, listedClaim.claimReference)
				} else if !listedIdentity.equal(rootIdentity) {
					// The graphlet's root was not
					// derived from the claim.
					conflict = true
					continue
				}
			}
			claim, ok := rc.impureClaims[listedClaim.keyReference]
			if !ok || claim.claimReference.Value.GetLocalReference() == listedClaim.claimReference.Value.GetLocalReference() {
				continue
			}
			if claim.failed {
				// The key has no value in this
				// evaluation, or one that is tainted.
				conflict = true
				continue
			}
			listedIdentity, okListed := rc.claimIdentities[listedClaim.claimReference.Value.GetLocalReference()]
			boundIdentity, okBound := rc.claimIdentities[claim.claimReference.Value.GetLocalReference()]
			if !okListed {
				unknownIdentities = append(unknownIdentities, listedClaim.claimReference)
			}
			if !okBound {
				unknownIdentities = append(unknownIdentities, claim.claimReference)
			}
			if okListed && okBound && !listedIdentity.equal(boundIdentity) {
				conflict = true
				if !claim.confirmed {
					conflictingListedClaims = append(conflictingListedClaims, *claim)
				}
			}
		}
		if len(unknownIdentities) == 0 && !conflict {
			// The graphlet can be used. Bind the impure keys
			// that are not bound yet to the claims it lists.
			claims := make([]*impureClaim[TReference], 0, len(listedClaims))
			listsBoundClaims := true
			for _, listedClaim := range listedClaims {
				claim, ok := rc.impureClaims[listedClaim.keyReference]
				if !ok {
					claim = &listedClaim
					rc.impureClaims[listedClaim.keyReference] = claim
				} else if claim.tagKeyHash != listedClaim.tagKeyHash || claim.claimReference.Value.GetLocalReference() != listedClaim.claimReference.Value.GetLocalReference() {
					listsBoundClaims = false
				}
				claims = append(claims, claim)
			}
			claimRebinds := rc.claimRebinds
			rc.lock.Unlock()

			impureKeys := rc.internImpureKeySet(claims)
			if isObject {
				// Graphlets that are written with the
				// same impure keys can refer to the list
				// if it names the claims to which the
				// keys are bound.
				if listsBoundClaims && impureKeys.list.Load() == nil {
					impureKeys.list.Store(&impureEvaluationsObject[TReference]{
						reference:    listReference,
						claimRebinds: claimRebinds,
					})
				}
				rc.lock.Lock()
				rc.acceptedImpureEvaluations[listReference.Value.GetLocalReference()] = impureKeys
				rc.lock.Unlock()
			}
			return impureKeys, true, nil
		}
		rc.lock.Unlock()
		if len(unknownIdentities) == 0 {
			// The graphlet was derived from claims that
			// have other identities than the ones to which
			// the evaluation is bound. If a conflicting key
			// is only bound by a list, storage decides which
			// one is used: the key is bound to the claim that
			// storage keeps if it has the identity of the
			// listed claim, and the evaluation is superseded
			// otherwise.
			for _, claim := range conflictingListedClaims {
				keptReference, err := rc.resolveClaim(ctx, claim.getClaimTagKeyHash(), claim.claimReference)
				if err != nil {
					return nil, false, err
				}
				if _, err := rc.settleClaim(ctx, claim.keyReference, claim.tagKeyHash, keptReference); err != nil {
					return nil, false, err
				}
			}
			return nil, false, nil
		}
		if err := rc.readClaimIdentities(ctx, unknownIdentities); err != nil {
			return nil, false, err
		}
	}
}

// getIdentifiedKeys returns the references of the impure keys of which
// a key is the identifying key, given the evaluation of the key in a
// graphlet that is hit. If the root of the graphlet is the identifying
// key of an impure key, its value must be the identity of the claim
// that is listed for it. False is returned if the evaluation is
// malformed.
func (rc *RecursiveComputer[TReference, TMetadata]) getIdentifiedKeys(ctx context.Context, ks *KeyState[TReference, TMetadata], evaluation model_core.Message[model_evaluation_pb.EvaluationView, TReference]) (map[object.LocalReference]struct{}, bool, error) {
	if !ks.identifiesImpure {
		return nil, true, nil
	}
	dependencyKeys, err := spill.GetList(ctx, rc.evaluationReader, evaluation, model_evaluation_pb.EvaluationView.GetDirectVariableDependencyKeys)
	if err != nil {
		return nil, false, err
	}
	return rc.getCachedKeyReferences(ctx, dependencyKeys)
}

// impureEvaluationsNode is a node of a B-tree of type
// ImpureEvaluations that is under construction.
type impureEvaluationsNode = btree.Node[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView, struct{}]

// impureEvaluationsMinimumSizeBytes is the minimum size of the objects
// of lists of claims. It is lower than that of other B-trees, so that
// the lists of sets of impure keys that differ in few keys share most
// of their objects. Every object that references a claim makes storage
// check that the claim is present when the object is written.
const impureEvaluationsMinimumSizeBytes = 1024

// getImpureEvaluationsChunkingParameters returns the chunking
// parameters of lists of claims, given the ones of other B-trees. The
// horizon is 8 times the minimum size, which is the ratio that clients
// use for other B-trees.
func getImpureEvaluationsChunkingParameters(chunkingParameters chunking.Parameters) chunking.Parameters {
	if chunkingParameters.GetMinimumSizeBytes() <= impureEvaluationsMinimumSizeBytes {
		return chunkingParameters
	}
	return util.Must(chunking.NewParameters(impureEvaluationsMinimumSizeBytes, 8*impureEvaluationsMinimumSizeBytes, chunkingParameters.GetReferenceFormat()))
}

// buildImpureEvaluations builds the list of claims from which a
// graphlet was derived, containing the claims to which its impure keys
// are bound. A single claim is listed inline. Otherwise the list
// consists of a parent node referring to an object that holds the
// claims, which is shared by all graphlets written by this evaluation
// that have the same impure keys.
func (rc *RecursiveComputer[TReference, TMetadata]) buildImpureEvaluations(ctx context.Context, impureKeys *impureKeySet[TReference]) (model_core.PatchedMessage[protorecord.Built[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]], TMetadata], error) {
	if claims := impureKeys.getClaims(); len(claims) <= 1 {
		rc.lock.RLock()
		var claim impureClaim[TReference]
		if len(claims) > 0 {
			claim = *claims[0]
		}
		rc.lock.RUnlock()
		return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) protorecord.Built[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]] {
			var elements []protorecord.Built[model_core_btree_pb.NodeView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView]]
			if len(claims) > 0 {
				elements = append(elements, rc.buildImpureEvaluation(patcher, &claim).Built)
			}
			return (&list_pb.ListBuilder[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]{}).
				SetElements(protorecord.BuildRepeatedMessage(elements...)).
				Build()
		}), nil
	}

	list, err := rc.getImpureEvaluationsObject(ctx, impureKeys)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]], TMetadata]{}, err
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) protorecord.Built[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]] {
		return (&list_pb.ListBuilder[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]{}).
			SetElements(protorecord.BuildRepeatedMessage(
				(&model_core_btree_pb.NodeBuilder[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView]{}).
					SetParent(
						(&model_core_btree_pb.Node_ParentBuilder[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView]{}).
							SetReference(patcher.AddDecodableReference(model_core.CopyDecodable(list, model_core.CaptureExistingObject(rc.objectManager, list.Value))).Build()).
							Build(),
					).
					Build(),
			)).
			Build()
	}), nil
}

// buildImpureEvaluation builds the entry of a list of claims for a
// claim of an impure key.
func (rc *RecursiveComputer[TReference, TMetadata]) buildImpureEvaluation(patcher *model_core.ReferencePatcher[TMetadata], claim *impureClaim[TReference]) impureEvaluationsNode {
	return btree.NewLeaf[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView](
		(&model_evaluation_cache_pb.LookupResult_ImpureEvaluationBuilder{}).
			SetKeyReference(claim.keyReference.GetRawReference()).
			SetClaimTagKeyHash(claim.tagKeyHash[:]).
			SetClaimReference(patcher.AddDecodableReference(model_core.CopyDecodable(claim.claimReference, model_core.CaptureExistingObject(rc.objectManager, claim.claimReference.Value))).Build()).
			Build(),
		struct{}{},
	)
}

// getImpureEvaluationsObject returns the object holding the list of
// the claims to which the impure keys in a set are bound. It is written
// the first time it is needed, and again if any impure key has been
// bound to another claim since, as it may list the previous one. This
// is not tracked per key, as keys are only bound to another claim if
// storage names a claim other than a listed one, with the same
// identity.
func (rc *RecursiveComputer[TReference, TMetadata]) getImpureEvaluationsObject(ctx context.Context, impureKeys *impureKeySet[TReference]) (model_core.Decodable[TReference], error) {
	rc.lock.RLock()
	claimRebinds := rc.claimRebinds
	if list := impureKeys.list.Load(); list != nil && list.claimRebinds == claimRebinds {
		rc.lock.RUnlock()
		return list.reference, nil
	}
	claims := make([]impureClaim[TReference], 0, len(impureKeys.claims))
	for _, claim := range impureKeys.claims {
		claims = append(claims, *claim)
	}
	rc.lock.RUnlock()

	impureEvaluationsBuilder := btree.NewBuilder(
		ctx,
		rc.impureEvaluationsOptions,
		rc.impureEvaluationsCreator,
		btree.Summarizer[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_evaluation_cache_pb.LookupResult_ImpureEvaluationView]{}),
	)
	defer impureEvaluationsBuilder.Discard()
	for i := range claims {
		impureEvaluation := model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) impureEvaluationsNode {
			return rc.buildImpureEvaluation(patcher, &claims[i])
		})
		if err := impureEvaluationsBuilder.PushChild(impureEvaluation); err != nil {
			return model_core.Decodable[TReference]{}, err
		}
	}
	nodes, err := impureEvaluationsBuilder.FinalizeList()
	if err != nil {
		return model_core.Decodable[TReference]{}, err
	}
	createdObject, err := rc.impureEvaluationsCreator.CreateObject(
		model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]{}).
				SetElements(btree.BuildAll(nodes.Message)).
				Build(),
			nodes.Patcher,
		),
	)
	if err != nil {
		return model_core.Decodable[TReference]{}, err
	}
	metadataEntry, err := createdObject.Value.Capture(ctx, rc.objectManager)
	if err != nil {
		return model_core.Decodable[TReference]{}, err
	}
	reference := model_core.CopyDecodable(createdObject, rc.objectManager.ReferenceObject(metadataEntry))

	// Read the list back, so that the parsed object pool of the
	// builder holds its objects. Later builds that hit graphlets
	// listing these claims then don't read the list from storage.
	// The objects are usually still buffered, so this rarely reads
	// from storage. As this only fills the pool, errors are
	// ignored.
	if list, err := rc.impureEvaluationsReader.ReadObject(ctx, reference); err == nil {
		_, _ = btree.AllLeavesByLevel(ctx, rc.impureEvaluationsReader, model_core.Nested(list, list.Message.GetElements()))
	}

	impureKeys.list.Store(&impureEvaluationsObject[TReference]{
		reference:    reference,
		claimRebinds: claimRebinds,
	})
	return reference, nil
}

// buildClaim builds the LookupResult message that is the claim of a
// value of an impure key.
func (rc *RecursiveComputer[TReference, TMetadata]) buildClaim(ctx context.Context, value model_core.TopLevelMessage[[]byte, TReference], directVariableDependencies []*KeyState[TReference, TMetadata], identity claimIdentity[TReference]) (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
	evaluation, err := rc.buildEvaluation(ctx, value, directVariableDependencies)
	if err != nil {
		return model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]{}, err
	}
	hitImpureValue := (&model_evaluation_cache_pb.LookupResult_HitImpureValueBuilder{}).
		SetEvaluation(evaluation.Message.Build())
	switch identity.kind {
	case IdentityIsValue:
		hitImpureValue.SetOwnValue((&wellknown.EmptyBuilder{}).Build())
	case IdentityIsIdentifyingValue:
		hitImpureValue.SetIdentifyingValue(model_core.EmbedTopLevelOpaque(evaluation.Patcher, rc.objectManager, identity.value).Build())
	case IdentityIsUnknown:
		hitImpureValue.SetUnknown((&wellknown.EmptyBuilder{}).Build())
	default:
		panic("unknown identity kind")
	}
	return model_core.NewPatchedMessage(
		(&model_evaluation_cache_pb.LookupResultBuilder{}).SetHitImpureValue(hitImpureValue.Build()),
		evaluation.Patcher,
	), nil
}

// claimIdentity is the identity of a claim of an impure key. Claims of
// the same key are interchangeable if their identities are equal.
type claimIdentity[TReference object.BasicReference] struct {
	// Set for claim objects that are malformed or absent. Such an
	// identity is equal to no identity.
	malformed bool
	kind      IdentityKind
	// For IdentityIsValue and IdentityIsUnknown, the value of the
	// key. For IdentityIsIdentifyingValue, the value of the
	// identifying key.
	value model_core.TopLevelMessage[[]byte, TReference]
}

// getClaimIdentity returns the identity of a claim. If the claim does
// not have an identity, it is malformed, and false is returned.
func getClaimIdentity[TReference object.BasicReference](hitImpureValue model_core.Message[model_evaluation_cache_pb.LookupResult_HitImpureValueView, TReference]) (claimIdentity[TReference], bool) {
	switch hitImpureValue.Message.WhichIdentity() {
	case model_evaluation_cache_pb.LookupResult_HitImpureValue_OwnValue_case:
		value, err := model_core.FlattenOpaque(model_core.Nested(hitImpureValue, hitImpureValue.Message.GetEvaluation().GetValue()))
		if err != nil {
			return claimIdentity[TReference]{}, false
		}
		return claimIdentity[TReference]{kind: IdentityIsValue, value: value}, true
	case model_evaluation_cache_pb.LookupResult_HitImpureValue_IdentifyingValue_case:
		value, err := model_core.FlattenOpaque(model_core.Nested(hitImpureValue, hitImpureValue.Message.GetIdentifyingValue()))
		if err != nil {
			return claimIdentity[TReference]{}, false
		}
		return claimIdentity[TReference]{kind: IdentityIsIdentifyingValue, value: value}, true
	case model_evaluation_cache_pb.LookupResult_HitImpureValue_Unknown_case:
		value, err := model_core.FlattenOpaque(model_core.Nested(hitImpureValue, hitImpureValue.Message.GetEvaluation().GetValue()))
		if err != nil {
			return claimIdentity[TReference]{}, false
		}
		return claimIdentity[TReference]{kind: IdentityIsUnknown, value: value}, true
	default:
		return claimIdentity[TReference]{}, false
	}
}

// equal returns whether two identities are equal. An unknown identity is
// only equal to another unknown identity of the same value, as readers
// can't tell equal values apart.
func (a claimIdentity[TReference]) equal(b claimIdentity[TReference]) bool {
	if a.malformed || b.malformed || a.kind != b.kind || !bytes.Equal(a.value.Message, b.value.Message) {
		return false
	}
	degree := a.value.OutgoingReferences.GetDegree()
	if degree != b.value.OutgoingReferences.GetDegree() {
		return false
	}
	for i := range degree {
		if a.value.OutgoingReferences.GetOutgoingReference(i).GetLocalReference() != b.value.OutgoingReferences.GetOutgoingReference(i).GetLocalReference() {
			return false
		}
	}
	return true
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

// writesOnUpload returns true if computing the value of the key is not
// trivial, as only then the value is stored in the cache.
func (noDependenciesComputedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return !ks.isLookup
}

func (vs *noDependenciesComputedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	if !vs.writesOnUpload(rc, ks, mustUploadGraphlet) {
		return vs, nil
	}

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

// variableDependenciesWritesValueOnUpload returns whether uploading a
// key having a non-empty set of variable dependencies writes the lookup
// results leading to its value, given whether its value was obtained
// from the cache. These are derived from its direct variable
// dependencies.
//
// The value of an impure key is its claim, which was written before
// the value became visible. Only the lookup results leading to it are
// stored, unless the claim was obtained from the cache. The values of
// other keys are stored, unless they were obtained from the cache, or
// computing them is trivial.
func variableDependenciesWritesValueOnUpload[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ks *KeyState[TReference, TMetadata], valueIsCached bool) bool {
	return !valueIsCached && (ks.isImpure || !ks.isLookup)
}

// variableDependenciesWritesOnUpload returns whether uploading a key
// having a non-empty set of variable dependencies writes anything into
// the cache, given the height of its graphlet and whether its value
// was obtained from the cache.
//
// Apart from the value, only graphlets that subsequent builds are
// expected to look up are stored, or ones that are tall enough that
// reusing them prevents many other lookups. Graphlets of impure keys
// are not stored.
func (rc *RecursiveComputer[TReference, TMetadata]) variableDependenciesWritesOnUpload(ks *KeyState[TReference, TMetadata], graphletHeight uint32, valueIsCached, mustUploadGraphlet bool) bool {
	return variableDependenciesWritesValueOnUpload(ks, valueIsCached) ||
		(!ks.isImpure && (mustUploadGraphlet || graphletHeight >= rc.minimumCachedGraphletHeight))
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return rc.variableDependenciesWritesOnUpload(ks, vs.graphletHeight, vs.valueIsCached, mustUploadGraphlet)
}

func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs.uploadWithFootprintEntry(ctx, rc, ks, mustUploadGraphlet, noFootprintEntry[TReference, TMetadata])
}

// uploadWithFootprintEntry is identical to upload(), except that the
// initial lookup result of the graphlet holds the footprint entry
// built by buildFootprintEntry, if it returns one.
func (vs *variableDependenciesComputedValueState[TReference, TMetadata]) uploadWithFootprintEntry(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool, buildFootprintEntry footprintEntryBuilder[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	if !vs.writesOnUpload(rc, ks, mustUploadGraphlet) {
		return vs, nil
	}
	if ks.isImpure {
		// See variableDependenciesWritesValueOnUpload().
		if err := rc.uploadClaimLookupResults(ctx, ks, vs.directVariableDependencies); err != nil {
			return vs, err
		}
		newValueState := *vs
		newValueState.valueIsCached = true
		return &newValueState, nil
	}
	// Uploading the graphlet requires us to have the value in
	// graphlet form anyway. Compute the graphlet and then upload it
	// as variableDependenciesMarshaledValueState does.
	marshaledValueState, _, err := vs.buildGraphlet(ctx, rc, ks, vs.value)
	if err != nil {
		return vs, err
	}
	return marshaledValueState.uploadWithFootprintEntry(ctx, rc, ks, mustUploadGraphlet, buildFootprintEntry)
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

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return rc.variableDependenciesWritesOnUpload(ks, vs.graphletHeight, vs.valueIsCached, mustUploadGraphlet)
}

// withValueCached returns a copy of the value state for a key whose
// value has been uploaded. It no longer refers to the key's direct
// dependencies, as they are only needed to upload the value.
func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) withValueCached() *variableDependenciesMarshaledValueState[TReference, TMetadata] {
	newValueState := *vs
	newValueState.valueIsCached = true
	newValueState.directVariableDependencies = nil
	return &newValueState
}

func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs.uploadWithFootprintEntry(ctx, rc, ks, mustUploadGraphlet, noFootprintEntry[TReference, TMetadata])
}

// uploadWithFootprintEntry is identical to upload(), except that the
// initial lookup result of the graphlet holds the footprint entry
// built by buildFootprintEntry, if it returns one.
func (vs *variableDependenciesMarshaledValueState[TReference, TMetadata]) uploadWithFootprintEntry(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool, buildFootprintEntry footprintEntryBuilder[TReference, TMetadata]) (valueState[TReference, TMetadata], error) {
	if !vs.writesOnUpload(rc, ks, mustUploadGraphlet) {
		return vs, nil
	}
	if ks.isImpure {
		// See variableDependenciesWritesValueOnUpload().
		if err := rc.uploadClaimLookupResults(ctx, ks, vs.directVariableDependencies); err != nil {
			return vs, err
		}
		return vs.withValueCached(), nil
	}
	storeHitValue := rc.newLookupResultStorer(func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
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
	})
	// Upload the graphlet and the value separately. As lookups of
	// values don't depend on the set of hoisted keys, the value
	// remains usable if the client provides a different set.
	// Graphlets that are not written can be reconstructed at little
	// cost, even if computing the value is expensive, as the value
	// has a cache entry of its own.
	shouldUploadValue := variableDependenciesWritesValueOnUpload(ks, vs.valueIsCached)
	if !mustUploadGraphlet && vs.graphletHeight < rc.minimumCachedGraphletHeight {
		// Only the value is written.
		if _, err := rc.uploadLookupResults(ctx, ks, cacheLookupGranularityValue, vs.directVariableDependencies, storeHitValue, noFootprintEntry[TReference, TMetadata]); err != nil {
			return vs, err
		}
		return vs.withValueCached(), nil
	}

	// Graphlets derived from a listed claim that superseded the
	// evaluation are not written, as storage keeps another claim.
	rc.lock.RLock()
	superseded := false
	if rc.superseded {
		for _, claim := range vs.impureKeys.getClaims() {
			if _, ok := rc.supersedingKeys[claim.keyReference]; ok {
				superseded = true
			}
		}
	}
	rc.lock.RUnlock()
	if superseded {
		if shouldUploadValue {
			if _, err := rc.uploadLookupResults(ctx, ks, cacheLookupGranularityValue, vs.directVariableDependencies, storeHitValue, noFootprintEntry[TReference, TMetadata]); err != nil {
				return vs, err
			}
		}
		return vs, nil
	}

	group, groupCtx := errgroup.WithContext(ctx)
	var hitGraphletLookupResultReference model_core.Decodable[TReference]
	group.Go(func() error {
		var err error
		hitGraphletLookupResultReference, err = rc.uploadLookupResults(
			groupCtx,
			ks,
			cacheLookupGranularityGraphlet,
			vs.hoistedVariableDependencies,
			rc.newLookupResultStorer(func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error) {
				// List the claims of the impure keys of
				// the graphlet, so that builds that are
				// bound to other claims don't use it.
				impureEvaluations, err := rc.buildImpureEvaluations(groupCtx, vs.impureKeys)
				if err != nil {
					return model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata]{}, err
				}
				return model_core.MustBuildPatchedMessage(
					func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
						hitGraphlet := (&model_evaluation_cache_pb.LookupResult_HitGraphletBuilder{}).
							SetGraphlet(model_core.Patch(rc.objectManager, vs.graphlet).Merge(patcher)).
							SetHeight(vs.graphletHeight)
						if vs.impureKeys != nil {
							hitGraphlet.SetImpureEvaluations(impureEvaluations.Merge(patcher))
						} else {
							impureEvaluations.Discard()
						}
						return (&model_evaluation_cache_pb.LookupResultBuilder{}).SetHitGraphlet(hitGraphlet.Build())
					},
				), nil
			}),
			buildFootprintEntry,
		)
		return err
	})
	if shouldUploadValue {
		group.Go(func() error {
			_, err := rc.uploadLookupResults(groupCtx, ks, cacheLookupGranularityValue, vs.directVariableDependencies, storeHitValue, noFootprintEntry[TReference, TMetadata])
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

// uploadClaimLookupResults stores the lookup results leading to the
// claim of an impure key, so that subsequent builds obtain a hit on it
// when looking up the key by value. The claim itself is the hit at the
// end of the chain. It was written before the value of the key became
// visible.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadClaimLookupResults(ctx context.Context, ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata]) error {
	_, err := rc.uploadLookupResults(
		ctx,
		ks,
		cacheLookupGranularityValue,
		directVariableDependencies,
		func(context.Context, model_tag.DecodableKeyHash) (TReference, error) {
			// The hit is the claim, which is stored
			// already. Its reference is not used, so the
			// zero value is returned.
			var noReference TReference
			return noReference, nil
		},
		noFootprintEntry[TReference, TMetadata],
	)
	return err
}

// lookupResultBuilder is invoked to construct the LookupResult message
// that needs to be stored at the end of a chain of lookup results,
// containing the graphlet or value of a key.
type lookupResultBuilder[TMetadata model_core.ReferenceMetadata] func() (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResultBuilder, TMetadata], error)

// footprintEntryBuilder is invoked to construct the footprint entry
// that is stored in the initial lookup result of a graphlet, given the
// reference of the lookup result containing the graphlet. If false is
// returned, no footprint entry is stored.
type footprintEntryBuilder[TReference any, TMetadata model_core.ReferenceMetadata] func(ctx context.Context, hitGraphletLookupResultReference model_core.Decodable[TReference]) (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata], bool, error)

// noFootprintEntry is the footprintEntryBuilder of uploads that store
// no footprint entry.
func noFootprintEntry[TReference any, TMetadata model_core.ReferenceMetadata](ctx context.Context, hitGraphletLookupResultReference model_core.Decodable[TReference]) (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata], bool, error) {
	return model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata]{}, false, nil
}

// lookupResultStorer is invoked to store the LookupResult message at
// the end of a chain of lookup results under a given tag. It returns
// the reference of the LookupResult that the tag refers to afterwards.
// Callers of uploadLookupResults() that ignore the reference it returns
// may provide one that returns the zero value.
type lookupResultStorer[TReference any] func(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (TReference, error)

// newLookupResultStorer returns a lookupResultStorer that constructs a
// LookupResult message and associates the tag with it.
func (rc *RecursiveComputer[TReference, TMetadata]) newLookupResultStorer(buildHit lookupResultBuilder[TMetadata]) lookupResultStorer[TReference] {
	return func(ctx context.Context, tagKeyHash model_tag.DecodableKeyHash) (TReference, error) {
		lookupResult, err := buildHit()
		if err != nil {
			var badReference TReference
			return badReference, err
		}
		return rc.storeLookupResult(ctx, tagKeyHash, lookupResult)
	}
}

// uploadLookupResults stores lookup results for a key having a
// non-empty set of variable dependencies, so that subsequent builds
// may obtain cache hits on the key's graphlet or value.
//
// As the set of dependencies of a key may vary between evaluations,
// existing lookup results are merged with the ones that are being
// stored. The initial lookup result is reduced to the dependencies
// that are shared by all evaluations, and subsequent lookup results
// returning missing dependencies are used to discriminate between
// evaluations. The hit is stored by storeHit, and the reference of the
// lookup result containing it is returned.
//
// If buildFootprintEntry returns a footprint entry, the
// initial lookup result holds it, and is written even if its list of
// dependencies did not change.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadLookupResults(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	granularity cacheLookupGranularity,
	variableDependencies []*KeyState[TReference, TMetadata],
	storeHit lookupResultStorer[TReference],
	buildFootprintEntry footprintEntryBuilder[TReference, TMetadata],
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
		storeHit,
	)
	if err != nil {
		return badReference, err
	}

	if containsIndirection && !containsIndirectionSince.Message.IsSet() {
		containsIndirectionSince = model_core.NewSimplePatchedMessage[TMetadata](wellknown.NewTimestampBuilderFromTime(rc.clock.Now()).Build())
		rootNeedsUpdate = true
	}
	footprintEntry, hasFootprintEntry, err := buildFootprintEntry(ctx, hitLookupResultReference)
	if err != nil {
		return badReference, err
	}
	rootNeedsUpdate = rootNeedsUpdate || hasFootprintEntry
	if rootNeedsUpdate {
		if err := rc.storeInitialLookupResult(
			ctx,
			rootTagKeyHash,
			initialDependencies,
			containsIndirectionSince,
			footprintEntry,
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
	storeHit lookupResultStorer[TReference],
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
			// the hit.
			lookupResultReference, err := storeHit(ctx, tagKeyHash)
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
// the expected set of dependencies of a key's graphlet or value, and
// the footprint entry of the graphlet, if one is provided.
func (rc *RecursiveComputer[TReference, TMetadata]) storeInitialLookupResult(
	ctx context.Context,
	tagKeyHash model_tag.DecodableKeyHash,
	variableDependencies []*KeyState[TReference, TMetadata],
	containsIndirectionSince model_core.PatchedMessage[protorecord.Built[wellknown.TimestampView], TMetadata],
	footprintEntry model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata],
) error {
	variableDependencyKeys, err := rc.getKeysForSortedList(ctx, variableDependencies)
	if err != nil {
		return err
	}
	initial := (&model_evaluation_cache_pb.LookupResult_InitialBuilder{}).
		SetContainsIndirectionSince(containsIndirectionSince.Message)
	if footprintEntry.IsSet() {
		// TODO: Keep the latest few entries, so that a key whose
		// footprint alternates between two sets of values, as
		// when two branches are built in turn, finds its own.
		initial.SetFootprintEntry(footprintEntry.Merge(containsIndirectionSince.Patcher).Build())
	}
	lookupResultInitial, err := spill.Build(
		ctx,
		rc.spillOptions,
		rc.lookupResultInitialCreator,
		model_core.NewPatchedMessage(
			initial,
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

func (vs *noDependenciesUploadedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

// writesOnUpload returns false, as the value is stored in the cache
// already.
func (noDependenciesUploadedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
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

func (vs *variableDependenciesUploadedValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	return vs, nil
}

// writesOnUpload returns false, as the graphlet is stored in the cache
// already.
func (variableDependenciesUploadedValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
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

type overriddenValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	evaluatedValueState[TReference, TMetadata]
	variableDependencyValueState[TReference, TMetadata]

	value model_core.TopLevelMessage[[]byte, TReference]
}

func (overriddenValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	panic("key already uploaded")
}

// writesOnUpload returns false, as values of keys that are overridden
// are inputs of the build.
func (overriddenValueState[TReference, TMetadata]) writesOnUpload(rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) bool {
	return false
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
	// SpilledEvaluationReaderForTesting is used to generate mocks
	// that are used by RecursiveComputer's unit tests.
	SpilledEvaluationReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, model_evaluation_pb.EvaluationView]
	// ImpureEvaluationsReaderForTesting is used to generate mocks
	// that are used by RecursiveComputer's unit tests.
	ImpureEvaluationsReaderForTesting = model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]]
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
