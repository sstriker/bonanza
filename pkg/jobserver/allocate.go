package jobserver

import (
	"cmp"
	"slices"
)

// client describes how many tokens an action has, for the purpose of
// computing how many it should have.
type client struct {
	// Number of tokens the action has been given.
	given int
	// Number of tokens the action can put to use. Actions that have
	// tokens left don't benefit from getting many more of them.
	demand int
}

// allocate determines how many tokens each of the actions should have.
//
// Tokens are divided equally, except that actions that need fewer than
// that leave the rest to the others. If all demands have been met, the
// remainder is divided as well, so that actions can start using them
// without having to wait.
func allocate(tokens int, clients []client) []int {
	targets := make([]int, len(clients))
	if len(clients) == 0 {
		return targets
	}

	// If tokens can't be divided equally, let actions that already
	// have most of them keep them. This prevents tokens from being
	// moved back and forth.
	order := make([]int, len(clients))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(clients[b].given, clients[a].given)
	})

	for _, limited := range []bool{true, false} {
		for ; tokens > 0; tokens-- {
			best := -1
			for _, i := range order {
				if (!limited || targets[i] < clients[i].demand) && (best < 0 || targets[i] < targets[best]) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			targets[best]++
		}
	}
	return targets
}
