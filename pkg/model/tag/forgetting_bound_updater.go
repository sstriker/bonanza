package tag

import (
	"context"
	"crypto/sha256"
)

// TagForgetter is called by the BoundUpdater returned by
// NewForgettingBoundUpdater() to remove a tag from a cache of resolved
// tags.
type TagForgetter func(keyHash [sha256.Size]byte)

type forgettingBoundUpdater[TReference any] struct {
	base   BoundUpdater[TReference]
	forget TagForgetter
}

// NewForgettingBoundUpdater creates a decorator for BoundUpdater that
// removes tags from a cache of resolved tags when they are written.
//
// Tags are removed before they are written, so that the value they
// replace is no longer served once the write is issued. Result tags
// are removed once more when storage reports the value it kept, so
// that a resolution that was performed between issuing the write and
// storage processing it does not leave the replaced value in the
// cache. Subsequent resolutions obtain the value that storage kept,
// regardless of whether it is the one that was written.
func NewForgettingBoundUpdater[TReference any](base BoundUpdater[TReference], forget TagForgetter) BoundUpdater[TReference] {
	return &forgettingBoundUpdater[TReference]{
		base:   base,
		forget: forget,
	}
}

func (u *forgettingBoundUpdater[TReference]) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference) error {
	u.forget(keyHash)
	return u.base.UpdateTag(ctx, keyHash, reference)
}

func (u *forgettingBoundUpdater[TReference]) UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference TReference, mode ResultTagMode, receiver ResultTagOutcomeReceiver[TReference]) error {
	u.forget(keyHash)
	return u.base.UpdateResultTag(ctx, keyHash, reference, mode, &forgettingResultTagOutcomeReceiver[TReference]{
		base:    receiver,
		forget:  u.forget,
		keyHash: keyHash,
	})
}

type forgettingResultTagOutcomeReceiver[TReference any] struct {
	base    ResultTagOutcomeReceiver[TReference]
	forget  TagForgetter
	keyHash [sha256.Size]byte
}

func (r *forgettingResultTagOutcomeReceiver[TReference]) ReceiveResultTagOutcome(outcome ResultTagOutcome[TReference]) {
	r.forget(r.keyHash)
	r.base.ReceiveResultTagOutcome(outcome)
}
