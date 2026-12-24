package evaluation

import (
	"bonanza.build/pkg/storage/object"
)

// GetImpureKeysForTesting returns the references of the impure keys of
// the graphlet of a key that has been evaluated. These are the keys
// whose claims are listed when the graphlet is written.
func (rc *RecursiveComputer[TReference, TMetadata]) GetImpureKeysForTesting(ks *KeyState[TReference, TMetadata]) []object.LocalReference {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	impureKeys := ks.valueState.getImpureKeys().getClaims()
	keyReferences := make([]object.LocalReference, 0, len(impureKeys))
	for _, claim := range impureKeys {
		keyReferences = append(keyReferences, claim.keyReference)
	}
	return keyReferences
}
