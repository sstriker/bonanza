package evaluation

import (
	"sync"

	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
)

// keyTypeNames contains the names of key types that have been
// observed, indexed by the marshaled form of the type. This allows
// names of key types to be obtained without allocating a new string
// for every key.
var keyTypeNames struct {
	lock  sync.RWMutex
	names map[string]string
}

// internKeyTypeName returns the name of a key type. All keys of the
// same type share the same instance of the string.
func internKeyTypeName(keyType messagetype.TypeView) string {
	raw := keyType.Raw()
	keyTypeNames.lock.RLock()
	name, ok := keyTypeNames.names[string(raw)]
	keyTypeNames.lock.RUnlock()
	if ok {
		return name
	}

	name = keyType.String()
	keyTypeNames.lock.Lock()
	if existingName, ok := keyTypeNames.names[string(raw)]; ok {
		name = existingName
	} else {
		if keyTypeNames.names == nil {
			keyTypeNames.names = map[string]string{}
		}
		keyTypeNames.names[string(raw)] = name
	}
	keyTypeNames.lock.Unlock()
	return name
}
