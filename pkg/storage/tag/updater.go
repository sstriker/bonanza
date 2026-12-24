package tag

import (
	"context"

	"bonanza.build/pkg/storage/object"
)

// Updater of tags in storage. Tags can be used to assign a stable
// identifier to an object.
type Updater[TNamespace any, TLease any] interface {
	// UpdateTag writes a value that is not a claim. Storage keeps
	// the value having the highest timestamp.
	UpdateTag(ctx context.Context, namespace TNamespace, key Key, value SignedValue, lease TLease) error

	// ClaimTag writes a value that is a claim (i.e., has KeepFirst
	// set). Storage keeps the claim that was signed first, unless
	// the lease of the stored claim has expired. The value that the
	// tag holds after the request is returned, which may differ
	// from the one that was provided.
	ClaimTag(ctx context.Context, namespace TNamespace, key Key, value SignedValue, lease TLease) (SignedValue, error)
}

// UpdaterForTesting is an instantiated version of Updater, which may be
// used for generating mocks to be used by tests.
type UpdaterForTesting Updater[object.Namespace, any]
