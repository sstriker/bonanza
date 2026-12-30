package leaserenewing

import (
	"context"
	"sync"
	"time"

	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/status"
)

var (
	resolverPrometheusMetrics sync.Once

	resolverDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "lease_renewing_resolver_duration_seconds",
			Help:      "Amount of time spent per ResolveTag() operation, in seconds, labeled with whether the lease of the tag was valid (\"Complete\"), was valid but due for renewal (\"RenewalDue\"), had to be renewed first (\"Renewed\"), could not be renewed because objects are absent or because an earlier claim was stored in the meantime (\"Incomplete\"), did not matter because the tag was older than requested (\"Outdated\"), or was not obtained because looking up the tag or renewing its lease returned an error (\"Failed\").",
			Buckets:   util.DecimalExponentialBuckets(-3, 6, 2),
		},
		[]string{"outcome", "grpc_code"},
	)
	resolverInFlight = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "lease_renewing_resolver_in_flight",
			Help:      "Number of ResolveTag() operations that are currently looking up the tag (\"Lookup\"), or are waiting for leases to be renewed (\"Renewal\").",
		},
		[]string{"stage"},
	)
	resolverInFlightLookup  = resolverInFlight.WithLabelValues("Lookup")
	resolverInFlightRenewal = resolverInFlight.WithLabelValues("Renewal")
)

// Namespace in which references reside. This is used by the resolver to
// create references to objects to which the tag points.
type Namespace[TReference any] interface {
	comparable

	WithLocalReference(localReference object.LocalReference) TReference
}

// Resolver is a decorator for tag.Resolver that attempts to reobtain
// leases for tags that reference objects for which the lease is
// expired or missing. This is done by traversing into the parts of the
// DAG for which leases are expired or about to expire. Upon success,
// the tag is updated to use the new lease.
//
// Traversal is performed by GraphRenewer, meaning that concurrent calls
// to ResolveTag() for tags referencing overlapping parts of DAGs only
// renew leases of these parts once.
//
// Leases that are due for renewal, but are valid for the time being are
// not renewed immediately. The tag is returned without any delay, and
// is placed in a queue to have its lease renewed at a later point in
// time.
type Resolver[TNamespace Namespace[TReference], TReference Reference[TReference], TLease any] struct {
	tagStore          tag.Store[TNamespace, TLease]
	graphRenewer      *GraphRenewer[TReference, TLease]
	leaseRenewalQueue tag.LeaseRenewalQueue[TNamespace]
	clock             clock.Clock
}

var _ tag.Resolver[object.Namespace] = (*Resolver[object.Namespace, object.GlobalReference, any])(nil)

// NewResolver creates a Resolver that decorates a provided tag.Store.
func NewResolver[TNamespace Namespace[TReference], TReference Reference[TReference], TLease any](
	tagStore tag.Store[TNamespace, TLease],
	graphRenewer *GraphRenewer[TReference, TLease],
	leaseRenewalQueue tag.LeaseRenewalQueue[TNamespace],
	clock clock.Clock,
) *Resolver[TNamespace, TReference, TLease] {
	resolverPrometheusMetrics.Do(func() {
		prometheus.MustRegister(resolverDurationSeconds)
		prometheus.MustRegister(resolverInFlight)
	})

	return &Resolver[TNamespace, TReference, TLease]{
		tagStore:          tagStore,
		graphRenewer:      graphRenewer,
		leaseRenewalQueue: leaseRenewalQueue,
		clock:             clock,
	}
}

// ResolveTag resolves a tag. If the tag's lease is expired or about to
// expire, the leases of the DAG to which it points are renewed.
func (r *Resolver[TNamespace, TReference, TLease]) ResolveTag(ctx context.Context, namespace TNamespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, bool, error) {
	timeStart := r.clock.Now()
	signedValue, outcome, renewalDue, err := r.resolveTag(ctx, namespace, key, minimumTimestamp)
	resolverDurationSeconds.WithLabelValues(string(outcome), status.Code(err).String()).Observe(r.clock.Now().Sub(timeStart).Seconds())
	if renewalDue {
		r.leaseRenewalQueue.EnqueueLeaseRenewal(namespace, key, signedValue)
	}
	complete := outcome == resolveOutcomeComplete || outcome == resolveOutcomeRenewalDue || outcome == resolveOutcomeRenewed
	return signedValue, complete, renewalDue, err
}

// resolveOutcome is the way in which a call to ResolveTag() completed.
// It is used as the value of the "outcome" label of metrics.
type resolveOutcome string

const (
	resolveOutcomeComplete   resolveOutcome = "Complete"
	resolveOutcomeRenewalDue resolveOutcome = "RenewalDue"
	resolveOutcomeRenewed    resolveOutcome = "Renewed"
	resolveOutcomeIncomplete resolveOutcome = "Incomplete"
	resolveOutcomeOutdated   resolveOutcome = "Outdated"
	resolveOutcomeFailed     resolveOutcome = "Failed"
)

func (r *Resolver[TNamespace, TReference, TLease]) resolveTag(ctx context.Context, namespace TNamespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, resolveOutcome, bool, error) {
	resolverInFlightLookup.Inc()
	signedValue, complete, renewalDue, err := r.tagStore.ResolveTag(ctx, namespace, key, minimumTimestamp)
	resolverInFlightLookup.Dec()

	// No need to renew leases if the current lease is already
	// valid, or if the caller indicated that it doesn't care about
	// tags above a certain age.
	if err != nil {
		return signedValue, resolveOutcomeFailed, false, err
	}
	if complete {
		if renewalDue {
			return signedValue, resolveOutcomeRenewalDue, true, nil
		}
		return signedValue, resolveOutcomeComplete, false, nil
	}
	if minimumTimestamp != nil && signedValue.Value.Timestamp.Before(*minimumTimestamp) {
		return signedValue, resolveOutcomeOutdated, false, nil
	}

	resolverInFlightRenewal.Inc()
	defer resolverInFlightRenewal.Dec()

	// Tag has an expired lease. Attempt to obtain a new lease on
	// the root object referenced by the tag.
	signedValue, result, err := renewLeaseOfTag(ctx, r.graphRenewer, r.tagStore, namespace, key, signedValue)
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, resolveOutcomeFailed, false, err
	}
	if result == nil {
		return signedValue, resolveOutcomeIncomplete, false, nil
	}
	return signedValue, resolveOutcomeRenewed, result.RenewalDue, nil
}

// renewLeaseOfTag obtains a new lease for the object referenced by a
// tag, and updates the tag to use it. If the object or any of the
// objects underneath it are absent, nil is returned. It also returns the
// value of the tag, which for claims may differ from the one provided.
func renewLeaseOfTag[TNamespace Namespace[TReference], TReference Reference[TReference], TLease any](
	ctx context.Context,
	graphRenewer *GraphRenewer[TReference, TLease],
	tagUpdater tag.Updater[TNamespace, TLease],
	namespace TNamespace,
	key tag.Key,
	signedValue tag.SignedValue,
) (tag.SignedValue, *object.UploadObjectComplete[TLease], error) {
	localReference := signedValue.Value.Reference
	result, err := graphRenewer.RenewLease(ctx, namespace.WithLocalReference(localReference))
	if err != nil {
		return signedValue, nil, util.StatusWrapf(err, "Failed to obtain lease for object with reference %s", localReference)
	}
	if result == nil {
		return signedValue, nil, nil
	}

	// Update the tag to use the new lease. This permits lookups for
	// the same tag in the nearby future to go faster.
	if signedValue.Value.KeepFirst {
		kept, err := tagUpdater.ClaimTag(ctx, namespace, key, signedValue, result.Lease)
		if err != nil {
			return signedValue, nil, util.StatusWrapf(err, "Failed to update tag with lease for object with reference %s", localReference)
		}
		if !kept.Equal(signedValue) {
			// A claim that was signed earlier has been
			// stored in the meantime. As the lease of its
			// objects was not renewed, report it as
			// incomplete.
			return kept, nil, nil
		}
	} else if err := tagUpdater.UpdateTag(ctx, namespace, key, signedValue, result.Lease); err != nil {
		return signedValue, nil, util.StatusWrapf(err, "Failed to update tag with lease for object with reference %s", localReference)
	}
	return signedValue, result, nil
}
