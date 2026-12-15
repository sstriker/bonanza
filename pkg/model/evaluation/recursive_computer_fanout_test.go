package evaluation_test

import (
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Keys of the graph used by the fan-out tests. Keys 1 and 2 are
// overridden. L1 and L2 are units in the "low" tier, H is a unit in the
// "high" tier, and M and the roots are not units.
const (
	fanOutTestL1    = cacheTestFrontierKeyBase + 1
	fanOutTestL2    = cacheTestFrontierKeyBase + 2
	fanOutTestM     = 50
	fanOutTestH     = cacheTestDeepFrontierKeyBase + 1
	fanOutTestRoot  = 100
	fanOutTestRoot2 = 101
)

func fanOutTestFunctions() map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v += vDependency
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		fanOutTestL1:    sum(10, 1),
		fanOutTestL2:    sum(20, 2),
		fanOutTestM:     sum(1, fanOutTestL1),
		fanOutTestH:     sum(100, fanOutTestM, fanOutTestL2),
		fanOutTestRoot:  sum(1000, fanOutTestH),
		fanOutTestRoot2: sum(2000, fanOutTestH),
	}
}

// fanOutTestRouter delegates a fixed set of keys.
type fanOutTestRouter map[object.LocalReference]bool

func (r fanOutTestRouter) ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool {
	return r[keyReference]
}

func TestRecursiveComputerOutcomesStopAtUnits(t *testing.T) {
	// With a frontier, the outcomes of a build stop at units, so
	// that they do not depend on how a unit was obtained
	// (fanout-design.md §3.2, item 4).
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}
	outcomesCount := map[bool]int{}
	for _, withFrontier := range []bool{false, true} {
		h := newCacheTestHarness(t)
		if withFrontier {
			h.frontier = fanOutTestFrontier
		}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			rootKeyState, err := rc.GetOrCreateKeyState(cacheTestKey(fanOutTestRoot))
			require.NoError(t, err)
			outcomes, err := rc.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{rootKeyState})
			require.NoError(t, err)
			outcomesCount[withFrontier] = len(outcomes.Message)
			outcomes.Discard()
		}
		h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)
	}
	// The root and H, but nothing below H.
	require.Equal(t, 2, outcomesCount[true])
	require.Greater(t, outcomesCount[false], outcomesCount[true])
}

func TestRecursiveComputerWaitingKeys(t *testing.T) {
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}

	t.Run("Resume", func(t *testing.T) {
		// H is evaluated by another builder. The build stalls
		// instead of reporting a cycle, and completes once H
		// has been evaluated and the key is resumed.
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		b := h.startBuild(t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		require.Equal(t, model_evaluation.ErrStalled, b.evaluate(ctx))
		require.True(t, b.recursiveComputer.IsStalled())
		waitingKeys := b.recursiveComputer.GetWaitingKeys()
		require.Len(t, waitingKeys, 1)
		require.Equal(t, uint64(1), b.recursiveComputer.GetStatistics().WaitingKeys)
		require.Equal(t, map[uint32]int{fanOutTestRoot: 1}, b.computer.evaluations)

		// Another builder evaluates H.
		h.fanOutRouter = nil
		_, childEvaluations := h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestH)
		require.NotZero(t, childEvaluations[fanOutTestH])

		b.recursiveComputer.ResumeWaitingKey(waitingKeys[0])
		require.NoError(t, b.evaluate(ctx))
		value, evaluations := b.finish(ctx, t)
		require.Equal(t, uint32(1000+100+(1+10+1)+(20+2)), value)
		require.Equal(t, map[uint32]int{fanOutTestRoot: 2}, evaluations)
	})

	t.Run("Fail", func(t *testing.T) {
		// The other builder failed to evaluate H. The failure
		// propagates to the keys that depend on it.
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		b := h.startBuild(t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		require.Equal(t, model_evaluation.ErrStalled, b.evaluate(ctx))
		waitingKeys := b.recursiveComputer.GetWaitingKeys()
		require.Len(t, waitingKeys, 1)

		b.recursiveComputer.FailWaitingKey(waitingKeys[0], status.Error(codes.Internal, "Child failed"))
		require.ErrorContains(t, b.evaluate(ctx), "Child failed")
	})

	t.Run("CycleWhileWaiting", func(t *testing.T) {
		// While H is waiting, a key that depends on a cycle,
		// and not on H, is still reported as cyclic. Only the
		// keys that depend on H report that evaluation is
		// stalled, and only H is needed by the root.
		const keyC1, keyC2 = 200, 201
		functions := fanOutTestFunctions()
		functions[keyC1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyC2)
		}
		functions[keyC2] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyC1)
		}
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		b := h.startBuild(t, functions, overrides, fanOutTestRoot)
		require.Equal(t, model_evaluation.ErrStalled, b.evaluate(ctx))

		rc := b.recursiveComputer
		waitForEvaluation := func(ks *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) error {
			return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				b.queues.ProcessAllEvaluatableKeys(dependenciesGroup, rc)
				return rc.WaitForEvaluation(ctx, ks)
			})
		}
		ksC1, err := rc.GetOrCreateKeyState(cacheTestKey(keyC1))
		require.NoError(t, err)
		require.ErrorContains(t, waitForEvaluation(ksC1), "cyclic dependency detected")
		require.Empty(t, rc.GetWaitingKeysReachableFrom([]*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksC1}))

		ksRoot, err := rc.GetOrCreateKeyState(cacheTestKey(fanOutTestRoot))
		require.NoError(t, err)
		require.Equal(t, model_evaluation.ErrStalled, waitForEvaluation(ksRoot))
		require.Equal(t, rc.GetWaitingKeys(), rc.GetWaitingKeysReachableFrom([]*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksRoot}))
		require.Len(t, rc.GetWaitingKeys(), 1)
	})

	t.Run("NotDelegatedWithoutDeepEntries", func(t *testing.T) {
		// Units are only delegated if their tier has deep
		// entries, as a parent could otherwise not find the
		// result (fanout-design-review.md, D5). S is part of
		// the "source" tier, which has none.
		const keyS = cacheTestSourceKeyBase + 1
		functions := fanOutTestFunctions()
		functions[keyS] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(1)
			return v + 5, ok
		}
		functions[fanOutTestL1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(keyS)
			return v + 10, ok
		}
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(keyS): true}
		value, evaluations := h.build(ctx, t, functions, overrides, fanOutTestRoot)
		require.Equal(t, uint32(1000+100+(1+10+5+1)+(20+2)), value)
		require.NotZero(t, evaluations[keyS])
	})
}

func TestRecursiveComputerRuns(t *testing.T) {
	// A RecursiveComputer that is kept across task runs
	// (fanout_run.go) leaves the state of earlier runs alone until
	// the current run needs it.
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}
	type keyState = model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]

	newSession := func(t *testing.T, h *cacheTestHarness, router model_evaluation.FanOutRouter) (*cacheTestComputer, *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], func(requested ...uint32) []*keyState, func(ks *keyState) error) {
		computer := &cacheTestComputer{
			functions:   fanOutTestFunctions(),
			evaluations: map[uint32]int{},
		}
		rc, queues := h.newRecursiveComputer(t, computer, overrides)
		rc.SetFanOutRouter(router)
		beginRun := func(requested ...uint32) []*keyState {
			rc.BeginRun()
			var keyStates []*keyState
			for _, n := range requested {
				ks, err := rc.GetOrCreateKeyState(cacheTestKey(n))
				require.NoError(t, err)
				rc.EvaluateLocally(ks)
				keyStates = append(keyStates, ks)
			}
			rc.Demand(keyStates)
			return keyStates
		}
		wait := func(ks *keyState) error {
			return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				queues.ProcessAllEvaluatableKeys(dependenciesGroup, rc)
				return rc.WaitForEvaluation(ctx, ks)
			})
		}
		return computer, rc, beginRun, wait
	}

	t.Run("LeftoverWorkIsParked", func(t *testing.T) {
		// Run 1 needs M, which depends on L1, which is
		// delegated. Run 2 evaluates L1. M is no longer blocked,
		// but run 2 does not need it, so it is parked instead of
		// evaluated. Run 3 needs M, and evaluates it.
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		computer, rc, beginRun, wait := newSession(t, h, model_evaluation.NewLocalKeysFanOutRouter(nil))

		ksM := beginRun(fanOutTestM)[0]
		require.Equal(t, model_evaluation.ErrStalled, wait(ksM))

		ksL1 := beginRun(fanOutTestL1)[0]
		require.NoError(t, wait(ksL1))
		require.Equal(t, 1, computer.evaluations[fanOutTestM])
		require.Equal(t, uint64(1), rc.GetStatistics().ParkedKeys)

		beginRun(fanOutTestM)
		require.NoError(t, wait(ksM))
		require.Equal(t, 2, computer.evaluations[fanOutTestM])
		require.Zero(t, rc.GetStatistics().ParkedKeys)
	})

	t.Run("LocalityIsPerRun", func(t *testing.T) {
		// Run 1 evaluates H locally, which depends on L1 (through
		// M) and L2, which are delegated. Another builder then
		// evaluates them. Run 2 needs the root, which depends on
		// H. L1 and L2 are looked up again and found. H is no
		// longer local, and as its function was suspended in
		// run 1, it is looked up again, and delegated instead of
		// computed.
		h := newCacheTestHarness(t)
		h.frontier = fanOutTestFrontier
		computer, rc, beginRun, wait := newSession(t, h, model_evaluation.NewLocalKeysFanOutRouter(nil))

		ksH := beginRun(fanOutTestH)[0]
		require.Equal(t, model_evaluation.ErrStalled, wait(ksH))
		require.Equal(t, 1, computer.evaluations[fanOutTestH])

		for _, n := range []uint32{fanOutTestL1, fanOutTestL2} {
			_, childEvaluations := h.build(ctx, t, fanOutTestFunctions(), overrides, n)
			require.NotZero(t, childEvaluations[n])
		}

		ksRoot := beginRun(fanOutTestRoot)[0]
		require.Equal(t, model_evaluation.ErrStalled, wait(ksRoot))
		require.Zero(t, computer.evaluations[fanOutTestL1])
		require.Zero(t, computer.evaluations[fanOutTestL2])
		require.Equal(t, 1, computer.evaluations[fanOutTestH])
		require.Equal(t, []*keyState{ksH}, rc.GetWaitingKeysReachableFrom([]*keyState{ksRoot}))
	})
}

func TestRecursiveComputerQuiescenceAcrossRuns(t *testing.T) {
	// A RecursiveComputer that is kept across task runs uploads
	// continuously. At the end of every run, WaitForQuiescence()
	// waits for everything the run evaluated to be uploaded, and
	// can be called again in the next run.
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}
	type keyState = model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]

	h := newCacheTestHarness(t)
	h.frontier = fanOutTestFrontier
	computer := &cacheTestComputer{
		functions:   fanOutTestFunctions(),
		evaluations: map[uint32]int{},
	}
	rc, queues := h.newRecursiveComputer(t, computer, overrides)
	rc.SetFanOutRouter(model_evaluation.NewLocalKeysFanOutRouter(nil))

	uploadErr := make(chan error, 1)
	go func() {
		for {
			if shouldContinue, err := rc.ProcessNextUploadableKey(ctx); err != nil || !shouldContinue {
				uploadErr <- err
				return
			}
		}
	}()

	run := func(n uint32) error {
		rc.BeginRun()
		ks, err := rc.GetOrCreateKeyState(cacheTestKey(n))
		require.NoError(t, err)
		rc.EvaluateLocally(ks)
		rc.Demand([]*keyState{ks})
		return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, rc)
			if err := rc.WaitForSettled(ctx, ks); err != nil {
				return err
			}
			return rc.WaitForQuiescence(ctx)
		})
	}

	require.Equal(t, model_evaluation.ErrStalled, run(fanOutTestM))
	require.NoError(t, rc.WaitForQuiescence(ctx))

	writes := len(h.storage.getWrites())
	require.NoError(t, run(fanOutTestL1))
	statistics := rc.GetStatistics()
	require.Zero(t, statistics.EvaluatedKeys)
	require.Equal(t, uint64(1), statistics.ParkedKeys)
	require.Greater(t, len(h.storage.getWrites()), writes)

	writes = len(h.storage.getWrites())
	require.NoError(t, run(fanOutTestM))
	require.Zero(t, rc.GetStatistics().EvaluatedKeys)
	require.Greater(t, len(h.storage.getWrites()), writes)

	rc.GracefullyStopUploading()
	require.NoError(t, <-uploadErr)
}

func TestFanOutSessions(t *testing.T) {
	// Task runs performed by an InProcessFanOutBatchRunner with
	// sessions only keep a session if the run ended successfully
	// (rule S5 of fanout_session.go).
	overrides := map[uint32]uint32{1: 1, 2: 2}
	h := newCacheTestHarness(t)
	h.frontier = fanOutTestFrontier
	computer := &cacheTestComputer{
		functions:   fanOutTestFunctions(),
		evaluations: map[uint32]int{},
	}
	runner := &model_evaluation.InProcessFanOutBatchRunner[object.LocalReference, model_core.ReferenceMetadata]{
		NewRecursiveComputer: func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], error) {
			rc, queues := h.newRecursiveComputer(t, computer, overrides)
			return rc, queues, nil
		},
		UploadConcurrency: 1,
		Sessions:          1,
	}
	defer runner.Close()
	batch := func(n uint32) model_evaluation.FanOutBatch[object.LocalReference] {
		return model_evaluation.FanOutBatch[object.LocalReference]{
			Keys: []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{cacheTestKey(n)},
		}
	}

	t.Run("Kept", func(t *testing.T) {
		// H needs L1 (through M) and L2, which are delegated.
		// The session is kept, and the next run evaluates L1.
		result, err := runner.RunBatch(context.Background(), batch(fanOutTestH))
		require.NoError(t, err)
		require.Nil(t, result.Failure)
		require.Len(t, result.NeededKeys, 2)

		result, err = runner.RunBatch(context.Background(), batch(fanOutTestL1))
		require.NoError(t, err)
		require.Nil(t, result.Failure)
		require.Empty(t, result.NeededKeys)
		statistics := runner.GetSessionStatistics()
		require.Equal(t, uint64(1), statistics.Created)
		require.Equal(t, uint64(2), statistics.Runs)
	})

	t.Run("DroppedOnFailedUnit", func(t *testing.T) {
		// A run that is given a unit that failed elsewhere
		// drops its session, so that the failure is not
		// replayed to later runs.
		b := batch(fanOutTestH)
		b.FailedKeys = map[object.LocalReference]model_evaluation.FanOutFailedKey[object.LocalReference]{
			cacheTestKeyReference(fanOutTestL2): {
				Key: cacheTestKey(fanOutTestL2),
				Err: status.Error(codes.Internal, "L2 failed elsewhere"),
			},
		}
		result, err := runner.RunBatch(context.Background(), b)
		require.NoError(t, err)
		require.ErrorContains(t, result.Failure, "L2 failed elsewhere")
		require.Equal(t, uint64(1), runner.GetSessionStatistics().DroppedRun)

		result, err = runner.RunBatch(context.Background(), batch(fanOutTestL2))
		require.NoError(t, err)
		require.Nil(t, result.Failure)
		require.Equal(t, uint64(2), runner.GetSessionStatistics().Created)
	})

	t.Run("DroppedOnCancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := runner.RunBatch(ctx, batch(fanOutTestRoot))
		require.Error(t, err)

		_, err = runner.RunBatch(context.Background(), batch(fanOutTestM))
		require.NoError(t, err)
		require.Equal(t, uint64(3), runner.GetSessionStatistics().Created)
	})
}
