package analysis

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"

	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// actionAffinityKeys keeps track of affinity keys that should be
// attached to ExecuteRequests sent to the scheduler, keyed by the
// reference of the action that is executed.
//
// Affinity keys are scheduling hints only. They MUST NOT become part of
// any evaluation key or value, as that would cause results to depend on
// scheduling preferences. Functions that execute actions therefore
// don't pass affinity keys to RawActionResult through its key. Instead,
// they register the affinity key here right before requesting the
// RawActionResult, and remove it once the result is available.
// ComputeRawActionResultValue() looks it up when submitting the action.
// A missing entry merely causes the action to be submitted without an
// affinity key.
//
// Entries only live for the duration of a single build, as a new
// computer is created for every build.
type actionAffinityKeys struct {
	// Random salt that is mixed into all affinity keys generated
	// by this computer, so that affinity keys are specific to a
	// single build, and cannot be correlated across builds.
	salt [16]byte

	lock sync.Mutex
	keys map[object.LocalReference][]byte
}

func newActionAffinityKeys() *actionAffinityKeys {
	k := &actionAffinityKeys{
		keys: map[object.LocalReference][]byte{},
	}
	rand.Read(k.salt[:])
	return k
}

// newForWorkingDirectory computes the affinity key for all commands
// executed by a single module extension or repository rule, which is
// identified by the path of its working directory (e.g.,
// "external/${repo}" or "modextwd/${extension}").
func (k *actionAffinityKeys) newForWorkingDirectory(subdirectoryComponents []path.Component) []byte {
	hasher := sha256.New()
	hasher.Write(k.salt[:])
	hasher.Write([]byte("module_or_repository_context.execute"))
	for _, component := range subdirectoryComponents {
		hasher.Write([]byte{0})
		hasher.Write([]byte(component.String()))
	}
	return hasher.Sum(nil)
}

// register an affinity key for an action that is about to be executed.
func (k *actionAffinityKeys) register(action object.LocalReference, affinityKey []byte) {
	if len(affinityKey) == 0 {
		return
	}
	k.lock.Lock()
	k.keys[action] = affinityKey
	k.lock.Unlock()
}

// unregister the affinity key of an action after its result has been
// obtained.
func (k *actionAffinityKeys) unregister(action object.LocalReference) {
	k.lock.Lock()
	delete(k.keys, action)
	k.lock.Unlock()
}

// get the affinity key of an action, or nil if none is registered.
func (k *actionAffinityKeys) get(action object.LocalReference) []byte {
	k.lock.Lock()
	defer k.lock.Unlock()
	return k.keys[action]
}
