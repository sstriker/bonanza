package protorecord

import (
	"fmt"
)

const (
	// The sizes of the blocks in which an Arena stores payloads.
	// Blocks double in size, so that arenas holding only a few
	// payloads remain small.
	arenaMinimumBlockSizeBytes = 128
	arenaMaximumBlockSizeBytes = 16 * 1024

	// The maximum size of the payloads that are stored in an Arena.
	// For payloads that are larger, copying them is more expensive
	// than keeping their builders. It also bounds the amount of
	// space that is wasted at the end of blocks.
	arenaMaximumPayloadSizeBytes = 1024
)

// Arena stores small payloads in marshaled form, so that the builders
// that were used to construct them can be released or reused. As many
// payloads are stored in a single block, no memory needs to be allocated
// for each of them.
//
// Blocks are released once they are full, and none of the payloads
// stored in them are referenced. Payloads stored in an Arena may be
// marshaled by other goroutines while more payloads are added, as doing
// so only writes to parts of the block that are not referenced by any
// payload yet. Calls to Marshal() must be serialized.
//
// The zero value is an Arena that does not contain any payloads.
type Arena struct {
	// The block to which payloads are added. Its data always has
	// the size of the full block, so that the Buffer is not
	// modified when payloads are added. As payloads may be of
	// different types, no views of it may be created.
	block *Buffer
	// The size of the leading part of the block that is in use.
	usedSizeBytes int
}

// Marshal a payload, and store the results in the arena. The payload
// that is returned is identical to the one provided, but no longer
// refers to any of its builders.
//
// Payloads containing links can't be stored in an arena, as the indices
// of links may only be known by the time the message containing them is
// marshaled. If the payload contains links or is too large for it to be
// worthwhile, false is returned.
func (a *Arena) Marshal[TView any](m Built[TView]) (Built[TView], bool) {
	if !m.IsSet() || m.ContainsLinks() || m.span.length > arenaMaximumPayloadSizeBytes {
		return Built[TView]{}, false
	}
	sizeBytes := int(m.span.length)

	if a.block == nil {
		a.newBlock(max(arenaMinimumBlockSizeBytes, sizeBytes))
	} else if blockSizeBytes := len(a.block.data); blockSizeBytes-a.usedSizeBytes < sizeBytes {
		a.newBlock(max(min(2*blockSizeBytes, arenaMaximumBlockSizeBytes), sizeBytes))
	}

	// Limit the capacity of the slice, so that payloads don't end
	// up being written past the space that is reserved for them.
	start := a.usedSizeBytes
	end := start + sizeBytes
	if data := m.AppendTo(a.block.data[start:start:end]); len(data) != sizeBytes {
		panic(fmt.Sprintf("payload has size %d, while %d bytes were appended", sizeBytes, len(data)))
	}
	a.usedSizeBytes = end
	return Built[TView]{
		payload: (*verbatimPayload)(a.block),
		span:    newSpan(start, end),
		flags:   m.flags,
		layout:  m.layout,
	}, true
}

func (a *Arena) newBlock(sizeBytes int) {
	a.block = &Buffer{data: make([]byte, sizeBytes)}
	a.usedSizeBytes = 0
}
