package core

import (
	"slices"
)

// PatchedMessageList is a list of messages under construction, which
// have not been merged into a single PatchedMessage yet. The message at
// index i is managed by the ReferencePatcher at index i. Messages and
// ReferencePatchers are stored separately, so that messages can be
// merged without copying them.
type PatchedMessageList[TMessage any, TMetadata ReferenceMetadata] struct {
	Messages []TMessage
	Patchers []*ReferencePatcher[TMetadata]
}

// Append a message to the end of the list.
func (l *PatchedMessageList[TMessage, TMetadata]) Append(m PatchedMessage[TMessage, TMetadata]) {
	l.Messages = append(l.Messages, m.Message)
	l.Patchers = append(l.Patchers, m.Patcher)
}

// Move the message at a given index out of the list by copying it and
// clearing the original entry. Discard() may still be called to discard
// the remaining messages.
func (l PatchedMessageList[TMessage, TMetadata]) Move(index int) PatchedMessage[TMessage, TMetadata] {
	m := NewPatchedMessage(l.Messages[index], l.Patchers[index])
	var noMessage TMessage
	l.Messages[index], l.Patchers[index] = noMessage, nil
	return m
}

// Slice returns the messages at indices [start, end). The resulting list
// shares its storage with the original one. Appending to it does not
// affect the original list.
func (l PatchedMessageList[TMessage, TMetadata]) Slice(start, end int) PatchedMessageList[TMessage, TMetadata] {
	return PatchedMessageList[TMessage, TMetadata]{
		Messages: l.Messages[start:end:end],
		Patchers: l.Patchers[start:end:end],
	}
}

// DeleteFront removes a number of messages from the start of the list
// without discarding them. The storage of the list is retained, so that
// it can be reused for messages that are appended afterwards.
func (l *PatchedMessageList[TMessage, TMetadata]) DeleteFront(count int) {
	l.Messages = slices.Delete(l.Messages, 0, count)
	l.Patchers = slices.Delete(l.Patchers, 0, count)
}

// Discard all messages contained in the list.
func (l PatchedMessageList[TMessage, TMetadata]) Discard() {
	for _, patcher := range l.Patchers {
		if patcher != nil {
			patcher.Discard()
		}
	}
}

// Merge all the messages in the list, so that references contained in
// all messages are managed by a single ReferencePatcher.
// The resulting message shares its storage with the list, meaning that
// the list may no longer be used afterwards.
func (l PatchedMessageList[TMessage, TMetadata]) Merge() PatchedMessage[[]TMessage, TMetadata] {
	merged := NewReferencePatcher[TMetadata]()
	for _, patcher := range l.Patchers {
		merged.Merge(patcher)
	}
	return NewPatchedMessage(l.Messages, merged)
}
