package core

// PatchedMessageList is a list of PatchedMessage objects, which have
// not been merged into a single PatchedMessage yet.
type PatchedMessageList[TMessage any, TMetadata ReferenceMetadata] []PatchedMessage[TMessage, TMetadata]

// Discard all messages contained in the list.
func (l PatchedMessageList[TMessage, TMetadata]) Discard() {
	for i := range l {
		l[i].Discard()
	}
}
