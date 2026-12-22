// Package keytypes lists the types of the keys of the functions of the
// analysis computer. Tools that analyze recordings of builds use it to
// name keys, and to determine which values builds write, without
// depending on the computer itself.
package keytypes

import (
	"bonanza.build/pkg/encoding/protorecord"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
)

// IsLookup indicates whether computing the values of keys of a function
// does little more than extracting data from the values of their
// dependencies. Builds neither write nor look up the values of such
// keys. This corresponds to "isLookup" in computer.json.
type IsLookup int

const (
	// NotLookup indicates that values of keys are written into the
	// cache.
	NotLookup IsLookup = iota
	// Lookup indicates that values of keys are never written into
	// the cache.
	Lookup
	// LookupPerKey indicates that whether keys are lookups depends
	// on the key itself, as decided by the computer's
	// Is${Name}Lookup() method.
	LookupPerKey
)

// KeyType describes the keys of one function of the analysis computer.
type KeyType struct {
	// The name of the function, as used in computer.json.
	Name string
	// The message type of the keys of the function.
	Type protorecord.Built[messagetype_pb.TypeView]
	// Whether keys of the function are lookups.
	IsLookup IsLookup
}
