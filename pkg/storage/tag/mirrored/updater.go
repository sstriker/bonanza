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

func (u *updater[TNamespace, TLeaseA, TLeaseB]) UpdateTag(ctx context.Context, namespace TNamespace, key tag.Key, value tag.SignedValue, lease mirrored.Lease[TLeaseA, TLeaseB]) (tag.SignedValue, bool, error) {
	// Forward the request to both replicas in parallel.
	var keptA, keptB tag.SignedValue
	var completeA, completeB bool
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		var err error
		keptA, completeA, err = u.replicaA.UpdateTag(groupCtx, namespace, key, value, lease.LeaseA)
		if err != nil {
			return util.StatusWrap(err, "Replica A")
		}
		return nil
	})
	group.Go(func() error {
		var err error
		keptB, completeB, err = u.replicaB.UpdateTag(groupCtx, namespace, key, value, lease.LeaseB)
		if err != nil {
			return util.StatusWrap(err, "Replica B")
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, err
	}

	// Combine the results of both replicas. If the replicas kept
	// different values, return the preferred one. The replicas are
	// not repaired here. That is done when resolving the tag.
	if !keptA.IsSet() || !keptB.IsSet() {
		// One of the replicas does not report which value it
		// kept.
		var badSignedValue tag.SignedValue
		return badSignedValue, false, nil
	}
	if keptA.Equal(keptB) {
		return keptA, completeA && completeB, nil
	}
	if isPreferred(&keptA, completeA, &keptB, completeB) {
		return keptA, completeA, nil
	}
	return keptB, completeB, nil
}
