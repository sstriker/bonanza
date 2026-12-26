package evaluation

import (
	"context"
	"crypto/sha256"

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

// The limits on footprints that builders apply.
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
	// value leaves. Keys having more have no footprint entry. In
	// bb-storage, keys have at most 973.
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
}

func newEnabledFootprints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](rc *RecursiveComputer[TReference, TMetadata], limits FootprintLimits) *enabledFootprints[TReference, TMetadata] {
	return &enabledFootprints[TReference, TMetadata]{
		rc:                rc,
		sets:              newFootprintSets[TReference](rc.referenceFormat, int(limits.MaximumSourceKeys), int(limits.MaximumValueLeaves), rc.base.NarrowedFrom),
		maximumImpureKeys: int(limits.MaximumImpureKeys),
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
	// value the footprint determines is pinned: a build that uses
	// the entry can take its value from the entry, and has to
	// evaluate the other ones.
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
