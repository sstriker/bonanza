package jobserver

import (
	"cmp"
	"slices"
)

// allocate sets the number of tokens each of the actions should have.
// The order of the actions is not preserved.
//
// Actions first get the tokens of their floor, as far as they can use
// them. The remainder is divided equally, except that actions that need
// fewer than that leave the rest to the others. If all demands have
// been met, the remainder is divided as well, so that actions can start
// using them without having to wait. Actions may thus get more tokens
// than their floor if others don't use them.
//
// This takes O(tokens * len(members)) time, which is small for the
// number of processors and actions of a worker.
func allocate(tokens int, members []*member) {
	// If tokens can't be divided equally, let actions that already
	// have most of them keep them. This prevents tokens from being
	// moved back and forth.
	slices.SortStableFunc(members, func(a, b *member) int {
		return cmp.Compare(b.given, a.given)
	})
	for _, m := range members {
		m.target = min(m.floor, m.demand, tokens)
		tokens -= m.target
	}

	for _, limited := range []bool{true, false} {
		for ; tokens > 0; tokens-- {
			var best *member
			for _, m := range members {
				if (!limited || m.target < m.demand) && (best == nil || m.target < best.target) {
					best = m
				}
			}
			if best == nil {
				break
			}
			best.target++
		}
	}
}
