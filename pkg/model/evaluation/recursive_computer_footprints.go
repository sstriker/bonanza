package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FootprintLimits are the limits on the footprints that builds compute
// for keys (see footprint). Footprints are only computed if
// MaximumSourceKeys is not zero.
type FootprintLimits struct {
	// The maximum number of source keys of a footprint. Source keys
	// that are narrowed from the same key are replaced by that key
	// until no more than this number remain.
	MaximumSourceKeys uint32
	// The maximum number of value leaves of a footprint. Keys that
	// read more have no footprint.
	MaximumValueLeaves uint32
	// The maximum number of impure keys below a key, down to its
	// value leaves. Keys having more have no footprint entry.
	MaximumImpureKeys uint32
}

// The limits on footprints that builders apply. FootprintsFromRecordings
// applies them as well, so that it decides whether builds of a
// workspace use footprints under the same limits.
const (
	// The maximum number of source keys of a footprint. Actions
	// request a number of source keys, which builders cap at this,
	// so that clients can't let builders compute and write
	// arbitrarily large footprints. It leaves room for larger
	// numbers than clients are expected to request.
	MaximumFootprintSourceKeys = 512
	// The maximum number of value leaves of a footprint. Keys that
	// read more have no footprint. In simulated build graphs of up
	// to 4M keys, keys have at most 643 value leaves.
	MaximumFootprintValueLeaves = 1024
	// The maximum number of impure keys below a key, down to its
	// value leaves. Keys having more have no footprint entry, as
	// obtaining a graphlet by its footprint binds every one of them
	// to the claim the entry lists. In bb-storage, keys have at
	// most 973.
	MaximumFootprintImpureKeys = 4096
)

// footprints decides whether a RecursiveComputer computes the
// footprints of keys. Unless noted otherwise, its methods are called
// without the RecursiveComputer's lock held.
type footprints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	// computeKeyFootprint computes the footprint of a key whose
	// evaluation is done, given the value state that evaluate()
	// returned. It is called by the goroutine that evaluated the
	// key, before rc.residentKeys.finishEvaluation().
	computeKeyFootprint(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) *keyFootprint[TReference]
	// wrapEvaluated returns the value state to install for a key
	// whose evaluation is done, given the one that
	// rc.residentKeys.finishEvaluation() returned and the footprint
	// that computeKeyFootprint() returned.
	wrapEvaluated(vs valueState[TReference, TMetadata], kf *keyFootprint[TReference]) valueState[TReference, TMetadata]
	// evaluatedLocked is called when a key has been evaluated, before
	// the graphlets of its hoisted dependencies are required to be
	// uploaded. It is called with the RecursiveComputer's lock held.
	evaluatedLocked(ks *KeyState[TReference, TMetadata])
	// newFootprintEntryBuilder returns the function that builds the
	// footprint entry of a key whose graphlet is uploaded, given the
	// role of the key in footprints and the hoisted dependencies of
	// the graphlet.
	newFootprintEntryBuilder(ks *KeyState[TReference, TMetadata], kf *keyFootprint[TReference], hoistedDependencies []*KeyState[TReference, TMetadata]) footprintEntryBuilder[TReference, TMetadata]
	// getRequestModeLocked returns how a key is requested that the
	// computation of another key requests. It is called with the
	// RecursiveComputer's lock held.
	getRequestModeLocked(requester *KeyState[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) keyRequestMode
	// startLookup is called when the initial lookup result of the
	// graphlet of a key has been obtained. If the key obtains its
	// graphlet by its footprint, the value state that the lookup
	// yields is returned. Otherwise, false is returned, and the key
	// is looked up as it would be without footprints.
	startLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], initial model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata], bool)
}

// disabledFootprints computes no footprints. The RecursiveComputer then
// reads, writes and looks up what it would without footprints.
type disabledFootprints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct{}

func (disabledFootprints[TReference, TMetadata]) computeKeyFootprint(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) *keyFootprint[TReference] {
	return nil
}

func (disabledFootprints[TReference, TMetadata]) wrapEvaluated(vs valueState[TReference, TMetadata], kf *keyFootprint[TReference]) valueState[TReference, TMetadata] {
	return vs
}

func (disabledFootprints[TReference, TMetadata]) evaluatedLocked(ks *KeyState[TReference, TMetadata]) {
}

func (disabledFootprints[TReference, TMetadata]) startLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], initial model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata], bool) {
	return nil, nil, false
}

func (disabledFootprints[TReference, TMetadata]) getRequestModeLocked(requester *KeyState[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) keyRequestMode {
	return keyRequestModeDefault
}

func (disabledFootprints[TReference, TMetadata]) newFootprintEntryBuilder(ks *KeyState[TReference, TMetadata], kf *keyFootprint[TReference], hoistedDependencies []*KeyState[TReference, TMetadata]) footprintEntryBuilder[TReference, TMetadata] {
	panic("footprints are not computed")
}

// enabledFootprints computes the footprint of every key that is
// evaluated.
//
// The footprint of a key is a cut through everything it read: every
// path from the key down to a key that is overridden passes through one
// of its source keys, a key narrowed from one, or one of its value
// leaves. Source keys are tree keys that read a key that is overridden
// (the roots of the modules whose source the client uploads), and the
// keys narrowed from them. Value leaves are keys whose values stand
// for everything they read: tree keys that are neither narrowed nor
// source keys (e.g., the roots of repositories that are fetched), keys
// that read a key that is overridden, keys of functions marked as
// footprint leaves that read a source key, and keys that were obtained
// as graphlets by the values of their hoisted dependencies. If the
// values of all source keys and value leaves of a footprint are the
// same in two builds, so are the values of the key and of every key
// between it and its footprint.
type enabledFootprints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc                *RecursiveComputer[TReference, TMetadata]
	sets              *footprintSets[TReference]
	maximumImpureKeys int

	// Lists of keys of footprint entries that were read, by
	// reference of the object holding the list, the lists that are
	// being read, and the hashes of the values of pairs of lists of
	// value leaves. As keys only have one value per evaluation,
	// each list is read once while a key that compares its
	// footprint, or that was obtained by it, refers to it. Lists
	// that none refers to anymore are garbage collected.
	listsLock            sync.Mutex
	lists                weakMap[object.LocalReference, footprintList[TReference, TMetadata]]
	listsBeingRead       map[object.LocalReference]chan struct{}
	valueLeafValueHashes map[[2]object.LocalReference][sha256.Size]byte
}

func newEnabledFootprints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], limits FootprintLimits) *enabledFootprints[TReference, TMetadata] {
	return &enabledFootprints[TReference, TMetadata]{
		rc:                rc,
		sets:              newFootprintSets[TReference](rc.referenceFormat, int(limits.MaximumSourceKeys), int(limits.MaximumValueLeaves), rc.base.NarrowedFrom),
		maximumImpureKeys: int(limits.MaximumImpureKeys),

		lists:                newWeakMap[object.LocalReference, footprintList[TReference, TMetadata]](),
		listsBeingRead:       map[object.LocalReference]chan struct{}{},
		valueLeafValueHashes: map[[2]object.LocalReference][sha256.Size]byte{},
	}
}

func (f *enabledFootprints[TReference, TMetadata]) computeKeyFootprint(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) *keyFootprint[TReference] {
	var kf *keyFootprint[TReference]
	switch vs := vs.(type) {
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		kf = f.computeFromDependencies(ctx, ks, vs.directVariableDependencies)
	case *variableDependenciesUploadedValueState[TReference, TMetadata]:
		// A graphlet obtained by the values of its hoisted
		// dependencies. What it nests was not compared, so it
		// is a value leaf of the keys depending on it.
		key, err := ks.keyMessageFetcher.getAny(ctx, f.rc)
		if err != nil {
			return nil
		}
		k := f.sets.getKey(ks.keyReference, key, f.rc.base.GetKeyProperties(key).IsTree)
		kf = &keyFootprint[TReference]{
			inherited:   f.sets.getValueLeafFootprint(k),
			isValueLeaf: true,
		}
	default:
		return nil
	}
	f.sets.recordValue(ks.keyReference, vs.getDependenciesHashRecordReference())
	return kf
}

// computeFromDependencies computes the footprint of a key whose value
// was computed, or obtained by the values of its direct dependencies.
func (f *enabledFootprints[TReference, TMetadata]) computeFromDependencies(ctx context.Context, ks *KeyState[TReference, TMetadata], directVariableDependencies []*KeyState[TReference, TMetadata]) *keyFootprint[TReference] {
	key, err := ks.keyMessageFetcher.getAny(ctx, f.rc)
	if err != nil {
		return nil
	}
	rc := f.rc
	properties := rc.base.GetKeyProperties(key)
	isTree := properties.IsTree
	var narrowedFromReference object.LocalReference
	isNarrowed := false
	if isTree {
		if narrowedFrom, ok := rc.base.NarrowedFrom(key); ok {
			narrowedFromReference, err = model_core.ComputeTopLevelMessageReference(narrowedFrom, rc.referenceFormat)
			isNarrowed = err == nil
		}
	}

	kf := &keyFootprint[TReference]{}
	readsOverridden := false
	hasFootprint := true
	var narrowedFromFootprint *keyFootprint[TReference]
	inherited := make([]*footprint[TReference], 0, len(directVariableDependencies))
	var impureKeySets []*impureKeySet[TReference]
	kf.impureKeysBelowKnown = true

	rc.lock.RLock()
	for _, ksDep := range directVariableDependencies {
		if ksDep.valueState.isOverridden() {
			readsOverridden = true
			continue
		}
		vsDep, ok := ksDep.valueState.(*footprintValueState[TReference, TMetadata])
		if !ok {
			hasFootprint = false
			kf.impureKeysBelowKnown = false
			continue
		}
		kfDep := vsDep.footprint
		if isNarrowed && ksDep.keyReference == narrowedFromReference {
			narrowedFromFootprint = kfDep
		}
		if kfDep.inherited == nil {
			hasFootprint = false
		} else {
			inherited = append(inherited, kfDep.inherited)
		}
		if set, known := kfDep.getInheritedImpureKeysBelow(); !known {
			kf.impureKeysBelowKnown = false
		} else if set != nil {
			impureKeySets = append(impureKeySets, set)
		}
	}
	if ks.isImpure {
		if claim, ok := rc.impureClaims[ks.keyReference]; ok {
			impureKeySets = append(impureKeySets, &impureKeySet[TReference]{claims: []*impureClaim[TReference]{claim}})
		}
	}
	rc.lock.RUnlock()

	if kf.impureKeysBelowKnown {
		kf.impureKeysBelow = rc.unionImpureKeySets(impureKeySets)
		if len(kf.impureKeysBelow.getClaims()) > f.maximumImpureKeys {
			kf.impureKeysBelow, kf.impureKeysBelowKnown = nil, false
		}
	}

	// Only source keys and value leaves are interned, as only these
	// are part of footprints.
	switch {
	case isTree && readsOverridden:
		// The root of a module whose source the client uploads.
		kf.own = f.sets.getSourceKeyFootprint(f.sets.getKey(ks.keyReference, key, isTree))
		kf.inherited = kf.own
		return kf
	case isNarrowed && narrowedFromFootprint != nil:
		if narrowedFromFootprint.inherited == nil {
			return kf
		}
		if narrowedFromFootprint.inherited.isSourceKeyFootprint(narrowedFromReference) {
			// A path in the source of a module that the
			// client uploads.
			kf.own = f.sets.getSourceKeyFootprint(f.sets.getKey(ks.keyReference, key, isTree))
		} else {
			// A path in a repository that is not uploaded,
			// which counts as the root of the repository.
			kf.own = narrowedFromFootprint.inherited
		}
		kf.inherited = kf.own
		return kf
	}

	if hasFootprint && !readsOverridden {
		if own, ok := f.sets.union(inherited); ok {
			kf.own = own
		}
	}
	if (isTree && !isNarrowed) || (!isTree && readsOverridden) || (properties.IsFootprintLeaf && kf.own != nil && len(kf.own.sourceKeys.keys) > 0) {
		kf.isValueLeaf = true
		kf.inherited = f.sets.getValueLeafFootprint(f.sets.getKey(ks.keyReference, key, isTree))
	} else {
		kf.inherited = kf.own
	}
	return kf
}

// evaluatedLocked causes the graphlets of value leaves that are
// computed to be uploaded, so that builds that compare footprints can
// look them up. As with other keys whose graphlets are uploaded, so are
// the graphlets of their hoisted dependencies. Graphlets that were
// obtained from storage are value leaves as well, but are not written
// again.
func (*enabledFootprints[TReference, TMetadata]) evaluatedLocked(ks *KeyState[TReference, TMetadata]) {
	if vs, ok := ks.valueState.(*footprintValueState[TReference, TMetadata]); ok && vs.footprint.isValueLeaf {
		if _, isUploaded := vs.valueState.(*variableDependenciesUploadedValueState[TReference, TMetadata]); !isUploaded {
			ks.mustUploadGraphlet = true
		}
	}
}

// getRequestModeLocked causes a path that is narrowed from another path
// to be computed without a lookup if it is requested by a path that is
// computed that way, so that the paths that a footprint lists can be
// narrowed from the root of the tree without looking them up.
func (f *enabledFootprints[TReference, TMetadata]) getRequestModeLocked(requester *KeyState[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) keyRequestMode {
	if requester.requestMode == keyRequestModeNarrowed {
		if _, ok := f.rc.base.NarrowedFrom(key); ok {
			return keyRequestModeNarrowed
		}
	}
	return keyRequestModeDefault
}

func (*enabledFootprints[TReference, TMetadata]) wrapEvaluated(vs valueState[TReference, TMetadata], kf *keyFootprint[TReference]) valueState[TReference, TMetadata] {
	if kf == nil {
		return vs
	}
	return &footprintValueState[TReference, TMetadata]{
		valueState: vs,
		footprint:  kf,
	}
}

// footprintValueState is the value state of a key that has been
// evaluated in a build that computes footprints. It wraps the value
// state the key would have otherwise, so that builds that don't compute
// footprints don't use more memory.
type footprintValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	valueState[TReference, TMetadata]

	footprint *keyFootprint[TReference]
	// If the key was obtained by its footprint entry, the lists of
	// keys of the entry. These are kept, so that other keys whose
	// entries share them don't read them again while the key is
	// resident.
	lists *footprintEntryLists[TReference, TMetadata]
}

// withValueState returns the value state with which the wrapped value
// state is replaced.
func (vs *footprintValueState[TReference, TMetadata]) withValueState(newValueState valueState[TReference, TMetadata]) valueState[TReference, TMetadata] {
	if newValueState == vs.valueState {
		return vs
	}
	return &footprintValueState[TReference, TMetadata]{
		valueState: newValueState,
		footprint:  vs.footprint,
		lists:      vs.lists,
	}
}

// upload uploads the results of the key as the wrapped value state
// does. If the key has a footprint and the graphlet of the key is
// written, the initial lookup result of the graphlet holds its
// footprint entry.
func (vs *footprintValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	var newValueState valueState[TReference, TMetadata]
	var err error
	kf := vs.footprint
	hasFootprintEntry := kf.own != nil && kf.impureKeysBelowKnown
	switch innerValueState := vs.valueState.(type) {
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		if hasFootprintEntry {
			newValueState, err = innerValueState.uploadWithFootprintEntry(ctx, rc, ks, mustUploadGraphlet, rc.footprints.newFootprintEntryBuilder(ks, kf, innerValueState.hoistedVariableDependencies))
		} else {
			newValueState, err = innerValueState.upload(ctx, rc, ks, mustUploadGraphlet)
		}
	case *variableDependenciesMarshaledValueState[TReference, TMetadata]:
		if hasFootprintEntry {
			newValueState, err = innerValueState.uploadWithFootprintEntry(ctx, rc, ks, mustUploadGraphlet, rc.footprints.newFootprintEntryBuilder(ks, kf, innerValueState.hoistedVariableDependencies))
		} else {
			newValueState, err = innerValueState.upload(ctx, rc, ks, mustUploadGraphlet)
		}
	default:
		newValueState, err = innerValueState.upload(ctx, rc, ks, mustUploadGraphlet)
	}
	return vs.withValueState(newValueState), err
}

func (vs *footprintValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	newValueState, graphlet, err := vs.valueState.getGraphlet(ctx, rc, ks)
	return vs.withValueState(newValueState), graphlet, err
}

// isSubsetOf returns whether all impure keys of a set are contained in
// another set. As sets of an evaluation share the claims of their
// impure keys, claims are compared by pointer.
func (s *impureKeySet[TReference]) isSubsetOf(other *impureKeySet[TReference]) bool {
	if s == other {
		return true
	}
	claims, otherClaims := s.getClaims(), other.getClaims()
	for i, j := 0, 0; i < len(claims); i++ {
		for j < len(otherClaims) && compareImpureClaims(otherClaims[j], claims[i]) < 0 {
			j++
		}
		if j == len(otherClaims) || otherClaims[j] != claims[i] {
			return false
		}
	}
	return true
}

// getValuesHash computes the hash of the values that keys of
// footprints have in this evaluation, in the order in which they are
// provided. False is returned if the value of any of them is not known,
// as it was not evaluated, failed or has a constant value, in which
// case no footprint entry can be written.
func getValuesHash[TReference any](sets ...*footprintKeySet[TReference]) ([sha256.Size]byte, bool) {
	hasher := sha256.New()
	for _, set := range sets {
		for _, k := range set.keys {
			valueRecordReference := k.valueRecordReference.Load()
			if valueRecordReference == nil {
				return [sha256.Size]byte{}, false
			}
			hasher.Write(valueRecordReference.GetRawReference())
		}
	}
	return [sha256.Size]byte(hasher.Sum(nil)), true
}

// getKeyListReference returns the object holding the list of the keys
// of a set, writing it the first time it is needed.
func (f *enabledFootprints[TReference, TMetadata]) getKeyListReference(ctx context.Context, set *footprintKeySet[TReference]) (model_core.Decodable[TReference], error) {
	if reference := set.listReference.Load(); reference != nil {
		return *reference, nil
	}
	rc := f.rc
	keysBuilder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		rc.keysCreator,
		btree.Summarizer[model_core_pb.AnyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.AnyView]{}),
	)
	defer keysBuilder.Discard()
	for _, k := range set.keys {
		if err := keysBuilder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) keysNode {
			return btree.NewLeaf[model_core_pb.AnyView, wellknown.EmptyView](
				model_core.EmbedTopLevelAny(patcher, rc.objectManager, k.message).Build(),
				struct{}{},
			)
		})); err != nil {
			return model_core.Decodable[TReference]{}, err
		}
	}
	keys, err := keysBuilder.FinalizeList()
	if err != nil {
		return model_core.Decodable[TReference]{}, err
	}
	metadataEntry, err := rc.keysCreator.WriteObject(
		ctx,
		rc.objectManager,
		model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
				SetElements(btree.BuildAll(keys.Message)).
				Build(),
			keys.Patcher,
		),
	)
	if err != nil {
		return model_core.Decodable[TReference]{}, err
	}
	reference := model_core.CopyDecodable(metadataEntry, rc.objectManager.ReferenceObject(metadataEntry.Value))
	set.listReference.Store(&reference)
	return reference, nil
}

// pinnedHoistedDependency is a hoisted dependency of a graphlet whose
// value is determined by the footprint of the graphlet.
type pinnedHoistedDependency[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	ks                   *KeyState[TReference, TMetadata]
	valueRecordReference object.LocalReference
	hitReference         *model_core.Decodable[TReference]
}

// hoistedDependenciesNode is a node of a B-tree of type
// HoistedDependencies that is under construction.
type hoistedDependenciesNode = btree.Node[model_evaluation_cache_pb.LookupResult_HoistedDependencyView, wellknown.EmptyView, struct{}]

func (f *enabledFootprints[TReference, TMetadata]) newFootprintEntryBuilder(ks *KeyState[TReference, TMetadata], kf *keyFootprint[TReference], hoistedDependencies []*KeyState[TReference, TMetadata]) footprintEntryBuilder[TReference, TMetadata] {
	return func(ctx context.Context, hitGraphletLookupResultReference model_core.Decodable[TReference]) (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata], bool, error) {
		return f.buildFootprintEntry(ctx, ks, kf, hoistedDependencies, hitGraphletLookupResultReference)
	}
}

// buildFootprintEntry builds the footprint entry of a key whose graphlet
// has been written, and the FootprintHit object it refers to. False is
// returned if a key of the footprint has no value in this evaluation,
// if the footprint contains the key itself, as is the case for source
// keys, in which case the entry would compare the value of the key with
// itself, or if the claim of an impure key below the key superseded the
// evaluation, as storage keeps another claim.
func (f *enabledFootprints[TReference, TMetadata]) buildFootprintEntry(
	ctx context.Context,
	ks *KeyState[TReference, TMetadata],
	kf *keyFootprint[TReference],
	hoistedDependencies []*KeyState[TReference, TMetadata],
	hitGraphletLookupResultReference model_core.Decodable[TReference],
) (model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata], bool, error) {
	var badEntry model_core.PatchedMessage[*model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder, TMetadata]
	rc := f.rc
	fp := kf.own
	if k, ok := f.sets.lookUpKey(ks.keyReference); ok && fp.determines(k) {
		return badEntry, false, nil
	}

	// Classify the hoisted dependencies of the graphlet. A key whose
	// value the footprint determines is pinned: builds that use the
	// entry take its value from the entry. Other keys are evaluated
	// by these builds.
	var overriddenKeyReferences [][]byte
	var pinnedDependencies []pinnedHoistedDependency[TReference, TMetadata]
	var unpinnedDependencies []*KeyState[TReference, TMetadata]
	sourceValuesHash, okSource := getValuesHash(fp.sourceKeys)
	valueLeafValuesHash, okValueLeaves := getValuesHash(fp.treeValueLeaves, fp.otherValueLeaves)
	if !okSource || !okValueLeaves {
		return badEntry, false, nil
	}
	rc.lock.RLock()
	if rc.superseded {
		for _, claim := range kf.impureKeysBelow.getClaims() {
			if _, ok := rc.supersedingKeys[claim.keyReference]; ok {
				rc.lock.RUnlock()
				return badEntry, false, nil
			}
		}
	}
	for _, ksDep := range hoistedDependencies {
		vsDep := ksDep.valueState
		if vsDep.isOverridden() {
			overriddenKeyReferences = append(overriddenKeyReferences, ksDep.keyReference.GetRawReference())
			continue
		}
		isPinned := false
		if k, ok := f.sets.lookUpKey(ksDep.keyReference); ok && fp.determines(k) {
			isPinned = true
		}
		var hitReference *model_core.Decodable[TReference]
		if vsFootprint, ok := vsDep.(*footprintValueState[TReference, TMetadata]); ok {
			kfDep := vsFootprint.footprint
			if !isPinned && kfDep.own != nil && kfDep.impureKeysBelowKnown && kfDep.own.isWithin(fp) && kfDep.impureKeysBelow.isSubsetOf(kf.impureKeysBelow) {
				isPinned = true
			}
			hitReference = kfDep.hitReference.Load()
		}
		if isPinned {
			pinnedDependencies = append(pinnedDependencies, pinnedHoistedDependency[TReference, TMetadata]{
				ks:                   ksDep,
				valueRecordReference: vsDep.getDependenciesHashRecordReference(),
				hitReference:         hitReference,
			})
		} else {
			unpinnedDependencies = append(unpinnedDependencies, ksDep)
		}
	}
	rc.lock.RUnlock()

	// Lists of keys of footprints are shared between entries.
	var listReferences [3]model_core.Decodable[TReference]
	for i, set := range []*footprintKeySet[TReference]{fp.sourceKeys, fp.treeValueLeaves, fp.otherValueLeaves} {
		if len(set.keys) > 0 {
			var err error
			listReferences[i], err = f.getKeyListReference(ctx, set)
			if err != nil {
				return badEntry, false, err
			}
		}
	}

	// Write the FootprintHit object.
	pinnedDependenciesBuilder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		rc.hoistedDependenciesCreator,
		btree.Summarizer[model_evaluation_cache_pb.LookupResult_HoistedDependencyView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_evaluation_cache_pb.LookupResult_HoistedDependencyView]{}),
	)
	defer pinnedDependenciesBuilder.Discard()
	for _, dependency := range pinnedDependencies {
		key, err := dependency.ks.keyMessageFetcher.getAny(ctx, rc)
		if err != nil {
			return badEntry, false, err
		}
		if err := pinnedDependenciesBuilder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) hoistedDependenciesNode {
			hoistedDependency := (&model_evaluation_cache_pb.LookupResult_HoistedDependencyBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(patcher, rc.objectManager, key).Build()).
				SetValueRecordReference(dependency.valueRecordReference.GetRawReference())
			if hitReference := dependency.hitReference; hitReference != nil {
				hoistedDependency.SetHitReference(patcher.AddDecodableReference(model_core.CopyDecodable(*hitReference, model_core.CaptureExistingObject(rc.objectManager, hitReference.Value))).Build())
			}
			return btree.NewLeaf[model_evaluation_cache_pb.LookupResult_HoistedDependencyView, wellknown.EmptyView](hoistedDependency.Build(), struct{}{})
		})); err != nil {
			return badEntry, false, err
		}
	}
	pinnedDependencyNodes, err := pinnedDependenciesBuilder.FinalizeList()
	if err != nil {
		return badEntry, false, err
	}
	unpinnedKeyNodes, err := rc.getKeysForSortedList(ctx, unpinnedDependencies)
	if err != nil {
		pinnedDependencyNodes.Discard()
		return badEntry, false, err
	}
	impureEvaluations, err := rc.buildImpureEvaluations(ctx, kf.impureKeysBelow)
	if err != nil {
		pinnedDependencyNodes.Discard()
		unpinnedKeyNodes.Discard()
		return badEntry, false, err
	}
	footprintHit := model_core.NewSimplePatchedMessage[TMetadata](&model_evaluation_cache_pb.LookupResult_FootprintHitBuilder{})
	footprintHit.Message.
		SetGraphletLookupResultReference(footprintHit.Patcher.AddDecodableReference(model_core.CopyDecodable(hitGraphletLookupResultReference, model_core.CaptureExistingObject(rc.objectManager, hitGraphletLookupResultReference.Value))).Build()).
		SetImpureEvaluations(impureEvaluations.Merge(footprintHit.Patcher)).
		SetOverriddenKeyReferences(protorecord.BuildRepeatedBytes(overriddenKeyReferences...))
	footprintHit, err = spill.Build(
		ctx,
		rc.spillOptions,
		rc.footprintHitCreator,
		footprintHit,
		spill.NewListField(
			(*model_evaluation_cache_pb.LookupResult_FootprintHitBuilder).SetHoistedDependencies,
			model_core.NewPatchedMessage(btree.BuildAll(pinnedDependencyNodes.Message), pinnedDependencyNodes.Patcher),
		),
		spill.NewListField(
			(*model_evaluation_cache_pb.LookupResult_FootprintHitBuilder).SetUnpinnedHoistedKeys,
			model_core.NewPatchedMessage(btree.BuildAll(unpinnedKeyNodes.Message), unpinnedKeyNodes.Patcher),
		),
	)
	if err != nil {
		return badEntry, false, err
	}
	footprintHitMetadataEntry, err := rc.footprintHitCreator.WriteObject(ctx, rc.objectManager, model_core.BuildPatched(footprintHit))
	if err != nil {
		return badEntry, false, err
	}
	hitReference := model_core.CopyDecodable(footprintHitMetadataEntry, rc.objectManager.ReferenceObject(footprintHitMetadataEntry.Value))
	kf.hitReference.Store(&hitReference)

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder {
		addReference := func(reference model_core.Decodable[TReference]) protorecord.Built[model_core_pb.DecodableReferenceView] {
			return patcher.AddDecodableReference(model_core.CopyDecodable(reference, model_core.CaptureExistingObject(rc.objectManager, reference.Value))).Build()
		}
		footprintEntry := (&model_evaluation_cache_pb.LookupResult_FootprintEntryBuilder{}).
			SetSourceValuesHash(sourceValuesHash[:]).
			SetValueLeafValuesHash(valueLeafValuesHash[:]).
			SetHitReference(addReference(hitReference))
		if len(fp.sourceKeys.keys) > 0 {
			footprintEntry.SetSourceKeysReference(addReference(listReferences[0]))
		}
		if len(fp.treeValueLeaves.keys) > 0 {
			footprintEntry.SetTreeValueLeafKeysReference(addReference(listReferences[1]))
		}
		if len(fp.otherValueLeaves.keys) > 0 {
			footprintEntry.SetOtherValueLeafKeysReference(addReference(listReferences[2]))
		}
		return footprintEntry
	}), true, nil
}

// footprintList is a list of keys of footprint entries that has been
// read during this evaluation.
type footprintList[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keys []*footprintKey[TReference]

	// Until all keys have been evaluated, their key states. Once
	// they have: whether all of them have variable values, the
	// references of their DependenciesHashRecord messages, and the
	// hash of these references.
	lock             sync.Mutex
	keyStates        []*KeyState[TReference, TMetadata]
	evaluated        bool
	usable           bool
	recordReferences []object.LocalReference
	valuesHash       [sha256.Size]byte
}

// contains returns whether a key is part of the list.
func (l *footprintList[TReference, TMetadata]) contains(reference object.LocalReference) bool {
	_, ok := slices.BinarySearchFunc(l.keys, reference.GetRawReference(), func(k *footprintKey[TReference], rawReference []byte) int {
		return bytes.Compare(k.reference.GetRawReference(), rawReference)
	})
	return ok
}

// getSet returns the set of keys of a list. The set of a list that is
// absent is empty.
func (l *footprintList[TReference, TMetadata]) getSet(f *enabledFootprints[TReference, TMetadata]) *footprintKeySet[TReference] {
	if l == nil {
		return f.sets.emptySet
	}
	// Lists of keys are sorted by key reference, and contain no
	// duplicates, as forEachCachedKey() checks.
	return f.sets.internSet(l.keys)
}

// getList returns a list of keys of footprint entries, reading it and
// requesting its keys if no key that compares its footprint, or that
// was obtained by it, refers to it. If another key is reading the list,
// it waits for it. If sourceKeys is set, the keys are source keys of
// footprints: those that are narrowed from other keys are computed
// without a lookup. False is returned if the list is malformed.
func (f *enabledFootprints[TReference, TMetadata]) getList(ctx context.Context, requester *KeyState[TReference, TMetadata], reference model_core.Decodable[TReference], sourceKeys bool) (*footprintList[TReference, TMetadata], bool, error) {
	listReference := reference.Value.GetLocalReference()
	f.listsLock.Lock()
	for {
		if l := f.lists.get(listReference); l != nil {
			f.listsLock.Unlock()
			return l, true, nil
		}
		beingRead, ok := f.listsBeingRead[listReference]
		if !ok {
			break
		}
		// Another key is reading the list. Wait for it, so
		// that the list is read once.
		f.listsLock.Unlock()
		select {
		case <-beingRead:
		case <-ctx.Done():
			return nil, false, util.StatusFromContext(ctx)
		}
		f.listsLock.Lock()
	}
	beingRead := make(chan struct{})
	f.listsBeingRead[listReference] = beingRead
	f.listsLock.Unlock()
	l, ok, err := f.readList(ctx, requester, reference, sourceKeys)
	f.listsLock.Lock()
	defer f.listsLock.Unlock()
	delete(f.listsBeingRead, listReference)
	close(beingRead)
	if !ok || err != nil {
		return nil, ok, err
	}
	if f.lists.store(listReference, l) {
		// Remove the hashes of pairs of which a list has been
		// garbage collected. The reference of a list that an
		// entry doesn't have is zero.
		isCollected := func(listReference object.LocalReference) bool {
			return listReference != (object.LocalReference{}) && f.lists.get(listReference) == nil
		}
		for listReferences := range f.valueLeafValueHashes {
			if isCollected(listReferences[0]) || isCollected(listReferences[1]) {
				delete(f.valueLeafValueHashes, listReferences)
			}
		}
	}
	return l, true, nil
}

// readList reads a list of keys of footprint entries, and requests its
// keys. False is returned if the list is malformed.
func (f *enabledFootprints[TReference, TMetadata]) readList(ctx context.Context, requester *KeyState[TReference, TMetadata], reference model_core.Decodable[TReference], sourceKeys bool) (*footprintList[TReference, TMetadata], bool, error) {
	rc := f.rc
	list, err := rc.keysReader.ReadObject(ctx, reference)
	if err != nil {
		return nil, false, err
	}
	type listedKey struct {
		reference object.LocalReference
		message   model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	}
	var listedKeys []listedKey
	ok, err := rc.forEachCachedKey(ctx, model_core.Nested(list, list.Message.GetElements()), func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) {
		listedKeys = append(listedKeys, listedKey{reference: keyReference, message: key})
	})
	if !ok || err != nil {
		return nil, false, err
	}

	l := &footprintList[TReference, TMetadata]{
		keys:      make([]*footprintKey[TReference], 0, len(listedKeys)),
		keyStates: make([]*KeyState[TReference, TMetadata], 0, len(listedKeys)),
	}
	requestModes := make([]keyRequestMode, 0, len(listedKeys))
	for _, listedKey := range listedKeys {
		isTree := rc.base.GetKeyProperties(listedKey.message).IsTree
		l.keys = append(l.keys, f.sets.getKey(listedKey.reference, listedKey.message, isTree))
		requestMode := keyRequestModeDefault
		if sourceKeys && isTree {
			if _, ok := rc.base.NarrowedFrom(listedKey.message); ok {
				requestMode = keyRequestModeNarrowed
			}
		}
		requestModes = append(requestModes, requestMode)
	}
	rc.lock.Lock()
	for i, listedKey := range listedKeys {
		l.keyStates = append(l.keyStates, rc.getOrCreateKeyStateLocked(
			listedKey.reference,
			listedKey.message,
			&staticMessageFetcher[TReference, TMetadata]{message: listedKey.message},
			requester,
			requestModes[i],
		))
	}
	rc.lock.Unlock()
	return l, true, nil
}

// getRecordReferences returns the references of the
// DependenciesHashRecord messages of the keys of a list and their hash,
// once all of them have been evaluated. If some of them have not been
// evaluated, these are returned instead. False is returned if any of
// them failed, is tainted or has a constant value.
func (l *footprintList[TReference, TMetadata]) getRecordReferences(rc *RecursiveComputer[TReference, TMetadata]) ([]object.LocalReference, [sha256.Size]byte, []*KeyState[TReference, TMetadata], bool) {
	l.lock.Lock()
	defer l.lock.Unlock()
	if !l.evaluated {
		var unevaluatedKeys []*KeyState[TReference, TMetadata]
		recordReferences := make([]object.LocalReference, 0, len(l.keyStates))
		usable := true
		rc.lock.RLock()
		for _, ks := range l.keyStates {
			if vs := ks.valueState; !vs.isEvaluated() {
				unevaluatedKeys = append(unevaluatedKeys, ks)
			} else if vs.getError() != nil || !vs.isVariableDependency() || isTainted(vs) {
				usable = false
			} else {
				recordReferences = append(recordReferences, vs.getDependenciesHashRecordReference())
			}
		}
		rc.lock.RUnlock()
		if usable && len(unevaluatedKeys) > 0 {
			return nil, [sha256.Size]byte{}, unevaluatedKeys, true
		}
		// The key states are no longer needed, and are not kept
		// in memory by the list.
		l.evaluated, l.usable, l.keyStates = true, usable, nil
		if usable {
			l.recordReferences, l.valuesHash = recordReferences, hashRecordReferences(recordReferences)
			for i, k := range l.keys {
				k.valueRecordReference.Store(&recordReferences[i])
			}
		}
	}
	return l.recordReferences, l.valuesHash, nil, l.usable
}

// footprintEntry is a footprint entry that is stored in the initial
// lookup result of the graphlet of a key.
type footprintEntry[TReference any] struct {
	sourceKeys, treeValueLeaves, otherValueLeaves *model_core.Decodable[TReference]
	sourceValuesHash, valueLeafValuesHash         []byte
	hitReference                                  model_core.Decodable[TReference]
}

// parseFootprintEntry parses a footprint entry. False is returned if it
// is malformed.
func parseFootprintEntry[TReference any](entry model_core.Message[model_evaluation_cache_pb.LookupResult_FootprintEntryView, TReference]) (*footprintEntry[TReference], bool) {
	parseOptional := func(reference model_core_pb.DecodableReferenceView) (*model_core.Decodable[TReference], bool) {
		if !reference.IsSet() {
			return nil, true
		}
		parsed, err := model_core.FlattenDecodableReference(model_core.Nested(entry, reference))
		return &parsed, err == nil
	}
	var e footprintEntry[TReference]
	var ok1, ok2, ok3 bool
	e.sourceKeys, ok1 = parseOptional(entry.Message.GetSourceKeysReference())
	e.treeValueLeaves, ok2 = parseOptional(entry.Message.GetTreeValueLeafKeysReference())
	e.otherValueLeaves, ok3 = parseOptional(entry.Message.GetOtherValueLeafKeysReference())
	e.sourceValuesHash = entry.Message.GetSourceValuesHash()
	e.valueLeafValuesHash = entry.Message.GetValueLeafValuesHash()
	hitReference, err := model_core.FlattenDecodableReference(model_core.Nested(entry, entry.Message.GetHitReference()))
	if !ok1 || !ok2 || !ok3 || err != nil {
		return nil, false
	}
	e.hitReference = hitReference
	return &e, true
}

func (f *enabledFootprints[TReference, TMetadata]) startLookup(ctx context.Context, ks *KeyState[TReference, TMetadata], initial model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata], bool) {
	// The keys of the result are looked up as they would be without
	// footprints, so that builds without changes perform the same
	// lookups.
	if ks.requestMode == keyRequestModeResult {
		return nil, nil, false
	}
	entryMessage := initial.Message.GetFootprintEntry()
	if !entryMessage.IsSet() {
		return nil, nil, false
	}
	entry, ok := parseFootprintEntry(model_core.Nested(initial, entryMessage))
	if !ok {
		return nil, nil, false
	}
	newValueState, missingDependencies := (&footprintLookingUpValueState[TReference, TMetadata]{
		footprints: f,
		initial:    initial,
		entry:      entry,
	}).evaluate(ctx, f.rc, ks)
	return newValueState, missingDependencies, true
}

// footprintLookupStage is the stage of a lookup of the graphlet of a key
// by its footprint entry.
type footprintLookupStage uint8

const (
	// The values of the source keys of the footprint are compared.
	footprintLookupStageSourceKeys footprintLookupStage = iota
	// The values of the value leaves of the footprint are compared.
	footprintLookupStageValueLeaves
	// The graphlet is obtained, once the hoisted dependencies of
	// the graphlet whose values the footprint does not determine
	// have been evaluated, and the claims listed by the graphlet and
	// its footprint hit are accepted.
	footprintLookupStageHit
)

// footprintHit is a FootprintHit object that has been read.
type footprintHit[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	reference model_core.Decodable[TReference]
	message   model_core.Message[model_evaluation_cache_pb.LookupResult_FootprintHitView, TReference]
	// The hoisted dependencies of the graphlet, sorted by key
	// reference, and the values of the ones that the footprint
	// determines.
	hoistedDependencies   []*KeyState[TReference, TMetadata]
	valueRecordReferences map[*KeyState[TReference, TMetadata]]object.LocalReference
}

// footprintLookingUpValueState is the value state of a key whose
// graphlet is obtained by its footprint entry. The values of the source
// keys of the footprint are compared first, as these are computed from
// the source trees without lookups. If these are the same, the values
// of the value leaves are compared. If those are the same as well, the
// graphlet of the entry is used. If anything differs, the key is looked
// up as it would be without footprints, starting with the initial
// lookup result that has already been obtained.
type footprintLookingUpValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	footprints *enabledFootprints[TReference, TMetadata]
	// The initial lookup result holding the entry. It is not set for
	// keys that are hoisted dependencies of graphlets that were
	// obtained by their footprints, whose values the footprints
	// determine. These directly use the FootprintHit object.
	initial      model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, TReference]
	entry        *footprintEntry[TReference]
	hitReference model_core.Decodable[TReference]

	stage footprintLookupStage
	// The keys on which the previous attempt waited.
	dependencies []*KeyState[TReference, TMetadata]
	// The lists of keys of the entry that have been read, of which
	// the footprint of the key consists if it obtains its graphlet
	// by the entry.
	lists footprintEntryLists[TReference, TMetadata]
	hit   *footprintHit[TReference, TMetadata]
}

// footprintEntryLists are the lists of keys of a footprint entry. Lists
// that the entry doesn't have are nil.
type footprintEntryLists[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	sourceKeys, treeValueLeaves, otherValueLeaves *footprintList[TReference, TMetadata]
}

func (vs *footprintLookingUpValueState[TReference, TMetadata]) getAttemptDependencies() []*KeyState[TReference, TMetadata] {
	return vs.dependencies
}

func (footprintLookingUpValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (footprintLookingUpValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (footprintLookingUpValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		err: err,
	}
}

func (vs *footprintLookingUpValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (footprintLookingUpValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// miss continues the lookup of the key as it would be performed
// without footprints.
//
// TODO: If that obtains the graphlet of the key by the values of its
// hoisted dependencies, its entry keeps the footprint that differs, and
// subsequent builds take that path as well until the key is computed
// again. Refresh such an entry, at one root tag per key.
func (vs *footprintLookingUpValueState[TReference, TMetadata]) miss(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	if vs.initial.Message.IsSet() {
		return rc.continueCacheLookup(ctx, ks, cacheLookupGranularityGraphlet, vs.initial)
	}
	return rc.startCacheLookup(ctx, ks, cacheLookupGranularityGraphlet)
}

// wait returns the value state of an attempt that waits for keys to be
// evaluated.
func (vs *footprintLookingUpValueState[TReference, TMetadata]) wait(stage footprintLookupStage, dependencies []*KeyState[TReference, TMetadata], lists footprintEntryLists[TReference, TMetadata], hit *footprintHit[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	newValueState := *vs
	newValueState.stage, newValueState.dependencies, newValueState.lists, newValueState.hit = stage, dependencies, lists, hit
	return &newValueState, dependencies
}

func (vs *footprintLookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	f := vs.footprints
	fail := func(err error) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
		return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
	}
	if vs.stage == footprintLookupStageSourceKeys {
		// Compare the values of the source keys. Those that are
		// narrowed from other keys are computed without a lookup.
		valuesHash := hashRecordReferences(nil)
		var sourceKeys *footprintList[TReference, TMetadata]
		if vs.entry.sourceKeys != nil {
			var ok bool
			var err error
			sourceKeys, ok, err = f.getList(ctx, ks, *vs.entry.sourceKeys, true)
			if err != nil {
				return fail(err)
			}
			if !ok || sourceKeys.contains(ks.keyReference) {
				return vs.miss(ctx, rc, ks)
			}
			var unevaluatedKeys []*KeyState[TReference, TMetadata]
			_, valuesHash, unevaluatedKeys, ok = sourceKeys.getRecordReferences(rc)
			if !ok {
				return vs.miss(ctx, rc, ks)
			}
			if len(unevaluatedKeys) > 0 {
				return vs.wait(footprintLookupStageSourceKeys, unevaluatedKeys, footprintEntryLists[TReference, TMetadata]{sourceKeys: sourceKeys}, nil)
			}
		}
		if !bytes.Equal(valuesHash[:], vs.entry.sourceValuesHash) {
			return vs.miss(ctx, rc, ks)
		}
		vs = &footprintLookingUpValueState[TReference, TMetadata]{
			footprints: f,
			initial:    vs.initial,
			entry:      vs.entry,
			stage:      footprintLookupStageValueLeaves,
			lists:      footprintEntryLists[TReference, TMetadata]{sourceKeys: sourceKeys},
		}
	}

	if vs.stage == footprintLookupStageValueLeaves {
		// Compare the values of the value leaves.
		lists := vs.lists
		var recordReferences [2][]object.LocalReference
		var listReferences [2]object.LocalReference
		var unevaluatedKeys []*KeyState[TReference, TMetadata]
		for i, reference := range []*model_core.Decodable[TReference]{vs.entry.treeValueLeaves, vs.entry.otherValueLeaves} {
			if reference == nil {
				continue
			}
			l, ok, err := f.getList(ctx, ks, *reference, false)
			if err != nil {
				return fail(err)
			}
			if !ok || l.contains(ks.keyReference) {
				return vs.miss(ctx, rc, ks)
			}
			if i == 0 {
				lists.treeValueLeaves = l
			} else {
				lists.otherValueLeaves = l
			}
			var unevaluatedListKeys []*KeyState[TReference, TMetadata]
			recordReferences[i], _, unevaluatedListKeys, ok = l.getRecordReferences(rc)
			if !ok {
				return vs.miss(ctx, rc, ks)
			}
			unevaluatedKeys = append(unevaluatedKeys, unevaluatedListKeys...)
			listReferences[i] = reference.Value.GetLocalReference()
		}
		if len(unevaluatedKeys) > 0 {
			return vs.wait(footprintLookupStageValueLeaves, unevaluatedKeys, lists, nil)
		}
		f.listsLock.Lock()
		valuesHash, ok := f.valueLeafValueHashes[listReferences]
		f.listsLock.Unlock()
		if !ok {
			valuesHash = hashRecordReferences(append(slices.Clone(recordReferences[0]), recordReferences[1]...))
			f.listsLock.Lock()
			f.valueLeafValueHashes[listReferences] = valuesHash
			f.listsLock.Unlock()
		}
		if !bytes.Equal(valuesHash[:], vs.entry.valueLeafValuesHash) {
			return vs.miss(ctx, rc, ks)
		}
		vs = &footprintLookingUpValueState[TReference, TMetadata]{
			footprints:   f,
			initial:      vs.initial,
			entry:        vs.entry,
			hitReference: vs.entry.hitReference,
			stage:        footprintLookupStageHit,
			lists:        lists,
		}
	}

	hit := vs.hit
	if hit == nil {
		var ok bool
		var err error
		hit, ok, err = f.readFootprintHit(ctx, ks, vs.hitReference)
		if err != nil {
			return fail(err)
		}
		if !ok {
			return vs.miss(ctx, rc, ks)
		}
	}

	// The hoisted dependencies whose values the footprint does not
	// determine need to have been evaluated, as keys depending on
	// this key are looked up by their values. The values of the
	// other ones need to match the ones in the footprint hit.
	var unevaluatedKeys []*KeyState[TReference, TMetadata]
	rc.lock.RLock()
	usable := true
	for _, ksDep := range hit.hoistedDependencies {
		vsDep := ksDep.valueState
		if !vsDep.isEvaluated() {
			unevaluatedKeys = append(unevaluatedKeys, ksDep)
		} else if vsDep.getError() != nil || !vsDep.isVariableDependency() || isTainted(vsDep) {
			usable = false
		} else if valueRecordReference, ok := hit.valueRecordReferences[ksDep]; ok && valueRecordReference != vsDep.getDependenciesHashRecordReference() {
			usable = false
		}
	}
	rc.lock.RUnlock()
	if !usable {
		return vs.miss(ctx, rc, ks)
	}
	if len(unevaluatedKeys) > 0 {
		return vs.wait(footprintLookupStageHit, unevaluatedKeys, vs.lists, hit)
	}

	var lists *footprintEntryLists[TReference, TMetadata]
	if vs.entry != nil {
		lists = &vs.lists
	}
	newValueState, ok, err := f.useFootprintHit(ctx, ks, lists, hit)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return vs.miss(ctx, rc, ks)
	}
	return newValueState, nil
}

// hashRecordReferences computes the hash of the values of keys of a
// footprint, given the references of their DependenciesHashRecord
// messages.
func hashRecordReferences(recordReferences []object.LocalReference) [sha256.Size]byte {
	hasher := sha256.New()
	for _, recordReference := range recordReferences {
		hasher.Write(recordReference.GetRawReference())
	}
	return [sha256.Size]byte(hasher.Sum(nil))
}

// readFootprintHit reads a FootprintHit object, and requests the hoisted
// dependencies of the graphlet that are not overridden. Those whose
// values the footprint determines obtain their graphlets through their
// own FootprintHit objects, if they have one. False is returned if the
// object is malformed, or if the keys that are overridden in this
// evaluation differ from the ones in the object.
func (f *enabledFootprints[TReference, TMetadata]) readFootprintHit(ctx context.Context, ks *KeyState[TReference, TMetadata], hitReference model_core.Decodable[TReference]) (*footprintHit[TReference, TMetadata], bool, error) {
	rc := f.rc
	message, err := rc.footprintHitReader.ReadObject(ctx, hitReference)
	if err != nil {
		return nil, false, err
	}

	type pinnedKey struct {
		reference            object.LocalReference
		message              model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
		valueRecordReference object.LocalReference
		hitReference         *model_core.Decodable[TReference]
	}
	var pinnedKeys []pinnedKey
	pinnedDependencies, err := spill.GetList(ctx, rc.footprintHitReader, message, model_evaluation_cache_pb.LookupResult_FootprintHitView.GetHoistedDependencies)
	if err != nil {
		return nil, false, err
	}
	var errIter error
	for pinnedDependency := range btree.AllLeaves(ctx, rc.hoistedDependenciesReader, pinnedDependencies, &errIter) {
		key, err := model_core.FlattenAny(model_core.Nested(pinnedDependency, pinnedDependency.Message.GetKey()))
		if err != nil {
			return nil, false, nil
		}
		keyReference, err := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
		if err != nil {
			return nil, false, nil
		}
		valueRecordReference, err := rc.referenceFormat.NewLocalReference(pinnedDependency.Message.GetValueRecordReference())
		if err != nil {
			return nil, false, nil
		}
		k := pinnedKey{
			reference:            keyReference,
			message:              key,
			valueRecordReference: valueRecordReference,
		}
		if hitReferenceMessage := pinnedDependency.Message.GetHitReference(); hitReferenceMessage.IsSet() {
			pinnedHitReference, err := model_core.FlattenDecodableReference(model_core.Nested(pinnedDependency, hitReferenceMessage))
			if err != nil {
				return nil, false, nil
			}
			k.hitReference = &pinnedHitReference
		}
		pinnedKeys = append(pinnedKeys, k)
	}
	if errIter != nil {
		return nil, false, errIter
	}

	type unpinnedKey struct {
		reference object.LocalReference
		message   model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	}
	var unpinnedKeys []unpinnedKey
	unpinnedKeyList, err := spill.GetList(ctx, rc.footprintHitReader, message, model_evaluation_cache_pb.LookupResult_FootprintHitView.GetUnpinnedHoistedKeys)
	if err != nil {
		return nil, false, err
	}
	if unpinnedKeyList.Message.Len() > 0 {
		ok, err := rc.forEachCachedKey(ctx, unpinnedKeyList, func(keyReference object.LocalReference, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) {
			unpinnedKeys = append(unpinnedKeys, unpinnedKey{reference: keyReference, message: key})
		})
		if err != nil || !ok {
			return nil, false, err
		}
	}

	hit := &footprintHit[TReference, TMetadata]{
		reference:             hitReference,
		message:               message,
		valueRecordReferences: make(map[*KeyState[TReference, TMetadata]]object.LocalReference, len(pinnedKeys)),
	}
	rc.lock.Lock()
	defer rc.lock.Unlock()
	// The graphlet hoists every key that is overridden that it
	// depends on, so that its tag depends on their values. The keys
	// need to be overridden in this evaluation as well. Keys that
	// are overridden have no message until they are first requested
	// as dependencies, which is needed to write lookup results of
	// keys depending on them.
	for keyReferenceBytes := range message.Message.GetOverriddenKeyReferences().Values() {
		keyReference, err := rc.referenceFormat.NewLocalReference(keyReferenceBytes)
		if err != nil {
			return nil, false, nil
		}
		ksOverridden, ok := rc.residentKeys.lookupLocked(keyReference)
		if !ok || !ksOverridden.valueState.isOverridden() || ksOverridden.keyMessageFetcher == nil {
			return nil, false, nil
		}
		hit.hoistedDependencies = append(hit.hoistedDependencies, ksOverridden)
	}
	isOverriddenLocked := func(keyReference object.LocalReference) bool {
		ksDep, ok := rc.residentKeys.lookupLocked(keyReference)
		return ok && ksDep.valueState.isOverridden()
	}
	for _, k := range pinnedKeys {
		if isOverriddenLocked(k.reference) {
			return nil, false, nil
		}
	}
	for _, k := range unpinnedKeys {
		if isOverriddenLocked(k.reference) {
			return nil, false, nil
		}
	}
	// TODO: Every pinned dependency gets a key state, and the hit is
	// only taken once all of them are evaluated, which walks the
	// pinned dependencies below the hit through their own
	// FootprintHit objects. Describe pinned dependencies by their
	// values from the FootprintHit instead, which would then need to
	// record their heights, and only create key states for the ones
	// that a graphlet nests or an upload needs.
	for _, k := range pinnedKeys {
		keyMessageFetcher := &staticMessageFetcher[TReference, TMetadata]{message: k.message}
		var ksDep *KeyState[TReference, TMetadata]
		if k.hitReference == nil {
			ksDep = rc.getOrCreateKeyStateLocked(k.reference, k.message, keyMessageFetcher, ks, keyRequestModeDefault)
		} else {
			ksDep = rc.getOrCreateKeyStateWithValueStateLocked(k.reference, k.message, keyMessageFetcher, ks, keyRequestModeDefault, &footprintPinnedValueState[TReference, TMetadata]{
				footprints:   f,
				hitReference: *k.hitReference,
			})
		}
		hit.hoistedDependencies = append(hit.hoistedDependencies, ksDep)
		hit.valueRecordReferences[ksDep] = k.valueRecordReference
	}
	for _, k := range unpinnedKeys {
		hit.hoistedDependencies = append(hit.hoistedDependencies, rc.getOrCreateKeyStateLocked(k.reference, k.message, &staticMessageFetcher[TReference, TMetadata]{message: k.message}, ks, keyRequestModeDefault))
	}
	slices.SortFunc(hit.hoistedDependencies, func(a, b *KeyState[TReference, TMetadata]) int {
		return bytes.Compare(a.keyReference.GetRawReference(), b.keyReference.GetRawReference())
	})
	return hit, true, nil
}

// useFootprintHit returns the value state of a key whose graphlet is
// obtained by its footprint. The claims listed by the graphlet and by
// the footprint hit are compared against the claims to which the
// evaluation is bound, in the same way as for graphlets that are
// obtained by the values of their hoisted dependencies. The footprint of
// the key consists of the lists of its entry. Keys that are hoisted
// dependencies of graphlets obtained by their footprints have no entry,
// and are value leaves. False is returned if the claims differ, or if
// the graphlet is malformed.
func (f *enabledFootprints[TReference, TMetadata]) useFootprintHit(ctx context.Context, ks *KeyState[TReference, TMetadata], lists *footprintEntryLists[TReference, TMetadata], hit *footprintHit[TReference, TMetadata]) (valueState[TReference, TMetadata], bool, error) {
	rc := f.rc
	graphletLookupResultReference, err := model_core.FlattenDecodableReference(model_core.Nested(hit.message, hit.message.Message.GetGraphletLookupResultReference()))
	if err != nil {
		return nil, false, nil
	}
	lookupResult, err := rc.lookupResultReader.ReadObject(ctx, graphletLookupResultReference)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	hitGraphlet := model_core.Nested(lookupResult, lookupResult.Message.GetHitGraphlet())
	if !hitGraphlet.Message.IsSet() {
		return nil, false, nil
	}
	evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(hitGraphlet, hitGraphlet.Message.GetGraphlet()))
	if err != nil {
		return nil, false, err
	}
	value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
	if err != nil {
		return nil, false, nil
	}
	identifiedKeys, ok, err := rc.getIdentifiedKeys(ctx, ks, evaluation)
	if err != nil || !ok {
		return nil, false, err
	}
	rootIdentity := claimIdentity[TReference]{kind: IdentityIsIdentifyingValue, value: value}
	impureKeys, ok, err := rc.bindListedClaims(ctx, model_core.Nested(hitGraphlet, hitGraphlet.Message.GetImpureEvaluations()), identifiedKeys, rootIdentity)
	if err != nil || !ok {
		return nil, false, err
	}
	impureKeysBelow, ok, err := rc.bindListedClaims(ctx, model_core.Nested(hit.message, hit.message.Message.GetImpureEvaluations()), identifiedKeys, rootIdentity)
	if err != nil || !ok {
		return nil, false, err
	}

	// Keys that are hoisted dependencies of graphlets obtained by
	// their footprints were not compared, so keys depending on them
	// compare their values.
	key, err := ks.keyMessageFetcher.getAny(ctx, rc)
	if err != nil {
		return nil, false, err
	}
	properties := rc.base.GetKeyProperties(key)
	isTree := properties.IsTree
	kf := &keyFootprint[TReference]{
		impureKeysBelow:      impureKeysBelow,
		impureKeysBelowKnown: true,
	}
	kf.hitReference.Store(&hit.reference)
	if lists == nil {
		kf.isValueLeaf = true
	} else {
		kf.own = &footprint[TReference]{
			sourceKeys:       lists.sourceKeys.getSet(f),
			treeValueLeaves:  lists.treeValueLeaves.getSet(f),
			otherValueLeaves: lists.otherValueLeaves.getSet(f),
		}
		_, isNarrowed := rc.base.NarrowedFrom(key)
		kf.isValueLeaf = (isTree && !isNarrowed && !kf.own.isSourceKeyFootprint(ks.keyReference)) || (properties.IsFootprintLeaf && len(kf.own.sourceKeys.keys) > 0)
		if !kf.isValueLeaf {
			kf.inherited = kf.own
		}
	}
	if kf.isValueLeaf {
		kf.inherited = f.sets.getValueLeafFootprint(f.sets.getKey(ks.keyReference, key, isTree))
	}
	dependenciesHashRecordReference, err := rc.computeDependenciesHashRecordReference(ks.keyReference, value)
	if err != nil {
		// The value is too large to be stored in an object. Look
		// up the key as it would be without footprints.
		return nil, false, nil
	}
	f.sets.recordValue(ks.keyReference, dependenciesHashRecordReference)
	return &footprintValueState[TReference, TMetadata]{
		valueState: &variableDependenciesUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState: variableDependencyValueState[TReference, TMetadata]{
				dependenciesHashRecordReference: dependenciesHashRecordReference,
				graphletHeight:                  hitGraphlet.Message.GetHeight(),
				impureKeys:                      impureKeys,
			},
			hitGraphletLookupResultReference: graphletLookupResultReference,
			hoistedVariableDependencies:      hit.hoistedDependencies,
		},
		footprint: kf,
		lists:     lists,
	}, true, nil
}

// footprintPinnedValueState is the initial value state of a key that is
// a hoisted dependency of a graphlet that was obtained by its
// footprint, if the footprint determines its value. Its graphlet is
// obtained through its own FootprintHit object, without comparing its
// footprint. If that fails, it is looked up as any other key.
type footprintPinnedValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	footprints   *enabledFootprints[TReference, TMetadata]
	hitReference model_core.Decodable[TReference]
}

func (vs *footprintPinnedValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	return (&footprintLookingUpValueState[TReference, TMetadata]{
		footprints:   vs.footprints,
		hitReference: vs.hitReference,
		stage:        footprintLookupStageHit,
	}).evaluate(ctx, rc, ks)
}

func (footprintPinnedValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (footprintPinnedValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (footprintPinnedValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	panic("key has never been attempted to be evaluated, meaning that it cannot have any dependencies")
}

func (vs *footprintPinnedValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, newEmptyEvaluationGraphlet[TReference](), nil
}

func (footprintPinnedValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}
