package tag

import (
	"context"

	"bonanza.build/pkg/storage/object"
)

// Updater of tags in storage. Tags can be used to assign a stable
// identifier to an object.
type Updater[TNamespace any, TLease any] interface {
	// UpdateTag writes a value of a tag. If the value is not a
	// claim, storage keeps the value having the highest timestamp.
	// If the value is a claim (i.e., has KeepFirst set), storage
	// keeps the claim that was signed first, unless the lease of
	// the stored claim has expired.
	//
	// For claims, the value that the tag holds after the request
	// is returned, which may differ from the one that was provided.
	// For other values, the provided value is returned.
	UpdateTag(ctx context.Context, namespace TNamespace, key Key, value SignedValue, lease TLease) (SignedValue, error)
}

// UpdaterForTesting is an instantiated version of Updater, which may be
// used for generating mocks to be used by tests.
type UpdaterForTesting Updater[object.Namespace, any]
