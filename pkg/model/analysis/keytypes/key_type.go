// Package keytypes lists the types of the keys of the functions of the
// analysis computer. Tools that analyze recordings of builds use it to
// identify keys without depending on the computer itself, as recordings
// only contain the references of their types.
package keytypes

import (
	"bonanza.build/pkg/encoding/protorecord"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
)

// LookupKind indicates whether computing the values of keys of a
// function does little more than extracting data from the values of
// their dependencies. Builds neither write nor look up the values of
// such keys. This corresponds to "isLookup" in computer.json.
type LookupKind int

const (
	// NotLookup indicates that values of keys are written into the
	// cache.
	NotLookup LookupKind = iota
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
	LookupKind LookupKind
	// Whether keys of the function are impure, so that builds claim
	// their values instead of writing their graphlets. This
	// corresponds to "isImpure" in computer.json.
	IsImpure bool
	// Whether the keys are paths in trees, and whether their values
	// summarize everything they read. These correspond to "isTree"
	// and "isFootprintLeaf" in computer.json.
	IsTree, IsFootprintLeaf bool
}
