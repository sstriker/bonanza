package buildersim

// CachePolicy describes which cache entries builders write, and which
// ones they look up. It corresponds to the configuration of
// bonanza_builder and the computer it uses.
//
// The zero value is the abstract model of graphanalysis.BuildReplayer,
// which is also how builders behaved before they started to limit the
// entries they write: every graphlet and every value is written.
type CachePolicy struct {
	// The minimum height that graphlets need to have to be written,
	// if there is no other reason to do so
	// (minimum_cached_graphlet_height). Graphlets of keys at the top
	// level of the results are always written.
	MinimumGraphletHeight uint32

	// Whether builders neither write nor look up the values of keys
	// that are lookups, as decided by the isLookup function provided
	// to NewBuild().
	Lookups bool

	// Whether builders write the graphlets of keys that turned out to
	// be needed (the feedback mechanism): if the cache contains a
	// graphlet of a key, but it cannot be reused, the graphlets of
	// the key and its direct dependencies are written regardless of
	// their height, and so are those of the keys hoisted from these
	// graphlets, transitively.
	Feedback bool
}
