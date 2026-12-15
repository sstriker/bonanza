package evaluation

import (
	"math/rand/v2"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// TestFanOutCoordinatorBreakCycles checks that a single call breaks
// all cycles between waiting tasks, for random graphs of tasks that
// wait in groups.
func TestFanOutCoordinatorBreakCycles(t *testing.T) {
	type task = fanOutTask[object.LocalReference, model_core.ReferenceMetadata]
	type group = fanOutWaitGroup[object.LocalReference, model_core.ReferenceMetadata]
	waitingOn := func(tCurrent *task) map[*task]struct{} {
		if tCurrent.state != fanOutTaskWaiting || tCurrent.group == nil {
			return nil
		}
		return tCurrent.group.waitingOn
	}
	hasCycle := func(tasks []*task) bool {
		state := map[*task]int{}
		var visit func(*task) bool
		visit = func(tCurrent *task) bool {
			state[tCurrent] = 1
			for tNext := range waitingOn(tCurrent) {
				if state[tNext] == 1 || (state[tNext] == 0 && visit(tNext)) {
					return true
				}
			}
			state[tCurrent] = 2
			return false
		}
		for _, tStart := range tasks {
			if state[tStart] == 0 && visit(tStart) {
				return true
			}
		}
		return false
	}
	for seed := uint64(0); seed < 100; seed++ {
		r := rand.New(rand.NewPCG(seed, 0))
		c := &FanOutCoordinator[object.LocalReference, model_core.ReferenceMetadata]{
			tasks: map[object.LocalReference]*task{},
		}
		tasks := make([]*task, 30)
		for i := range tasks {
			keyReference := object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000000", uint32(i+1), 0, 0, 0)
			tasks[i] = &task{keyReference: keyReference, state: fanOutTaskWaiting}
			c.tasks[keyReference] = tasks[i]
		}
		// Place the tasks in groups of one to three tasks.
		var groups []*group
		for i := 0; i < len(tasks); {
			n := min(1+r.IntN(3), len(tasks)-i)
			g := &group{
				tasks:      tasks[i : i+n],
				waitingOn:  map[*task]struct{}{},
				localKeys:  map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{},
				failedKeys: map[object.LocalReference]FanOutFailedKey[object.LocalReference]{},
			}
			for _, tMember := range g.tasks {
				tMember.group = g
			}
			groups = append(groups, g)
			i += n
		}
		for range 30 {
			g, tNeeded := groups[r.IntN(len(groups))], tasks[r.IntN(len(tasks))]
			if _, ok := g.waitingOn[tNeeded]; !ok {
				g.waitingOn[tNeeded] = struct{}{}
				tNeeded.dependents = append(tNeeded.dependents, g)
			}
		}
		require.Equal(t, hasCycle(tasks), c.breakCycles(), "seed %d", seed)
		require.False(t, hasCycle(tasks), "seed %d", seed)
		require.False(t, c.breakCycles(), "seed %d", seed)
		// Tasks that no longer wait are ready.
		for _, tTask := range c.ready {
			require.Nil(t, tTask.group)
			require.Equal(t, fanOutTaskQueued, tTask.state)
		}
	}
}
