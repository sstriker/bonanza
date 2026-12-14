package tag

import (
	"context"

	"bonanza.build/pkg/storage/object"
)

// Updater of tags in storage. Tags can be used to assign a stable
// identifier to an object.
type Updater[TNamespace any, TLease any] interface {
	// UpdateTag stores a value, unless the store prefers the value
	// it already has. The value that is associated with the tag
	// afterwards is returned, together with whether the lease of
	// the object it references is valid.
	//
	// If the store does not report which value is associated with
	// the tag (e.g., because it runs an older version), the
	// returned value has an unset reference. Use
	// SignedValue.IsSet() to check for this.
	UpdateTag(ctx context.Context, namespace TNamespace, key Key, value SignedValue, lease TLease) (kept SignedValue, complete bool, err error)
}

// UpdaterForTesting is an instantiated version of Updater, which may be
// used for generating mocks to be used by tests.
type UpdaterForTesting Updater[object.Namespace, any]
