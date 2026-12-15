package evaluation

import (
	"context"
	"crypto/sha256"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// graphletHitIndexUpdate contains the state that is needed to add the
// graphlet hit of a key to the index of graphlet hits in its initial
// lookup result, once the cache has confirmed that it kept the
// graphlet.
//
// If graphlets and values of keys are written as results, the tag
// leading to the graphlet of a key is only written once the cache has
// confirmed that it kept the value of the key. Adding an entry to the
// index while uploading the key would allow lookups to follow it to a
// graphlet that is never published, because the value of the key lost
// to the one of another build. The entry is therefore only added once
// the cache has confirmed that it kept the graphlet that was written.
// If the cache kept the graphlet of another build, no entry is added,
// and lookups of the graphlet resolve its tag.
type graphletHitIndexUpdate[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	keyState       *KeyState[TReference, TMetadata]
	rootTagKeyHash model_tag.DecodableKeyHash
	hitTagKeyHash  [sha256.Size]byte

	// The initial lookup result that was present when the key was
	// uploaded, and the one written while uploading it, if any.
	// The index is only updated if the initial lookup result
	// present in storage is one of these, so that changes made by
	// other builds in the meantime are not discarded.
	rootLookupResultFound            bool
	rootLookupResultReference        TReference
	rootLookupResultWritten          bool
	writtenRootLookupResultReference TReference

	// The contents of the initial lookup result that is written
	// along with the updated index.
	graphletInitialDependencies []*KeyState[TReference, TMetadata]
	valueInitialDependencies    []*KeyState[TReference, TMetadata]
	containsIndirectionSince    time.Time
	containsIndirectionSinceSet bool
	graphletHits                []graphletHit[TReference]
}

// attachGraphletHitIndexUpdate attaches the state that is needed to add
// the graphlet hit of a key to the index of graphlet hits to the tag
// that leads to the graphlet, if writing that tag is deferred until the
// key is settled. It returns false if the tag is not deferred, in which
// case the entry may be added while uploading.
func (*RecursiveComputer[TReference, TMetadata]) attachGraphletHitIndexUpdate(ctx context.Context, ks *KeyState[TReference, TMetadata], u *graphletHitIndexUpdate[TReference, TMetadata]) bool {
	uploadContext := getKeyGenerationContext(ctx, ks)
	if uploadContext == nil {
		return false
	}
	us := uploadContext.unsettled
	us.lock.Lock()
	defer us.lock.Unlock()
	for i := len(us.tagWrites) - 1; i >= 0; i-- {
		if w := &us.tagWrites[i]; w.isResult && w.graphletPhase && w.kind == lookupResultKindHitGraphlet {
			u.hitTagKeyHash = w.tagKeyHash.Value
			w.graphletHitIndexUpdate = u
			return true
		}
	}
	return false
}

// updateGraphletHitIndex adds the graphlet hit of a key to the index of
// graphlet hits in its initial lookup result, after the cache confirmed
// that it kept the graphlet that was written. As the index is merely
// an optimization, failures are counted, but otherwise ignored.
func (rc *RecursiveComputer[TReference, TMetadata]) updateGraphletHitIndex(w *tagWrite[TReference, TMetadata]) {
	u := w.graphletHitIndexUpdate
	ctx := context.WithoutCancel(w.unsettled.uploadContext.Context)

	// Resolve the initial lookup result against storage, as a tag
	// resolver that caches results may hold an outdated value.
	currentRootLookupResultReference, err := model_tag.ResolveDecodableTag(
		tag.NewContextWithCacheControl(ctx, &tag.CacheControl{Bypass: true, NoStore: true}),
		rc.tagStore,
		u.rootTagKeyHash,
	)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			graphletHitIndexUpdatesRootChanged.Inc()
		} else {
			graphletHitIndexUpdatesFailed.Inc()
		}
		return
	}
	current := currentRootLookupResultReference.Value.GetLocalReference()
	if !(u.rootLookupResultFound && current == u.rootLookupResultReference.GetLocalReference()) &&
		!(u.rootLookupResultWritten && current == u.writtenRootLookupResultReference.GetLocalReference()) {
		// Another build stored a different initial lookup
		// result in the meantime. Don't overwrite it for the
		// sake of an optimization.
		graphletHitIndexUpdatesRootChanged.Inc()
		return
	}

	graphletHits, changed := addGraphletHit(u.graphletHits, graphletHit[TReference]{
		tagKeyHash:            u.hitTagKeyHash,
		lookupResultReference: w.reference,
	})
	if !changed {
		graphletHitIndexUpdatesUnchanged.Inc()
		return
	}
	containsIndirectionSince := model_core.NewSimplePatchedMessage[TMetadata](protorecord.Built[wellknown.TimestampView]{})
	if u.containsIndirectionSinceSet {
		containsIndirectionSince = model_core.NewSimplePatchedMessage[TMetadata](wellknown.NewTimestampBuilderFromTime(u.containsIndirectionSince).Build())
	}
	if _, err := rc.storeInitialLookupResult(
		ctx,
		u.keyState,
		u.rootTagKeyHash,
		u.graphletInitialDependencies,
		u.valueInitialDependencies,
		containsIndirectionSince,
		graphletHits,
	); err != nil {
		graphletHitIndexUpdatesFailed.Inc()
		return
	}
	graphletHitIndexUpdatesStored.Inc()
}
