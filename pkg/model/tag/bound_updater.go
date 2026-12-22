package tag

import (
	"context"
	"crypto/sha256"
)

// BoundUpdater can be used to update references that are associated
// with tags. It differs from Updater in pkg/storage/tag as follows:
//
//   - It is bound to a specific storage namespace.
//   - It is bound to a given private key. The caller only needs to
//     provide the key's hash.
//   - The timestamp embedded in the tag's value will also be set to the
//     current time of day.
//   - References can be of an arbitrary type, instead of just
//     object.LocalReference as contained in tag.SignedValue.
type BoundUpdater[TReference any] interface {
	// UpdateTag writes a value without an epoch. If the tag is
	// written multiple times, storage keeps the value having the
	// highest timestamp.
	UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference) error

	// UpdateResultTag writes a value having epoch zero. If the tag
	// is written multiple times, storage keeps the value having the
	// lowest timestamp, unless a value without an epoch is stored.
	// See bonanza.storage.tag.Value.epoch.
	//
	// Once storage has processed the write, the reference of the
	// value that storage kept is passed to the receiver. It differs
	// from the provided reference if another value was preferred.
	// The receiver is also told whether the value that storage kept
	// was written as a result, as opposed to a value without an
	// epoch, which is preferred over any result.
	UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference, receiver ResultTagReceiver[TReference]) error
}

// ResultTagReceiver is called by BoundUpdater.UpdateResultTag() to
// report the reference of the value that storage kept, and whether
// that value was written as a result. If storage rejected the value
// (e.g., because its timestamp lies too far in the future), err is set
// instead. It must not block.
type ResultTagReceiver[TReference any] func(kept TReference, keptIsResult bool, err error)
