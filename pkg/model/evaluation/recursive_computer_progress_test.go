package evaluation_test

import (
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// TestRecursiveComputerProgressWhileEvaluating calls GetProgress()
// continuously while keys are evaluated and uploaded. Under the race
// detector, this checks that GetProgress() does not read state that
// other goroutines update after it has released the lock.
func TestRecursiveComputerProgressWhileEvaluating(t *testing.T) {
	ctx := context.Background()
	const keysCount = 2000
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(1); i <= keysCount; i++ {
		functions[100+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(1)
			if i > 1 {
				vPrevious, okPrevious := get(100 + i - 1)
				v += vPrevious
				ok = ok && okPrevious
			}
			return v % 1000003, ok
		}
	}

	h := newCacheTestHarness(t)
	done := make(chan struct{})
	stopped := make(chan struct{})
	h.started = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		go func() {
			defer close(stopped)
			for {
				select {
				case <-done:
					return
				default:
				}
				progress, err := rc.GetProgress(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				progress.Discard()
			}
		}()
	}
	value, _ := h.build(ctx, t, functions, map[uint32]uint32{1: 1}, 100+keysCount)
	close(done)
	<-stopped
	require.Equal(t, uint32(keysCount), value)
}
