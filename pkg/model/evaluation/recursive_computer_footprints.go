package evaluation

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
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
	// value leaves. The impure keys below keys having more are not
	// tracked.
	MaximumImpureKeys uint32
}

// The limits on footprints that builders apply.
const (
	// The maximum number of source keys of a footprint. Actions
	// request a number of source keys, which builders cap at this,
	// so that clients can't let builders compute arbitrarily large
	// footprints. It leaves room for larger numbers than clients
	// are expected to request.
	MaximumFootprintSourceKeys = 512
	// The maximum number of value leaves of a footprint. Keys that
	// read more have no footprint. In simulated build graphs of up
	// to 4M keys, keys have at most 643 value leaves.
	MaximumFootprintValueLeaves = 1024
	// The maximum number of impure keys below a key, down to its
	// value leaves. The impure keys below keys having more are not
	// tracked. In bb-storage, keys have at most 973.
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
	switch vs := vs.(type) {
	case *variableDependenciesComputedValueState[TReference, TMetadata]:
		return f.computeFromDependencies(ctx, ks, vs.directVariableDependencies)
	case *variableDependenciesUploadedValueState[TReference, TMetadata]:
		// A graphlet obtained by the values of its hoisted
		// dependencies. What it nests was not compared, so it
		// is a value leaf of the keys depending on it.
		key, err := ks.keyMessageFetcher.getAny(ctx, f.rc)
		if err != nil {
			return nil
		}
		k := f.sets.getKey(ks.keyReference, key, f.rc.base.GetKeyProperties(key).IsTree)
		return &keyFootprint[TReference]{
			inherited:   f.sets.getValueLeafFootprint(k),
			isValueLeaf: true,
		}
	default:
		return nil
	}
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

func (vs *footprintValueState[TReference, TMetadata]) upload(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata], mustUploadGraphlet bool) (valueState[TReference, TMetadata], error) {
	newValueState, err := vs.valueState.upload(ctx, rc, ks, mustUploadGraphlet)
	return vs.withValueState(newValueState), err
}

func (vs *footprintValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	newValueState, graphlet, err := vs.valueState.getGraphlet(ctx, rc, ks)
	return vs.withValueState(newValueState), graphlet, err
}
