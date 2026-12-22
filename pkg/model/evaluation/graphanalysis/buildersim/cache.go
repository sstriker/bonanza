package buildersim

import (
	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// Cache describes the entries that the cache contains after a sequence
// of builds has been performed.
//
// Like graphanalysis.BuildReplayer, it assumes that the cache contains
// the entries that the last build would have written if it had to
// compute all of its keys, as entries written by earlier builds remain
// usable for keys whose dependencies did not change. In addition, it
// tracks the keys whose graphlets the feedback mechanism caused to be
// written. As builders write these whenever such keys are evaluated
// again, the cache is assumed to contain them in every subsequent
// build.
//
// The zero value corresponds to an empty cache. Values of Cache are
// immutable.
type Cache struct {
	// The last build that was performed, or nil if the cache is
	// empty.
	build *Build
	// Keys of the last build whose graphlets the cache contains.
	graphlets map[graphanalysis.Key]struct{}
	// Keys whose graphlets the feedback mechanism has caused to be
	// written by any of the builds.
	feedbackKeys map[graphanalysis.Key]struct{}
}

// hasGraphlet returns whether the cache contains the graphlet of a key
// of the last build.
func (c *Cache) hasGraphlet(key graphanalysis.Key) bool {
	_, ok := c.graphlets[key]
	return ok
}
