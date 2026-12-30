package tag

import (
	"bonanza.build/pkg/storage/object"
)

// LeaseRenewalQueue is a queue of tags whose leases are still valid,
// but are due for renewal. As nothing needs to wait for this, renewal
// is performed at a later point in time.
//
// Implementations are permitted to drop requests, as the lease of the
// tag is still reported as being due for renewal the next time the tag
// is resolved.
type LeaseRenewalQueue[TNamespace any] interface {
	EnqueueLeaseRenewal(namespace TNamespace, key Key, signedValue SignedValue)
}

// LeaseRenewalQueueForTesting is an instantiated version of
// LeaseRenewalQueue, which may be used for generating mocks to be used
// by tests.
type LeaseRenewalQueueForTesting LeaseRenewalQueue[object.Namespace]
