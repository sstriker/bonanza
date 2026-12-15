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
	// UpdateTag writes a value that replaces values written before
	// it. It does not report which value storage kept.
	UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference) error

	// UpdateResultTag writes a value in the provided mode, and
	// reports which value storage kept. It returns as soon as the
	// write is queued. The receiver is invoked exactly once, when
	// storage has answered or the write has failed. If ctx is
	// cancelled before the write is sent to storage, the write is
	// dropped, and the receiver is invoked with the context's
	// error.
	UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference, mode ResultTagMode, receiver ResultTagOutcomeReceiver[TReference]) error
}

// ResultTagOutcomeReceiver is called into by
// BoundUpdater.UpdateResultTag() to report the outcome of writing a
// tag. It is an interface instead of a function, so that callers can
// provide objects they already have, instead of allocating a closure
// for every tag that is written.
type ResultTagOutcomeReceiver[TReference any] interface {
	ReceiveResultTagOutcome(outcome ResultTagOutcome[TReference])
}

// ResultTagMode determines which value storage keeps if a tag is
// written multiple times. See bonanza.storage.tag.Value.epoch.
type ResultTagMode int

const (
	// ResultTagModeMutable causes the value to be written without
	// an epoch, meaning that the value written last is kept. This
	// is identical to calling UpdateTag(), except that the outcome
	// is reported.
	ResultTagModeMutable ResultTagMode = iota
	// ResultTagModeResult causes the value to be written with epoch
	// zero, meaning that the value written first is kept.
	ResultTagModeResult
	// ResultTagModeReplacement causes the value to be written with
	// the current time as the epoch, meaning that it replaces all
	// values written before it.
	ResultTagModeReplacement
)

// ResultTagOutcome is reported by BoundUpdater.UpdateResultTag() once
// storage has processed the write.
type ResultTagOutcome[TReference any] struct {
	// The reference that the tag refers to after the write was
	// processed. This is either the reference that was written,
	// or one that was written previously and that storage kept.
	Kept TReference
	// Whether the lease of the object referenced by Kept is valid.
	Complete bool
	// Whether the value that storage kept is the one written by
	// this call. If not set while Kept is equal to the reference
	// that was written, another writer wrote the same reference
	// first.
	Own bool
	// Whether storage reported the value it kept. If not, Kept and
	// Complete are unset. This happens with older versions of
	// storage.
	Reported bool
	// If set, writing the tag failed.
	Err error
}
