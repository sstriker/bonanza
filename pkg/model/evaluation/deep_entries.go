package evaluation

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Deep entries of keys of the frontier.
//
// A deep entry of key K for stop set S is a tag whose key contains K,
// a DeepLookup holding the hash of S and a hash of the values of the
// keys in the cut of K for S. It refers to the LookupResult containing
// K's graphlet. A hit validates everything between K and its cut,
// which therefore does not need to be looked up.
//
// The keys in the cut are stored as advice under a second tag, whose
// DeepLookup holds the hash of S and asks for the keys in the cut. A
// lookup resolves this tag, evaluates the keys in the cut (which may
// themselves obtain hits on their own deep entries), and resolves the
// deep entry. On a miss, the next finer stop set is
// tried, and eventually the lookups of the initial lookup result,
// graphlet and value.
//
// The cut is computed by walking the hoisted dependencies of evaluated
// keys, stopping at overridden keys and keys whose tiers are part of
// the stop set. This is valid because keys whose types are part of the
// frontier are never nested: every path from a key to a key in its cut
// passes through hoisted dependencies.

var (
	deepEntriesPrometheusMetrics sync.Once

	deepEntryLookupsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "deep_entry_lookups_total",
			Help:      "Number of lookups of deep entries, by tier of the key, stop set and outcome.",
		},
		[]string{"tier", "stop_set", "outcome"},
	)
	deepEntryWritesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "deep_entry_writes_total",
			Help:      "Number of deep entries and lists of keys in cuts that were written or could not be written, by tier of the key, stop set and kind. Kind \"Uncovered\" counts deep entries of keys below that a written entry does not refer to, as they are too tall. Kind \"CutPending\" counts walks of cuts that had to wait for keys below to be uploaded.",
		},
		[]string{"tier", "stop_set", "kind"},
	)
)

func registerDeepEntriesMetrics() {
	deepEntriesPrometheusMetrics.Do(func() {
		prometheus.MustRegister(deepEntryLookupsTotal)
		prometheus.MustRegister(deepEntryWritesTotal)
	})
}

// maximumCoveredDeepEntryHeight is the largest height of a deep entry
// that the deep entries of keys above it refer to. A deep entry refers
// to the deep entries of keys below it, which refer to entries further
// below. Without a bound, the height of entries would grow with the
// depth of the build graph, until it exceeds what storage accepts.
// Entries taller than this are not referred to, meaning that a hit on
// an entry above it does not keep them alive.
//
// As this shapes the objects that are stored, it is a constant, and
// the decision to refer to an entry only depends on the height of
// that entry, which is a function of its contents.
const maximumCoveredDeepEntryHeight = 192

// coverDeepEntries controls whether deep entries refer to the deep
// entries of keys below them. It is only disabled by tests, to show
// what happens without it.
var coverDeepEntries = true

// Hooks that are only set by tests, to control the order in which keys
// having deep entries are uploaded. beforeDeepEntriesUploadedHook is
// called after the deep entries of a key are written, but before keys
// above it can observe that. cutPendingHook is called when a walk of a
// cut needs to wait for a key below to be uploaded.
var (
	beforeDeepEntriesUploadedHook func(keyReference object.LocalReference)
	cutPendingHook                func(keyReference object.LocalReference)
)

// deepKeyState contains the state of a key of the frontier that
// pertains to its deep entries. It is allocated when the first deep
// entry of the key is read or written. It is protected by the
// RecursiveComputer's lock.
type deepKeyState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Deep entries of the key, per stop set, that have been written
	// or obtained through a hit during this build. Walks of keys
	// above continue from their cuts, and deep entries of keys above
	// refer to them.
	entries map[*StopSet]deepEntry[TReference, TMetadata]

	// Lists of keys in the cut of the key, per stop set, that were
	// read from storage while looking up deep entries. If the cut
	// that is computed when writing deep entries is identical, the
	// list does not need to be written once more.
	cutsRead map[*StopSet]cutRead[TReference, TMetadata]

	// Set once the key has been uploaded, meaning that entries
	// contains all deep entries that the key has during this build.
	uploaded bool
}

// deepEntry describes a deep entry of a key that was either written or
// obtained through a hit during this build.
type deepEntry[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// The keys in the cut, sorted by key reference.
	cut []*KeyState[TReference, TMetadata]
	// The LookupResult of the deep entry.
	reference model_core.Decodable[TReference]
}

// cutRead contains the list of keys in the cut of a key that was read
// from storage while looking up a deep entry, and the LookupResult that
// contained it.
type cutRead[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	cut       []*KeyState[TReference, TMetadata]
	reference model_core.Decodable[TReference]
}

// getDeepKeyStateLocked returns the state of a key that pertains to its
// deep entries, allocating it if needed. This method must be called
// with the RecursiveComputer's lock held.
func (ks *KeyState[TReference, TMetadata]) getDeepKeyStateLocked() *deepKeyState[TReference, TMetadata] {
	if ks.deep == nil {
		ks.deep = &deepKeyState[TReference, TMetadata]{
			entries:  map[*StopSet]deepEntry[TReference, TMetadata]{},
			cutsRead: map[*StopSet]cutRead[TReference, TMetadata]{},
		}
	}
	return ks.deep
}

// getDeepStopSets returns the stop sets for which a key has deep
// entries, ordered from coarse to fine.
func (rc *RecursiveComputer[TReference, TMetadata]) getDeepStopSets(ks *KeyState[TReference, TMetadata]) []*StopSet {
	return rc.frontier.getStopSets(ks.tier)
}

// getTierName returns the name of the tier of a key of the frontier,
// for use in metrics.
func (rc *RecursiveComputer[TReference, TMetadata]) getTierName(ks *KeyState[TReference, TMetadata]) string {
	return rc.frontier.tiers[ks.tier].Name
}

// getDeepEntryTagKeyHash returns the hash of the tag key of the deep
// entry of a key for a given stop set, given the hash of the values of
// the keys in the cut.
func (rc *RecursiveComputer[TReference, TMetadata]) getDeepEntryTagKeyHash(ks *KeyState[TReference, TMetadata], stopSet *StopSet, cutDependenciesHash []byte) (model_tag.DecodableKeyHash, error) {
	return rc.getLookupTagKeyHash(ks, func(tagKeyData *model_evaluation_cache_pb.LookupTagKeyDataBuilder) *model_evaluation_cache_pb.LookupTagKeyDataBuilder {
		return tagKeyData.SetDeepLookup(
			(&model_evaluation_cache_pb.LookupTagKeyData_DeepLookupBuilder{}).
				SetStopSetHash(stopSet.hash).
				SetCutDependenciesHash(cutDependenciesHash).
				Build(),
		)
	})
}

// getDeepCutKeysTagKeyHash returns the hash of the tag key of the list
// of keys in the cut of a key for a given stop set.
func (rc *RecursiveComputer[TReference, TMetadata]) getDeepCutKeysTagKeyHash(ks *KeyState[TReference, TMetadata], stopSet *StopSet) (model_tag.DecodableKeyHash, error) {
	return rc.getLookupTagKeyHash(ks, func(tagKeyData *model_evaluation_cache_pb.LookupTagKeyDataBuilder) *model_evaluation_cache_pb.LookupTagKeyDataBuilder {
		return tagKeyData.SetDeepLookup(
			(&model_evaluation_cache_pb.LookupTagKeyData_DeepLookupBuilder{}).
				SetStopSetHash(stopSet.hash).
				SetCutKeys((&wellknown.EmptyBuilder{}).Build()).
				Build(),
		)
	})
}

// getSortedOverriddenKeysLocked returns the keys for which overrides
// are present, sorted by key reference. These form the cut of the
// empty stop set. This method must be called with the
// RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) getSortedOverriddenKeysLocked() []*KeyState[TReference, TMetadata] {
	return sortedKeyStates(rc.overriddenKeys)
}

// deepLookingUpValueState is the value state of a key for which deep
// entries are being looked up.
type deepLookingUpValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// Index of the stop set whose deep entry is being looked up.
	stopSetIndex int
	// If set, the keys in the cut for the current stop set, sorted
	// by key reference.
	cut []*KeyState[TReference, TMetadata]
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	stopSets := rc.getDeepStopSets(ks)
	tierName := rc.getTierName(ks)
	stopSetIndex, cut := vs.stopSetIndex, vs.cut
	for ; stopSetIndex < len(stopSets); stopSetIndex, cut = stopSetIndex+1, nil {
		stopSet := stopSets[stopSetIndex]
		if cut == nil {
			if stopSet.isEmpty() {
				rc.lock.RLock()
				cut = rc.getSortedOverriddenKeysLocked()
				rc.lock.RUnlock()
				if len(cut) == 0 {
					// Without any overridden keys,
					// no entry is written for the
					// empty stop set.
					deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "NoCut").Inc()
					continue
				}
			} else {
				// Obtain the keys that were part of the cut
				// the last time a deep entry was written.
				cutTagKeyHash, err := rc.getDeepCutKeysTagKeyHash(ks, stopSet)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				cutLookupResult, cutLookupResultReference, found, err := rc.readLookupResult(ctx, cutTagKeyHash)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !found {
					deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "NoCut").Inc()
					continue
				}
				cutKeys := cutLookupResult.Message.GetDeepCutKeys()
				if !cutKeys.IsSet() {
					deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "NoCut").Inc()
					continue
				}
				var ok bool
				cut, ok, err = rc.resolveCachedKeys(ctx, model_core.Nested(cutLookupResult, cutKeys.GetElements()))
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !ok {
					deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "NoCut").Inc()
					cut = nil
					continue
				}
				rc.lock.Lock()
				ks.getDeepKeyStateLocked().cutsRead[stopSet] = cutRead[TReference, TMetadata]{
					cut:       cut,
					reference: cutLookupResultReference,
				}
				rc.lock.Unlock()
			}
		}

		// Wait for all keys in the cut to be evaluated, and
		// compute a hash of their keys and values. A list that is
		// stale may contain the key itself, in which case the
		// entry cannot be used.
		var unevaluatedDependencies []*KeyState[TReference, TMetadata]
		usable := true
		var dependenciesHash [32]byte
		rc.lock.RLock()
		for _, ksDep := range cut {
			if ksDep == ks {
				usable = false
				break
			}
			if vsDep := ksDep.valueState; !vsDep.isEvaluated() {
				unevaluatedDependencies = append(unevaluatedDependencies, ksDep)
			} else if vsDep.getError() != nil || !vsDep.isVariableDependency() {
				usable = false
				break
			}
		}
		if usable && len(unevaluatedDependencies) == 0 {
			dependenciesHash = computeDependenciesHash(cut)
			// A hit is only settled once the keys whose
			// values were hashed are settled, and is
			// invalidated if any of them is.
			for _, ksDep := range cut {
				rc.recordConsumedDependencyLocked(ks, ksDep)
			}
		}
		rc.lock.RUnlock()
		if !usable {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Unusable").Inc()
			continue
		}
		if len(unevaluatedDependencies) > 0 {
			return &deepLookingUpValueState[TReference, TMetadata]{
				stopSetIndex: stopSetIndex,
				cut:          cut,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getDeepEntryTagKeyHash(ks, stopSet, dependenciesHash[:])
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		lookupResult, deepEntryReference, found, err := rc.readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if !found {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		hitDeep := lookupResult.Message.GetHitDeep()
		if !hitDeep.IsSet() {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResultReference, err := model_core.FlattenDecodableReference(model_core.Nested(lookupResult, hitDeep.GetGraphletLookupResultReference()))
		if err != nil {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResult, err := rc.lookupResultReader.ReadObject(ctx, graphletLookupResultReference)
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		hitGraphlet := graphletLookupResult.Message.GetHitGraphlet()
		if !hitGraphlet.IsSet() {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(graphletLookupResult, hitGraphlet))
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		if err != nil {
			deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Miss").Inc()
			continue
		}
		deepEntryLookupsTotal.WithLabelValues(tierName, stopSet.name, "Hit").Inc()

		// Record the entry, so that walks of keys above can
		// continue from its cut, and deep entries of keys above
		// can refer to it.
		rc.lock.Lock()
		ks.getDeepKeyStateLocked().entries[stopSet] = deepEntry[TReference, TMetadata]{
			cut:       cut,
			reference: deepEntryReference,
		}
		rc.lock.Unlock()

		// The keys between this key and the cut are not evaluated.
		// The cut takes the place of the hoisted dependencies,
		// which is valid because keys having deep entries are
		// never nested.
		return &variableDependenciesUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState:     rc.newVariableDependencyValueState(ks.keyReference, value),
			hitGraphletLookupResultReference: graphletLookupResultReference,
			hoistedVariableDependencies:      cut,
			deepStopSet:                      stopSet,
		}, nil
	}

	// No deep entry yielded a hit. Fall back to the initial lookup.
	return initialValueState[TReference, TMetadata]{}.evaluateInitialLookup(ctx, rc, ks)
}

func (deepLookingUpValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (deepLookingUpValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (deepLookingUpValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		err: err,
	}
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (deepLookingUpValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (deepLookingUpValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// cutOutcome is the outcome of computeCutLocked().
type cutOutcome int

const (
	// cutComputed indicates that the cut was computed.
	cutComputed cutOutcome = iota
	// cutUnavailable indicates that the cut cannot be computed.
	cutUnavailable
	// cutPending indicates that the cut cannot be computed yet, as
	// some of the keys between the key and its cut that have deep
	// entries have not been uploaded yet.
	cutPending
)

// computeCutLocked computes the cut of a key for a given stop set: the
// nearest keys below it that are overridden or at which the walk stops
// (see Frontier.stopsAt()). It also returns the references of the deep
// entries that a deep entry of the key for the stop set should refer
// to, so that they remain alive while hits on the entry cause them to
// no longer be looked up, and the number of entries that are not
// referred to, as they are too tall.
//
// The walk starts at the provided keys: the cut of the key's next
// finer deep entry, if any, or its hoisted dependencies otherwise.
// Where it meets a key having deep entries, it refers to that key's
// coarsest deep entry whose stop set contains the given one. If that
// entry's stop set is equal to the given one, the walk stops at the
// key, and the entry's cut becomes part of the cut. Otherwise, it
// continues from the entry's cut. The keys below a key having deep
// entries are thus never visited, and the walk does not depend on
// whether the key was evaluated or obtained through a deep entry. As
// the stop sets of the tiers of keys that the walk passes contain the
// given one, this yields the same cut as walking through every key.
//
// The cut cannot be computed if some of the keys below the key failed,
// or if a key having deep entries has no deep entry for a stop set
// containing the given one. If a key having deep entries has not been
// uploaded yet, cutPending is returned.
//
// This method must be called with the RecursiveComputer's lock held,
// at least for reading.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCutLocked(ks *KeyState[TReference, TMetadata], stopSet *StopSet, start []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], []model_core.Decodable[TReference], int, cutOutcome) {
	cut := map[*KeyState[TReference, TMetadata]]struct{}{}
	visited := map[*KeyState[TReference, TMetadata]]struct{}{ks: {}}
	var covered []model_core.Decodable[TReference]
	uncovered := 0
	pending := slices.Clone(start)
	for len(pending) > 0 {
		ksDep := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := visited[ksDep]; ok {
			continue
		}
		visited[ksDep] = struct{}{}
		vsDep := ksDep.valueState
		if vsDep.isOverridden() || rc.frontier.stopsAt(stopSet, ksDep.tier) {
			cut[ksDep] = struct{}{}
			continue
		}
		if !vsDep.isEvaluated() || vsDep.getError() != nil {
			return nil, nil, 0, cutUnavailable
		}

		dependencyStopSets := rc.getDeepStopSets(ksDep)
		if len(dependencyStopSets) == 0 {
			// Key without deep entries. Continue the walk
			// below it.
			pending = append(pending, vsDep.getHoistedDependencies()...)
			continue
		}

		// A key having deep entries between the key and its
		// cut. Its deep entries are known once it is uploaded.
		if ksDep.deep == nil || !ksDep.deep.uploaded {
			return nil, nil, 0, cutPending
		}
		var entryStopSet *StopSet
		for _, candidate := range dependencyStopSets {
			if stopSet.isSubsetOf(candidate) {
				entryStopSet = candidate
				break
			}
		}
		if entryStopSet == nil {
			return nil, nil, 0, cutUnavailable
		}
		entry, ok := ksDep.deep.entries[entryStopSet]
		if !ok {
			return nil, nil, 0, cutUnavailable
		}
		if entry.reference.Value.GetHeight() > maximumCoveredDeepEntryHeight {
			uncovered++
		} else if coverDeepEntries {
			covered = append(covered, entry.reference)
		}
		if entryStopSet == stopSet {
			// The entry's cut is part of the cut.
			for _, ksCut := range entry.cut {
				cut[ksCut] = struct{}{}
			}
		} else {
			// The entry's cut lies above the cut. Continue
			// the walk from it.
			pending = append(pending, entry.cut...)
		}
	}
	return sortedKeyStates(cut), covered, uncovered, cutComputed
}

// computeCut calls computeCutLocked(), waiting for keys between the key
// and its cut to be uploaded. Keys are uploaded in the order in which
// they were evaluated, and keys below a key are evaluated before it, so
// this does not deadlock.
//
// The walk only reads the state of keys, so it holds the lock for
// reading, and doesn't block evaluation of other keys. The lock is only
// held for writing while starting to wait.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCut(ctx context.Context, ks *KeyState[TReference, TMetadata], stopSet *StopSet, start []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], []model_core.Decodable[TReference], int, cutOutcome, error) {
	for {
		rc.lock.RLock()
		cut, covered, uncovered, outcome := rc.computeCutLocked(ks, stopSet, start)
		uploadedKeysCount := rc.uploadedKeysCount
		rc.lock.RUnlock()
		if outcome != cutPending {
			return cut, covered, uncovered, outcome, nil
		}
		deepEntryWritesTotal.WithLabelValues(rc.getTierName(ks), stopSet.name, "CutPending").Inc()
		if cutPendingHook != nil {
			cutPendingHook(ks.keyReference)
		}

		// Only wait if no keys have been uploaded since the
		// walk was performed. Stop if the key was invalidated
		// or evaluation was aborted, as keys below may then
		// never be uploaded.
		rc.lock.Lock()
		if rc.uploadedKeysCount == uploadedKeysCount {
			if err := rc.uploadedKeysWait.Wait(ctx, &rc.lock); err != nil {
				return nil, nil, 0, cutUnavailable, err
			}
		}
		aborted := rc.abortErr != nil
		rc.lock.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, cutUnavailable, err
		}
		if aborted {
			return nil, nil, 0, cutUnavailable, status.Error(codes.Aborted, "Evaluation was aborted")
		}
	}
}

// uploadDeepEntries stores deep entries of a key that has been evaluated
// and uploaded. Entries are written for every stop set, except the one
// through which the value was obtained, and finer ones, as the keys
// between those cuts were not evaluated.
//
// Entries are written from fine to coarse, so that each entry can refer
// to the next finer one, and start its walk at that entry's cut.
// Besides the key's graphlet, each entry refers to its list of keys in
// the cut, its next finer entry, and the deep entries of the keys
// having deep entries between the key and its cut. These are all
// functions of the values of the keys in the cut, so that what is
// stored does not depend on which entries yielded hits.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadDeepEntries(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) error {
	stopSets := rc.getDeepStopSets(ks)
	uvs, ok := vs.(*variableDependenciesUploadedValueState[TReference, TMetadata])
	if len(stopSets) == 0 || !ok {
		// Keys without deep entries, keys without variable
		// dependencies, or keys whose evaluation failed.
		return nil
	}

	var finerEntry *deepEntry[TReference, TMetadata]
	rc.lock.RLock()
	var cutsRead map[*StopSet]cutRead[TReference, TMetadata]
	if ks.deep != nil {
		cutsRead = ks.deep.cutsRead
		if uvs.deepStopSet != nil {
			entry := ks.deep.entries[uvs.deepStopSet]
			finerEntry = &entry
		}
	}
	rc.lock.RUnlock()
	if uvs.deepStopSet != nil {
		stopSets = stopSets[:slices.Index(stopSets, uvs.deepStopSet)]
	}

	tierName := rc.getTierName(ks)
	for i := len(stopSets) - 1; i >= 0; i-- {
		stopSet := stopSets[i]

		// Compute the cut, and the deep entries of keys between
		// the key and its cut to refer to.
		start := uvs.hoistedVariableDependencies
		if finerEntry != nil {
			start = finerEntry.cut
		}
		cut, covered, uncovered, outcome, err := rc.computeCut(ctx, ks, stopSet, start)
		if err != nil {
			return err
		}
		ok := outcome == cutComputed
		var dependenciesHash [32]byte
		rc.lock.RLock()
		if stopSet.isEmpty() {
			// The cut of the empty stop set consists of all
			// overridden keys, so that it can be looked up
			// without a list of keys. The walk above only
			// gathered the deep entries to refer to.
			cut = rc.getSortedOverriddenKeysLocked()
		}
		if ok {
			for _, ksDep := range cut {
				if vsDep := ksDep.valueState; !vsDep.isEvaluated() || vsDep.getError() != nil || !vsDep.isVariableDependency() || (!stopSet.isEmpty() && ksDep.keyMessageFetcher == nil) {
					ok = false
					break
				}
			}
			ok = ok && len(cut) > 0
		}
		if ok {
			dependenciesHash = computeDependenciesHash(cut)
		}
		rc.lock.RUnlock()
		if !ok {
			deepEntryWritesTotal.WithLabelValues(tierName, stopSet.name, "CutUnavailable").Inc()
			finerEntry = nil
			continue
		}

		var cutListReference *model_core.Decodable[TReference]
		if !stopSet.isEmpty() {
			// Store the list of keys in the cut, unless the
			// list that was read is identical.
			if existingCut, ok := cutsRead[stopSet]; ok && slices.Equal(cut, existingCut.cut) {
				cutListReference = &existingCut.reference
			} else {
				cutTagKeyHash, err := rc.getDeepCutKeysTagKeyHash(ks, stopSet)
				if err != nil {
					return err
				}
				keys, err := rc.getKeysForSortedList(ctx, cut)
				if err != nil {
					return err
				}
				storedCutListReference, err := rc.storeLookupResult(
					ctx,
					ks,
					cutTagKeyHash,
					model_core.NewPatchedMessage(
						(&model_evaluation_cache_pb.LookupResultBuilder{}).
							SetDeepCutKeys(
								(&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
									SetElements(btree.BuildAll(keys.Message)).
									Build(),
							),
						keys.Patcher,
					),
					/* whenSettled = */ true,
				)
				if err != nil {
					return err
				}
				decodableCutListReference := model_core.CopyDecodable(cutTagKeyHash, storedCutListReference)
				cutListReference = &decodableCutListReference
				deepEntryWritesTotal.WithLabelValues(tierName, stopSet.name, "Cut").Inc()
			}
		}

		// Store the deep entry itself.
		var coveredDeepEntries model_core.PatchedMessage[[]deepEntryReferencesNode, TMetadata]
		if len(covered) > 0 {
			coveredDeepEntries, err = rc.buildDeepEntryReferences(ctx, covered)
			if err != nil {
				return err
			}
		}
		tagKeyHash, err := rc.getDeepEntryTagKeyHash(ks, stopSet, dependenciesHash[:])
		if err != nil {
			return err
		}
		addReference := func(patcher *model_core.ReferencePatcher[TMetadata], reference model_core.Decodable[TReference]) protorecord.Built[model_core_pb.DecodableReferenceView] {
			return patcher.AddDecodableReference(
				model_core.CopyDecodable(
					reference,
					model_core.CaptureExistingObject(rc.objectManager, reference.Value),
				),
			).Build()
		}
		deepEntryReference, err := rc.storeLookupResult(
			ctx,
			ks,
			tagKeyHash,
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				hitDeep := (&model_evaluation_cache_pb.LookupResult_HitDeepBuilder{}).
					SetGraphletLookupResultReference(addReference(patcher, uvs.hitGraphletLookupResultReference))
				if cutListReference != nil {
					hitDeep.SetCutKeysLookupResultReference(addReference(patcher, *cutListReference))
				}
				if finerEntry != nil {
					hitDeep.SetFinerDeepEntryReference(addReference(patcher, finerEntry.reference))
				}
				if len(coveredDeepEntries.Message) > 0 {
					hitDeep.SetCoveredDeepEntries(
						(&list_pb.ListBuilder[model_core_btree_pb.NodeView[model_evaluation_cache_pb.LookupResult_DeepEntryReferenceView, wellknown.EmptyView]]{}).
							SetElements(btree.BuildAll(coveredDeepEntries.Message)).
							Build(),
					)
					patcher.Merge(coveredDeepEntries.Patcher)
				}
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).SetHitDeep(hitDeep.Build())
			}),
			/* whenSettled = */ true,
		)
		if err != nil {
			return err
		}
		deepEntryWritesTotal.WithLabelValues(tierName, stopSet.name, "Entry").Inc()
		if uncovered > 0 {
			deepEntryWritesTotal.WithLabelValues(tierName, stopSet.name, "Uncovered").Add(float64(uncovered))
		}

		// Record the entry, so that walks of keys above can
		// continue from its cut, and deep entries of keys above
		// can refer to it.
		entry := deepEntry[TReference, TMetadata]{
			cut:       cut,
			reference: model_core.CopyDecodable(tagKeyHash, deepEntryReference),
		}
		rc.lock.Lock()
		if err := ctx.Err(); err != nil {
			// The key was invalidated while its deep
			// entries were being written.
			rc.lock.Unlock()
			return err
		}
		ks.getDeepKeyStateLocked().entries[stopSet] = entry
		rc.lock.Unlock()
		finerEntry = &entry
	}
	return nil
}

// deepEntryReferencesNode is a node of the B-tree containing the
// references to the deep entries of keys below a key.
type deepEntryReferencesNode = btree.Node[model_evaluation_cache_pb.LookupResult_DeepEntryReferenceView, wellknown.EmptyView, struct{}]

// buildDeepEntryReferences builds a B-tree containing a sorted list of
// references to deep entries, without duplicates.
func (rc *RecursiveComputer[TReference, TMetadata]) buildDeepEntryReferences(ctx context.Context, references []model_core.Decodable[TReference]) (model_core.PatchedMessage[[]deepEntryReferencesNode, TMetadata], error) {
	slices.SortFunc(references, func(a, b model_core.Decodable[TReference]) int {
		return bytes.Compare(a.Value.GetLocalReference().GetRawReference(), b.Value.GetLocalReference().GetRawReference())
	})
	references = slices.CompactFunc(references, func(a, b model_core.Decodable[TReference]) bool {
		return a.Value.GetLocalReference() == b.Value.GetLocalReference()
	})

	builder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_evaluation_cache_pb.LookupResult_DeepEntryReferenceView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_evaluation_cache_pb.LookupResult_DeepEntryReferenceView]{}),
	)
	defer builder.Discard()
	for _, reference := range references {
		if err := builder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) deepEntryReferencesNode {
			return btree.NewLeaf[model_evaluation_cache_pb.LookupResult_DeepEntryReferenceView, wellknown.EmptyView](
				(&model_evaluation_cache_pb.LookupResult_DeepEntryReferenceBuilder{}).
					SetReference(
						patcher.AddDecodableReference(
							model_core.CopyDecodable(
								reference,
								model_core.CaptureExistingObject(rc.objectManager, reference.Value),
							),
						).Build(),
					).
					Build(),
				struct{}{},
			)
		})); err != nil {
			return model_core.PatchedMessage[[]deepEntryReferencesNode, TMetadata]{}, err
		}
	}
	return builder.FinalizeList()
}
