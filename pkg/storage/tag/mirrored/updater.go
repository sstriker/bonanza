package mirrored

import (
	"context"

	"bonanza.build/pkg/storage/object/mirrored"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
)

type updater[TNamespace any, TLeaseA, TLeaseB any] struct {
	replicaA tag.Updater[TNamespace, TLeaseA]
	replicaB tag.Updater[TNamespace, TLeaseB]
}

// NewUpdater creates a decorator for tag.Updater that forwards requests
// to update tags to a pair of backends that are configured to mirror
// each other's contents.
func NewUpdater[TNamespace, TLeaseA, TLeaseB any](replicaA tag.Updater[TNamespace, TLeaseA], replicaB tag.Updater[TNamespace, TLeaseB]) tag.Updater[TNamespace, mirrored.Lease[TLeaseA, TLeaseB]] {
	return &updater[TNamespace, TLeaseA, TLeaseB]{
		replicaA: replicaA,
		replicaB: replicaB,
	}
}

func (u *updater[TNamespace, TLeaseA, TLeaseB]) UpdateTag(ctx context.Context, namespace TNamespace, key tag.Key, value tag.SignedValue, lease mirrored.Lease[TLeaseA, TLeaseB]) (tag.SignedValue, error) {
	// Forward the request to both replicas in parallel.
	var keptA, keptB tag.SignedValue
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		var err error
		keptA, err = u.replicaA.UpdateTag(groupCtx, namespace, key, value, lease.LeaseA)
		if err != nil {
			return util.StatusWrap(err, "Replica A")
		}
		return nil
	})
	group.Go(func() error {
		var err error
		keptB, err = u.replicaB.UpdateTag(groupCtx, namespace, key, value, lease.LeaseB)
		if err != nil {
			return util.StatusWrap(err, "Replica B")
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, err
	}

	// If the replicas kept different claims, return the one that
	// tag.CompareClaims() prefers, as the mirrored resolver does.
	// This is the claim that both replicas keep once they have
	// received each other's claim, unless the lease of one of them
	// is no longer valid in a replica. The replicas are not
	// repaired here. That is done when the tag is resolved. For
	// values that are not claims, both replicas return the value
	// that was provided.
	if tag.CompareClaims(&keptA, &keptB) <= 0 {
		return keptA, nil
	}
	return keptB, nil
}
