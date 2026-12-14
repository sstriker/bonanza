package remoteexecution

import (
	"context"
)

type affinityKeyContextKey struct{}

// ContextWithAffinityKey returns a context that causes Client.RunAction()
// to attach an affinity key to the ExecuteRequest that it sends to the
// scheduler. Requests carrying the same affinity key express a
// preference to run on the same worker.
//
// The affinity key is a scheduling hint only. It is sent to the
// scheduler in plaintext, is not part of the encrypted action, and has
// no effect on the outcome of the action or on in-flight
// deduplication. It should therefore be derived from a hash of
// non-sensitive data.
//
// Callers must not make the affinity key part of any cached or stored
// data (e.g., evaluation keys or values), as that would cause such
// data to depend on scheduling preferences.
func ContextWithAffinityKey(ctx context.Context, affinityKey []byte) context.Context {
	if len(affinityKey) == 0 {
		return ctx
	}
	return context.WithValue(ctx, affinityKeyContextKey{}, affinityKey)
}

// AffinityKeyFromContext returns the affinity key that was attached to
// a context using ContextWithAffinityKey(), or nil if none was set.
func AffinityKeyFromContext(ctx context.Context) []byte {
	affinityKey, _ := ctx.Value(affinityKeyContextKey{}).([]byte)
	return affinityKey
}
