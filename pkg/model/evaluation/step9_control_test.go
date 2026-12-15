package evaluation_test

import (
	"context"
	"os"
	"testing"
	"time"
)

// Off-only control of step 9: a cold build, then a no-op build, over
// the graph of BONANZA_STEP9_GRAPH. It only uses parts of the harness
// that exist before fan-out, so that it can run on both sides.
func TestStep9OffControl(t *testing.T) {
	path := os.Getenv("BONANZA_STEP9_GRAPH")
	if path == "" {
		t.Skip("BONANZA_STEP9_GRAPH is not set")
	}
	ctx := context.Background()
	g := loadStep9Graph(t, path)
	functions, overrides := g.functions()
	root := g.keyNumber(0)
	h := newCacheTestHarness(t)
	h.frontier = step9Frontier
	h.probeName = "probe"
	start := time.Now()
	value, evaluations := h.build(ctx, t, functions, overrides, root)
	wall := time.Since(start)
	completions := 0
	for _, n := range evaluations {
		completions += n
	}
	resolves, found, writes := h.storage.tagResolves, h.storage.tagResolvesFound, len(h.storage.getWrites())
	h.probeName = "probe-noop"
	_, noOpEvaluations := h.build(ctx, t, functions, overrides, root)
	t.Logf("CONTROL value=%d evaluate_calls=%d resolves=%d resolves_found=%d tag_writes=%d wall=%.1fs noop_resolves=%d noop_found=%d noop_evaluations=%d",
		value, completions, resolves, found, writes, wall.Seconds(),
		h.storage.tagResolves-resolves, h.storage.tagResolvesFound-found, len(noOpEvaluations))
}
