package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"maps"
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
)

// PROTOTYPE: deep entries for the global frontier set (f6-design.md
// §4, frontier-set.md §6).
//
// A deep entry of key K for stop set S is a tag whose key contains K,
// the scope DEEP, a hash of S, and a hash of the values of the keys in
// the cut of K for S. It refers to the LookupResult containing K's
// graphlet. A hit validates everything between K and the cut, which
// therefore doesn't need to be looked up.
//
// The keys in the cut are stored as advice under a second tag having
// scope DEEP_CUT. A lookup resolves this tag, evaluates the keys in
// the cut (which may themselves have deep entries), and resolves the
// deep entry. On a miss, the next finer stop set is tried, and
// eventually today's lookups of the initial entry, graphlet and value.
//
// The cut is computed by walking the hoisted dependencies of evaluated
// keys, stopping at overridden keys and keys whose tier is part of the
// stop set. This is valid because keys whose types are part of the
// frontier are never nested: every path from a key to a key in its cut
// passes through its hoisted dependencies.

var (
	frontierPrometheusMetrics sync.Once

	frontierDeepLookupsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_lookups_total",
			Help:      "Number of lookups of deep entries, by kind of key, stop set and outcome.",
		},
		[]string{"key", "stop_set", "outcome"},
	)
	frontierDeepEntryCoveredLookupResults = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_entry_covered_lookup_results",
			Help:      "Number of references to lookup results that deep entries keep alive, by kind of key and stop set.",
			Buckets:   prometheus.ExponentialBuckets(1, 4, 10),
		},
		[]string{"key", "stop_set"},
	)
	frontierDeepEntriesWrittenTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_entries_written_total",
			Help:      "Number of deep entries and lists of keys in cuts written, by kind of key, stop set and what was written.",
		},
		[]string{"key", "stop_set", "written"},
	)
)

func registerFrontierMetrics() {
	frontierPrometheusMetrics.Do(func() {
		prometheus.MustRegister(frontierDeepLookupsTotal)
		prometheus.MustRegister(frontierDeepEntriesWrittenTotal)
		prometheus.MustRegister(frontierDeepEntryCoveredLookupResults)
	})
}

func (fks *frontierKeyState[TReference, TMetadata]) getMetricsKeyLabel() string {
	if fks.isRequested {
		return "Requested"
	}
	return "Frontier"
}

// MarkRequestedKey marks a key as being requested, meaning that it
// gets the deep entries of requested keys. This must be called before
// evaluation starts.
func (rc *RecursiveComputer[TReference, TMetadata]) MarkRequestedKey(ks *KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	ks.isRequested = true
	rc.lock.Unlock()
}

// getDeepStopSets returns the stop sets for which a key has deep
// entries, ordered from coarse to fine.
func (rc *RecursiveComputer[TReference, TMetadata]) getDeepStopSets(ks *KeyState[TReference, TMetadata]) []*StopSet {
	f := rc.frontier
	if f == nil {
		return nil
	}
	if ks.isRequested {
		return f.requestedKeyStopSets
	}
	if ks.tier >= 0 {
		return f.tierStopSets[ks.tier]
	}
	return nil
}

func (rc *RecursiveComputer[TReference, TMetadata]) getDeepTagKeyHash(ks *KeyState[TReference, TMetadata], scope model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_Scope, stopSet *StopSet, dependenciesHash []byte) (model_tag.DecodableKeyHash, error) {
	return rc.getCacheLookupTagKeyHash(
		ks,
		(&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).
			SetScope(scope).
			SetDependenciesHash(dependenciesHash).
			SetStopSetHash(stopSet.hash[:]),
	)
}

// getSortedOverriddenKeysLocked returns the keys for which overrides
// are present, sorted by key reference. This is used as the cut of the
// empty stop set.
func (rc *RecursiveComputer[TReference, TMetadata]) getSortedOverriddenKeysLocked() []*KeyState[TReference, TMetadata] {
	return sortedKeyStates(rc.overriddenKeys)
}

// deepLookingUpValueState is the value state of a key for which deep
// entries are being looked up.
type deepLookingUpValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// Index of the stop set whose deep entry is being looked up.
	stopSetIndex int
	// If set, the keys in the cut for the current stop set,
	// sorted by key reference.
	cut []*KeyState[TReference, TMetadata]
	// If set, the LookupResult containing the list of keys in the
	// cut.
	cutListReference *model_core.Decodable[TReference]
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	stopSets := rc.getDeepStopSets(ks)
	stopSetIndex, cut, cutListReference := vs.stopSetIndex, vs.cut, vs.cutListReference
	keyLabel := ks.getMetricsKeyLabel()

	// PROTOTYPE: units of fan-out that are evaluated by another
	// builder are only looked up through their whole-input entry,
	// which is the first stop set. On a miss, the key waits.
	delegate := false
	if stopSetIndex == 0 && cut == nil {
		if rc.shouldDelegate(ks) {
			delegate = true
			stopSets = stopSets[:1]
		}
	}

	for ; stopSetIndex < len(stopSets); stopSetIndex, cut, cutListReference = stopSetIndex+1, nil, (*model_core.Decodable[TReference])(nil) {
		stopSet := stopSets[stopSetIndex]
		if cut == nil {
			if stopSet.isEmpty() {
				rc.lock.RLock()
				cut = rc.getSortedOverriddenKeysLocked()
				rc.lock.RUnlock()
			} else {
				// Obtain the keys that were part of the
				// cut the last time a deep entry was
				// written.
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				cutLookupResult, readCutListReference, found, err := rc.readLookupResult(ctx, cutTagKeyHash)
				cutListReference = &readCutListReference
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !found {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					continue
				}
				cutKeys := cutLookupResult.Message.GetDeepCutKeys()
				if !cutKeys.IsSet() {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					continue
				}
				var ok bool
				cut, ok, err = rc.resolveCachedKeys(ctx, model_core.Nested(cutLookupResult, cutKeys.GetElements()))
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !ok || len(cut) == 0 {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					cut = nil
					continue
				}
				rc.lock.Lock()
				if ks.cutsRead == nil {
					ks.cutsRead = map[*StopSet]cutRead[TReference, TMetadata]{}
				}
				ks.cutsRead[stopSet] = cutRead[TReference, TMetadata]{
					cut:       cut,
					reference: cutListReference,
				}
				rc.lock.Unlock()
			}
		}

		// Wait for all keys in the cut to be evaluated, and
		// compute the hash of their keys and values.
		var unevaluatedDependencies []*KeyState[TReference, TMetadata]
		usable := true
		var dependenciesHash []byte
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
			h := computeDependenciesHash(cut)
			dependenciesHash = h[:]
		}
		rc.lock.RUnlock()
		if !usable {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Unusable").Inc()
			continue
		}
		if len(unevaluatedDependencies) > 0 {
			return &deepLookingUpValueState[TReference, TMetadata]{
				stopSetIndex:     stopSetIndex,
				cut:              cut,
				cutListReference: cutListReference,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		lookupResult, deepEntryReference, found, err := rc.readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if !found {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		hitDeep := lookupResult.Message.GetHitDeep()
		if !hitDeep.IsSet() {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResultReference, err := model_core.FlattenDecodableReference(model_core.Nested(lookupResult, hitDeep.GetGraphletLookupResultReference()))
		if err != nil {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResult, err := rc.lookupResultReader.ReadObject(ctx, graphletLookupResultReference)
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		if graphletLookupResult.Message.WhichResult() != model_evaluation_cache_pb.LookupResult_HitGraphlet_case {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(graphletLookupResult, graphletLookupResult.Message.GetHitGraphlet()))
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		if err != nil {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Hit").Inc()

		// Remember the entry, so that deep entries of parents
		// can refer to it to keep the keys between this key and
		// the cut alive, and can continue from the cut.
		rc.lock.Lock()
		ks.setDeepEntry(stopSet, newCutKeysLocked(cut), deepEntryReference, cutListReference)
		rc.lock.Unlock()

		// The keys between this key and the cut are not
		// evaluated. The cut takes the place of the hoisted
		// dependencies. As keys having deep entries are never
		// nested, there is no need to compute settled
		// dependencies.
		return &variableDependenciesUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState:     rc.newVariableDependencyValueState(ks.keyReference, value),
			hitGraphletLookupResultReference: graphletLookupResultReference,
			hoistedVariableDependencies:      cut,
			deepStopSet:                      stopSet,
		}, nil
	}

	if delegate {
		// Keys without variable dependencies have no deep
		// entries. Their value is stored in the initial lookup
		// result.
		rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		rootLookupResult, rootLookupResultReference, found, err := rc.readLookupResult(ctx, rootTagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if found && rootLookupResult.Message.WhichResult() == model_evaluation_cache_pb.LookupResult_HitValue_case {
			return &noDependenciesUploadedValueState[TReference, TMetadata]{
				hitValueLookupResultReference: rootLookupResultReference,
			}, nil
		}
		return &waitingValueState[TReference, TMetadata]{}, nil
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

// cutKey is a key in the cut of a key for a stop set.
type cutKey[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyReference                    object.LocalReference
	dependenciesHashRecordReference object.LocalReference
	// The key's state, if the key has been evaluated by this
	// RecursiveComputer.
	keyState *KeyState[TReference, TMetadata]
	// The key's message, if keyState is nil. This is the case for
	// keys obtained from a cut summary (see readCutSummary()).
	keyMessage compactMessage[TReference]
}

// getKeyMessage returns the message of a key in a cut.
func (ck *cutKey[TReference, TMetadata]) getKeyMessage() (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], error) {
	if ck.keyState != nil {
		return ck.keyState.keyMessage.get()
	}
	return ck.keyMessage.get()
}

// newCutKeysLocked converts a list of evaluated keys to keys in a cut.
// This function must be called with the RecursiveComputer's lock held.
func newCutKeysLocked[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](keyStates []*KeyState[TReference, TMetadata]) []cutKey[TReference, TMetadata] {
	cut := make([]cutKey[TReference, TMetadata], 0, len(keyStates))
	for _, ks := range keyStates {
		cut = append(cut, cutKey[TReference, TMetadata]{
			keyReference:                    ks.keyReference,
			dependenciesHashRecordReference: ks.valueState.getDependenciesHashRecordReference(),
			keyState:                        ks,
		})
	}
	return cut
}

// computeCutDependenciesHash computes the hash of the keys and values of
// the keys in a cut, which must be sorted by key reference. It is
// identical to computeDependenciesHash() for the corresponding
// KeyStates.
func computeCutDependenciesHash[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](cut []cutKey[TReference, TMetadata]) [sha256.Size]byte {
	hasher := sha256.New()
	for _, ck := range cut {
		hasher.Write(ck.dependenciesHashRecordReference.GetRawReference())
	}
	return [sha256.Size]byte(hasher.Sum(nil))
}

// deepEntry describes a deep entry of a key that was either written or
// obtained through a hit during this build.
type deepEntry[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// The keys in the cut, sorted by key reference.
	cut []cutKey[TReference, TMetadata]
	// The LookupResult of the deep entry.
	reference model_core.Decodable[TReference]
	// The LookupResult containing the list of keys in the cut, if
	// any. Whole-input entries don't have one.
	cutListReference *model_core.Decodable[TReference]
	// For entries obtained through a hit, cut summaries that have
	// been read from the entry, indexed by the tiers of their stop
	// set. A nil value indicates that the entry does not contain a
	// summary for the stop set.
	cutSummaries map[uint64][]cutKey[TReference, TMetadata]
}

// references returns the references of the LookupResults of the deep
// entry and its list of keys in the cut.
func (e *deepEntry[TReference, TMetadata]) references() []model_core.Decodable[TReference] {
	if e.cutListReference == nil {
		return []model_core.Decodable[TReference]{e.reference}
	}
	return []model_core.Decodable[TReference]{e.reference, *e.cutListReference}
}

// cutRead contains the list of keys in the cut of a key that was read
// from storage while looking up a deep entry, and the LookupResult that
// contained it.
type cutRead[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	cut       []*KeyState[TReference, TMetadata]
	reference *model_core.Decodable[TReference]
}

// equals returns whether a list of keys that was read from storage is
// identical to a cut that was computed.
func (cr *cutRead[TReference, TMetadata]) equals(cut []cutKey[TReference, TMetadata]) bool {
	if len(cr.cut) != len(cut) {
		return false
	}
	for i, ks := range cr.cut {
		if ks.keyReference != cut[i].keyReference {
			return false
		}
	}
	return true
}

// setDeepEntry records that a key has a deep entry for a given stop
// set. This method must be called with the RecursiveComputer's lock
// held.
func (fks *frontierKeyState[TReference, TMetadata]) setDeepEntry(stopSet *StopSet, cut []cutKey[TReference, TMetadata], reference model_core.Decodable[TReference], cutListReference *model_core.Decodable[TReference]) {
	if fks.deepEntries == nil {
		fks.deepEntries = map[*StopSet]deepEntry[TReference, TMetadata]{}
	}
	fks.deepEntries[stopSet] = deepEntry[TReference, TMetadata]{
		cut:              cut,
		reference:        reference,
		cutListReference: cutListReference,
	}
}

// findDeepEntry returns a deep entry of the key whose stop set contains
// a given stop set. Every path from the key to a key in its cut for the
// given stop set then passes through a key in the cut of that entry.
// Of the eligible entries, the one with the coarsest stop set is
// returned, so that the choice does not depend on the order in which
// entries were recorded. This method must be called with the
// RecursiveComputer's lock held.
func (fks *frontierKeyState[TReference, TMetadata]) findDeepEntry(stopSet *StopSet) (deepEntry[TReference, TMetadata], *StopSet, bool) {
	var best deepEntry[TReference, TMetadata]
	var bestStopSet *StopSet
	for entryStopSet, entry := range fks.deepEntries {
		if stopSet.isSubsetOf(entryStopSet) && (bestStopSet == nil || entryStopSet.tiers < bestStopSet.tiers) {
			best, bestStopSet = entry, entryStopSet
		}
	}
	return best, bestStopSet, bestStopSet != nil
}

// keepsLeaseReferences returns whether the references of the lookup
// results that lookups of a key need are gathered, so that deep
// entries of parents can refer to them (f6-design.md §4.4).
func (rc *RecursiveComputer[TReference, TMetadata]) keepsLeaseReferences() bool {
	f := rc.frontier
	if f == nil {
		return false
	}
	if len(f.requestedKeyStopSets) > 0 {
		return true
	}
	for _, stopSets := range f.tierStopSets {
		if len(stopSets) > 0 {
			return true
		}
	}
	return false
}

// computedCut is the cut of a key in the frontier for a given stop set,
// as computed by computeCutLocked(), together with the lookup results
// it covers.
type computedCut[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	cut     []cutKey[TReference, TMetadata]
	covered []model_core.Decodable[TReference]
}

// cutOutcome is the outcome of computeCutLocked().
type cutOutcome int

const (
	// cutComputed indicates that the cut was computed.
	cutComputed cutOutcome = iota
	// cutUnavailable indicates that the cut cannot be computed.
	cutUnavailable
	// cutPending indicates that the cut cannot be computed yet,
	// as some of the keys between the key and its cut have not
	// been uploaded.
	cutPending
	// cutNeedsSummary indicates that the cut cannot be computed
	// yet, as the walk passes through a key that was obtained
	// through a deep entry, whose cut summary for the stop set has
	// not been read yet.
	cutNeedsSummary
)

// computeCutLocked computes the cut of an evaluated key for a given
// stop set: the nearest keys below it that are overridden or whose
// tier is part of the stop set. In addition to that, it returns the
// references of the lookup results that need to be kept alive while
// lookups of the keys between the key and its cut are skipped
// (f6-design.md §4.4).
//
// Where a key between the key and its cut has a deep entry whose stop
// set contains the requested one, the walk continues from the cut of
// that entry, and the entry is referenced instead of the lookup
// results of the keys it covers. For the empty stop set, the walk
// stops at the whole-input entries of keys in the frontier.
//
// Where the walk passes through a key that was obtained through a deep
// entry whose stop set does not contain the requested one (typically a
// whole-input entry), the keys below it have not been visited. The cut
// summary stored in that entry is used instead. If it has not been
// read yet, cutNeedsSummary is returned, together with the key.
//
// The cut cannot be computed if some of the keys below the key failed,
// or if no cut summary is available where one is needed.
//
// This method must be called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCutLocked(ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata], stopSet *StopSet) ([]cutKey[TReference, TMetadata], []model_core.Decodable[TReference], cutOutcome, *KeyState[TReference, TMetadata]) {
	keepsLeaseReferences := rc.keepsLeaseReferences()
	cut := map[object.LocalReference]cutKey[TReference, TMetadata]{}
	visited := map[*KeyState[TReference, TMetadata]]struct{}{ks: {}}
	var covered []model_core.Decodable[TReference]

	// addCutKey adds a key in the cut of another key to the cut.
	// The version for which a KeyState is known is preferred.
	addCutKey := func(ck cutKey[TReference, TMetadata]) {
		if existing, ok := cut[ck.keyReference]; !ok || existing.keyState == nil {
			if ck.keyState == nil {
				if ksCut, ok := rc.keys[ck.keyReference]; ok && ksCut.valueState.isEvaluated() && ksCut.valueState.getError() == nil && ksCut.valueState.isVariableDependency() {
					ck.keyState = ksCut
				}
			}
			cut[ck.keyReference] = ck
		}
	}

	// addToCut adds an evaluated key to the cut.
	addToCut := func(ksCut *KeyState[TReference, TMetadata]) bool {
		vsCut := ksCut.valueState
		if !vsCut.isEvaluated() || vsCut.getError() != nil || !vsCut.isVariableDependency() || (!stopSet.isEmpty() && !ksCut.keyMessage.isSet()) {
			return false
		}
		cut[ksCut.keyReference] = cutKey[TReference, TMetadata]{
			keyReference:                    ksCut.keyReference,
			dependenciesHashRecordReference: vsCut.getDependenciesHashRecordReference(),
			keyState:                        ksCut,
		}
		return true
	}

	// expand returns the keys through which the walk continues
	// below a key between the key and its cut.
	expand := func(ksExpand *KeyState[TReference, TMetadata], vsExpand valueState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], cutOutcome) {
		if !vsExpand.isEvaluated() {
			return nil, cutUnavailable
		}
		if vsExpand.getError() != nil {
			return nil, cutUnavailable
		}
		uvs, ok := vsExpand.(*variableDependenciesUploadedValueState[TReference, TMetadata])
		if !ok {
			if keepsLeaseReferences {
				// The key has been evaluated, but not
				// uploaded yet.
				return nil, cutPending
			}
			return vsExpand.getHoistedDependencies(), cutComputed
		}
		if uvs.deepStopSet != nil {
			// The keys between this key and the cut of
			// the entry that yielded the hit have not
			// been evaluated.
			if !stopSet.isSubsetOf(uvs.deepStopSet) {
				return nil, cutUnavailable
			}
			if entry, ok := ksExpand.deepEntries[uvs.deepStopSet]; ok {
				covered = append(covered, entry.references()...)
			}
		}
		covered = append(covered, uvs.hitGraphletLookupResultReference)
		covered = append(covered, uvs.leaseReferences...)
		return uvs.hoistedVariableDependencies, cutComputed
	}

	pending, outcome := expand(ks, vs)
	if outcome != cutComputed {
		return nil, nil, outcome, nil
	}
	// The key's own graphlet is referenced by the entry itself.
	// Refer to the lookup results needed to look up the key
	// itself, so that they remain alive while hits on its deep
	// entries skip them. Finer deep entries of the key are
	// referenced by uploadDeepEntries().
	covered = covered[:0]
	if uvs, ok := vs.(*variableDependenciesUploadedValueState[TReference, TMetadata]); ok {
		if uvs.deepStopSet != nil {
			if entry, ok := ks.deepEntries[uvs.deepStopSet]; ok {
				covered = append(covered, entry.references()...)
			}
		}
		covered = append(covered, uvs.leaseReferences...)
	}
	pending = slices.Clone(pending)
	for len(pending) > 0 {
		ksDep := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := visited[ksDep]; ok {
			continue
		}
		visited[ksDep] = struct{}{}
		if ksDep.valueState.isOverridden() || stopSet.containsTier(ksDep.tier) {
			if !addToCut(ksDep) {
				return nil, nil, cutUnavailable, nil
			}
			continue
		}
		if entry, entryStopSet, ok := ksDep.findDeepEntry(stopSet); ok {
			if keepsLeaseReferences {
				covered = append(covered, entry.references()...)
			}
			if entryStopSet.tiers == stopSet.tiers {
				// The entry's cut is part of the cut.
				for _, ck := range entry.cut {
					addCutKey(ck)
				}
				continue
			}
			// The entry's cut is above the cut. Continue
			// the walk from it.
			for _, ck := range entry.cut {
				ksCut := ck.keyState
				if ksCut == nil {
					// Keys obtained from a cut summary
					// may not have been evaluated by
					// this RecursiveComputer.
					var ok bool
					ksCut, ok = rc.keys[ck.keyReference]
					if !ok || !ksCut.valueState.isEvaluated() {
						return nil, nil, cutUnavailable, nil
					}
				}
				pending = append(pending, ksCut)
			}
			continue
		}
		if uvs, ok := ksDep.valueState.(*variableDependenciesUploadedValueState[TReference, TMetadata]); ok && uvs.deepStopSet != nil && !stopSet.isSubsetOf(uvs.deepStopSet) {
			// The keys below this key have not been
			// visited. Use the cut summary of the entry
			// that yielded the hit.
			entry, ok := ksDep.deepEntries[uvs.deepStopSet]
			if !ok {
				return nil, nil, cutUnavailable, nil
			}
			summary, ok := entry.cutSummaries[stopSet.tiers]
			if !ok {
				return nil, nil, cutNeedsSummary, ksDep
			}
			if summary == nil {
				return nil, nil, cutUnavailable, nil
			}
			if keepsLeaseReferences {
				covered = append(covered, entry.references()...)
			}
			for _, ck := range summary {
				addCutKey(ck)
			}
			continue
		}
		if computed, ok := ksDep.computedCuts[stopSet]; ok {
			// The cut of this key has been computed
			// before. Walking through the key yields the
			// same keys and lookup results, plus the
			// lookup result of the key's own graphlet.
			for _, ck := range computed.cut {
				addCutKey(ck)
			}
			if uvs, ok := ksDep.valueState.(*variableDependenciesUploadedValueState[TReference, TMetadata]); ok {
				covered = append(covered, uvs.hitGraphletLookupResultReference)
			}
			covered = append(covered, computed.covered...)
			continue
		}
		hoisted, outcome := expand(ksDep, ksDep.valueState)
		if outcome != cutComputed {
			return nil, nil, outcome, nil
		}
		pending = append(pending, hoisted...)
	}
	sortedCut := slices.SortedFunc(maps.Values(cut), func(a, b cutKey[TReference, TMetadata]) int {
		return bytes.Compare(a.keyReference.GetRawReference(), b.keyReference.GetRawReference())
	})
	if ks.isNeverNested() && ks.valueState == vs {
		// Remember the cut, so that walks of parents of the
		// key don't need to visit the keys below it again.
		// Without this, computing the cut summaries of all
		// keys in the frontier is quadratic in the size of
		// the graph.
		if ks.computedCuts == nil {
			ks.computedCuts = map[*StopSet]computedCut[TReference, TMetadata]{}
		}
		ks.computedCuts[stopSet] = computedCut[TReference, TMetadata]{
			cut:     sortedCut,
			covered: slices.Clone(covered),
		}
	}
	return sortedCut, covered, cutComputed, nil
}

// computeCut calls computeCutLocked(), waiting for keys between the
// key and its cut to be uploaded, and reading cut summaries if needed.
// Keys are uploaded in the order in which they were evaluated, and keys
// below a key are evaluated before it, so this does not deadlock.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCut(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata], stopSet *StopSet) ([]cutKey[TReference, TMetadata], []model_core.Decodable[TReference], cutOutcome, error) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	for {
		cut, covered, outcome, ksSummary := rc.computeCutLocked(ks, vs, stopSet)
		switch outcome {
		case cutPending:
			if err := rc.completedKeysWait.Wait(ctx, &rc.lock); err != nil {
				// Wait() returns without the lock held
				// if the context is done.
				rc.lock.Lock()
				return nil, nil, cutUnavailable, err
			}
		case cutNeedsSummary:
			entryStopSet := ksSummary.valueState.(*variableDependenciesUploadedValueState[TReference, TMetadata]).deepStopSet
			entryReference := ksSummary.deepEntries[entryStopSet].reference
			rc.lock.Unlock()
			summary, err := rc.readCutSummary(ctx, entryReference, stopSet)
			rc.lock.Lock()
			if err != nil {
				return nil, nil, cutUnavailable, err
			}
			entry := ksSummary.deepEntries[entryStopSet]
			if entry.cutSummaries == nil {
				entry.cutSummaries = map[uint64][]cutKey[TReference, TMetadata]{}
			}
			entry.cutSummaries[stopSet.tiers] = summary
			ksSummary.deepEntries[entryStopSet] = entry
		default:
			return cut, covered, outcome, nil
		}
	}
}

// readCutSummary reads the cut summary for a given stop set from the
// LookupResult of a deep entry. Nil is returned if the entry does not
// contain a valid summary for the stop set.
func (rc *RecursiveComputer[TReference, TMetadata]) readCutSummary(ctx context.Context, entryReference model_core.Decodable[TReference], stopSet *StopSet) ([]cutKey[TReference, TMetadata], error) {
	lookupResult, err := rc.lookupResultReader.ReadObject(ctx, entryReference)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, nil
	}
	for _, summary := range lookupResult.Message.GetHitDeep().GetCutSummaries().All() {
		if !bytes.Equal(summary.GetStopSetHash(), stopSet.hash[:]) {
			continue
		}
		var cut []cutKey[TReference, TMetadata]
		ok, err := rc.forEachCachedKey(ctx, model_core.Nested(lookupResult, summary.GetKeys().GetElements()), func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) {
			cut = append(cut, cutKey[TReference, TMetadata]{
				keyReference: keyReference,
				keyMessage:   newCompactMessage(key),
			})
		})
		if err != nil {
			return nil, err
		}
		references := summary.GetDependenciesHashRecordReferences()
		const referenceSizeBytes = object.SHA256V1ReferenceSizeBytes
		if !ok || len(references) != len(cut)*referenceSizeBytes {
			return nil, nil
		}
		for i := range cut {
			reference, err := rc.referenceFormat.NewLocalReference(references[i*referenceSizeBytes : (i+1)*referenceSizeBytes])
			if err != nil {
				return nil, nil
			}
			cut[i].dependenciesHashRecordReference = reference
		}
		return cut, nil
	}
	return nil, nil
}

// getKeysForCut creates a B-tree of the keys in a cut.
func (rc *RecursiveComputer[TReference, TMetadata]) getKeysForCut(ctx context.Context, cut []cutKey[TReference, TMetadata]) (model_core.PatchedMessage[[]keysNode, TMetadata], error) {
	keysBuilder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_core_pb.AnyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.AnyView]{}),
	)
	defer keysBuilder.Discard()
	for _, ck := range cut {
		key, err := ck.getKeyMessage()
		if err != nil {
			return model_core.PatchedMessage[[]keysNode, TMetadata]{}, err
		}
		if err := keysBuilder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) keysNode {
			return btree.NewLeaf[model_core_pb.AnyView, wellknown.EmptyView](
				model_core.EmbedTopLevelAny(patcher, rc.objectManager, key).Build(),
				struct{}{},
			)
		})); err != nil {
			return model_core.PatchedMessage[[]keysNode, TMetadata]{}, err
		}
	}
	return keysBuilder.FinalizeList()
}

// buildCutSummaries computes the cuts of a key in the frontier for all
// stop sets that do not contain the key's tier, and builds the
// CutSummary messages that are stored in the key's whole-input entry.
func (rc *RecursiveComputer[TReference, TMetadata]) buildCutSummaries(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) (model_core.PatchedMessage[[]protorecord.Built[model_evaluation_cache_pb.LookupResult_CutSummaryView], TMetadata], error) {
	patcher := model_core.NewReferencePatcher[TMetadata]()
	var summaries []protorecord.Built[model_evaluation_cache_pb.LookupResult_CutSummaryView]
	for _, stopSet := range rc.frontier.summaryStopSets {
		if stopSet.containsTier(ks.tier) {
			continue
		}
		cut, _, outcome, err := rc.computeCut(ctx, ks, vs, stopSet)
		if err != nil {
			patcher.Discard()
			return model_core.PatchedMessage[[]protorecord.Built[model_evaluation_cache_pb.LookupResult_CutSummaryView], TMetadata]{}, err
		}
		if outcome != cutComputed || len(cut) == 0 {
			continue
		}
		keys, err := rc.getKeysForCut(ctx, cut)
		if err != nil {
			patcher.Discard()
			return model_core.PatchedMessage[[]protorecord.Built[model_evaluation_cache_pb.LookupResult_CutSummaryView], TMetadata]{}, err
		}
		references := make([]byte, 0, len(cut)*object.SHA256V1ReferenceSizeBytes)
		for _, ck := range cut {
			references = append(references, ck.dependenciesHashRecordReference.GetRawReference()...)
		}
		summaries = append(summaries, (&model_evaluation_cache_pb.LookupResult_CutSummaryBuilder{}).
			SetStopSetHash(stopSet.hash[:]).
			SetKeys(
				(&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
					SetElements(btree.BuildAll(keys.Message)).
					Build(),
			).
			SetDependenciesHashRecordReferences(references).
			Build())
		patcher.Merge(keys.Patcher)
	}
	return model_core.NewPatchedMessage(summaries, patcher), nil
}

// uploadDeepEntries stores deep entries of a key that has been
// evaluated and uploaded. Entries are written for every stop set,
// except the one through which the value was obtained, and finer ones,
// as the keys between those cuts were not evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadDeepEntries(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) error {
	stopSets := rc.getDeepStopSets(ks)
	if len(stopSets) == 0 {
		return nil
	}
	uvs, ok := vs.(*variableDependenciesUploadedValueState[TReference, TMetadata])
	if !ok {
		// Keys without variable dependencies, or that failed.
		return nil
	}
	if uvs.deepStopSet != nil {
		stopSets = stopSets[:slices.Index(stopSets, uvs.deepStopSet)]
	}

	// Write entries from fine to coarse, so that coarser entries
	// can refer to finer entries of the same key, keeping them
	// alive while lookups of the finer entries are skipped.
	keyLabel := ks.getMetricsKeyLabel()
	var finerEntries []model_core.Decodable[TReference]
	for i := len(stopSets) - 1; i >= 0; i-- {
		stopSet := stopSets[i]

		// Compute the cut, and the lookup results of the keys
		// up to the cut that the entry needs to keep alive.
		cut, covered, outcome, err := rc.computeCut(ctx, ks, vs, stopSet)
		if err != nil {
			return err
		}
		covered = append(covered, finerEntries...)
		rc.lock.RLock()
		ok := outcome == cutComputed
		if stopSet.isEmpty() {
			// The cut of a whole-input entry consists of
			// all overridden keys, so that it can be looked
			// up without a list of keys. The walk above
			// only gathers the lookup results to cover.
			cut = newCutKeysLocked(rc.getSortedOverriddenKeysLocked())
		}
		ok = ok && len(cut) > 0
		var dependenciesHash [sha256.Size]byte
		if ok {
			dependenciesHash = computeCutDependenciesHash(cut)
		}
		var existingCut cutRead[TReference, TMetadata]
		hasCutRead := false
		if ks.keyStateEvaluation != nil {
			existingCut, hasCutRead = ks.cutsRead[stopSet]
		}
		rc.lock.RUnlock()
		if !ok {
			frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "CutUnavailable").Inc()
			continue
		}

		var cutListReference *model_core.Decodable[TReference]
		if !stopSet.isEmpty() {
			// Store the list of keys in the cut, unless
			// the list that was read is identical.
			cutListReference = existingCut.reference
			if !hasCutRead || !existingCut.equals(cut) {
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return err
				}
				keys, err := rc.getKeysForCut(ctx, cut)
				if err != nil {
					return err
				}
				storedCutListReference, err := rc.storeLookupResult(
					ctx,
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
				)
				if err != nil {
					return err
				}
				decodableCutListReference := model_core.CopyDecodable(cutTagKeyHash, storedCutListReference)
				cutListReference = &decodableCutListReference
				frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Cut").Inc()
			}
		}

		// Whole-input entries of keys in the frontier carry the
		// key's cuts for coarser stop sets, so that parents
		// that obtain the key through this entry can still
		// compute their own cuts.
		var cutSummaries model_core.PatchedMessage[[]protorecord.Built[model_evaluation_cache_pb.LookupResult_CutSummaryView], TMetadata]
		if stopSet.isEmpty() && ks.isNeverNested() && rc.frontier.hasWholeInputEntries() {
			cutSummaries, err = rc.buildCutSummaries(ctx, ks, vs)
			if err != nil {
				return err
			}
		}

		// Store the deep entry itself, referring to the lookup
		// result containing the key's graphlet, and the lookup
		// results it keeps alive.
		var coveredLookupResults model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata]
		if len(covered) > 0 {
			coveredLookupResults, err = rc.buildLookupResultReferences(ctx, covered)
			if err != nil {
				return err
			}
		}
		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash[:])
		if err != nil {
			return err
		}
		lookupResultReference, err := rc.storeLookupResult(
			ctx,
			tagKeyHash,
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				hitDeep := (&model_evaluation_cache_pb.LookupResult_HitDeepBuilder{}).
					SetGraphletLookupResultReference(
						patcher.AddDecodableReference(
							model_core.CopyDecodable(
								uvs.hitGraphletLookupResultReference,
								model_core.CaptureExistingObject(rc.objectManager, uvs.hitGraphletLookupResultReference.Value),
							),
						).Build(),
					)
				if len(coveredLookupResults.Message) > 0 {
					hitDeep.SetCoveredLookupResults(
						(&list_pb.ListBuilder[model_core_btree_pb.NodeView[model_core_pb.DecodableReferenceView, wellknown.EmptyView]]{}).
							SetElements(btree.BuildAll(coveredLookupResults.Message)).
							Build(),
					)
					patcher.Merge(coveredLookupResults.Patcher)
				}
				if len(cutSummaries.Message) > 0 {
					hitDeep.SetCutSummaries(protorecord.BuildRepeatedMessage(cutSummaries.Message...))
					patcher.Merge(cutSummaries.Patcher)
				}
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).SetHitDeep(hitDeep.Build())
			}),
		)
		if err != nil {
			return err
		}
		frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Entry").Inc()
		frontierDeepEntryCoveredLookupResults.WithLabelValues(keyLabel, stopSet.name).Observe(float64(len(covered)))

		// Remember the entry, so that the cuts and deep entries
		// of parents can continue from it.
		entry := deepEntry[TReference, TMetadata]{
			cut:              cut,
			reference:        model_core.CopyDecodable(tagKeyHash, lookupResultReference),
			cutListReference: cutListReference,
		}
		finerEntries = append(finerEntries, entry.references()...)
		rc.lock.Lock()
		ks.setDeepEntry(stopSet, entry.cut, entry.reference, entry.cutListReference)
		rc.lock.Unlock()
	}
	return nil
}

// buildLookupResultReferences builds a B-tree containing a sorted list
// of references to LookupResult messages, without duplicates.
func (rc *RecursiveComputer[TReference, TMetadata]) buildLookupResultReferences(ctx context.Context, references []model_core.Decodable[TReference]) (model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata], error) {
	slices.SortFunc(references, func(a, b model_core.Decodable[TReference]) int {
		return bytes.Compare(a.Value.GetLocalReference().GetRawReference(), b.Value.GetLocalReference().GetRawReference())
	})
	references = slices.CompactFunc(references, func(a, b model_core.Decodable[TReference]) bool {
		return a.Value.GetLocalReference() == b.Value.GetLocalReference()
	})

	builder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.DecodableReferenceView]{}),
	)
	defer builder.Discard()
	for _, reference := range references {
		if err := builder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}] {
			return btree.NewLeaf[model_core_pb.DecodableReferenceView, wellknown.EmptyView](
				patcher.AddDecodableReference(
					model_core.CopyDecodable(
						reference,
						model_core.CaptureExistingObject(rc.objectManager, reference.Value),
					),
				).Build(),
				struct{}{},
			)
		})); err != nil {
			return model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata]{}, err
		}
	}
	return builder.FinalizeList()
}
