package jobserver

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllocate(t *testing.T) {
	const all = math.MaxInt

	for name, test := range map[string]struct {
		tokens  int
		clients []client
		targets []int
	}{
		"NoActions":     {15, nil, []int{}},
		"NoTokens":      {0, []client{{3, all}, {0, all}}, []int{0, 0}},
		"SingleBusy":    {15, []client{{4, all}}, []int{15}},
		"SingleIdle":    {15, []client{{15, 1}}, []int{15}},
		"EqualShares":   {14, []client{{14, all}, {0, all}}, []int{7, 7}},
		"IdleKeepsOne":  {14, []client{{7, all}, {7, 1}}, []int{13, 1}},
		"FewTokens":     {2, []client{{0, all}, {1, all}, {0, all}, {1, all}}, []int{0, 1, 0, 1}},
		"RemainderKept": {15, []client{{7, all}, {8, all}}, []int{7, 8}},
		"SpareTokens":   {14, []client{{7, 5}, {7, 1}}, []int{7, 7}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.targets, allocate(test.tokens, test.clients))
		})
	}
}
