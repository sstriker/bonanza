package object

import (
	"time"
)

// LeaseCutoffs contains the points in time against which storage
// servers compare leases of objects.
type LeaseCutoffs struct {
	// Watermark is the point in time at or after which all data
	// written to storage is still present. Leases below it are
	// expired.
	Watermark time.Time

	// Completeness is the point in time below which leases may
	// expire while clients are still reading the objects. Graphs
	// using such leases are reported as being incomplete, causing
	// clients to wait for the leases to be renewed. It is never
	// below the watermark.
	Completeness time.Time

	// Renewal is the point in time below which leases should be
	// renewed proactively, because the objects are at risk of being
	// overwritten in the near future. There is no need for clients
	// to wait for this. It is never below the completeness cutoff.
	Renewal time.Time
}

// RaiseTo returns a copy of the cutoffs, in which all of the cutoffs
// are at or above a provided watermark.
//
// Objects may reference objects stored by other storage servers. The
// cutoffs computed by a storage server based on its own data therefore
// need to be raised to the highest watermark of the cluster.
func (lc LeaseCutoffs) RaiseTo(watermark time.Time) LeaseCutoffs {
	for _, cutoff := range []*time.Time{&lc.Watermark, &lc.Completeness, &lc.Renewal} {
		if cutoff.Before(watermark) {
			*cutoff = watermark
		}
	}
	return lc
}
