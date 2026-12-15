package evaluation

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
)

// SCRATCH (fanout-task-reuse study): measurement helpers and a
// prototype of a batch runner that keeps RecursiveComputers across
// task runs. Not for merging.

// GetKeyStateBreakdown returns the number of key states by tier and by
// how their value was obtained.
func (rc *RecursiveComputer[TReference, TMetadata]) GetKeyStateBreakdown() map[string]uint64 {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	out := map[string]uint64{}
	for _, ks := range rc.keys {
		tier := "none"
		if ks.tier >= 0 && rc.frontier != nil {
			tier = rc.frontier.tiers[ks.tier].Name
		}
		var category string
		switch vs := ks.valueState.(type) {
		case *variableDependenciesUploadedValueState[TReference, TMetadata]:
			switch {
			case vs.computed:
				category = "computed"
			case vs.deepStopSet != nil:
				category = "deephit"
			default:
				category = "cached"
			}
		case *noDependenciesUploadedValueState[TReference, TMetadata]:
			if vs.computed {
				category = "computed"
			} else {
				category = "cached"
			}
		case *waitingValueState[TReference, TMetadata]:
			category = "waiting"
		default:
			switch {
			case vs.isOverridden():
				category = "overridden"
			case vs.isEvaluated() && vs.getError() != nil:
				category = "failed"
			case vs.isEvaluated():
				category = "evaluated"
			default:
				category = "unfinished"
			}
		}
		out[tier+"/"+category]++
	}
	return out
}

// RetryWaitingKey causes a waiting key to be looked up again, without
// marking it as evaluated locally: the router decides again.
func (rc *RecursiveComputer[TReference, TMetadata]) RetryWaitingKey(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if _, ok := ks.valueState.(*waitingValueState[TReference, TMetadata]); !ok {
		return false
	}
	rc.waitingKeys.remove(ks)
	ks.valueState = initialValueState[TReference, TMetadata]{}
	rc.enqueueForEvaluation(ks)
	return true
}

// getNeededWaitingKeys returns the waiting keys on which the given
// keys are transitively blocked.
func (rc *RecursiveComputer[TReference, TMetadata]) getNeededWaitingKeys(roots []*KeyState[TReference, TMetadata]) []*KeyState[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	seen := map[*KeyState[TReference, TMetadata]]struct{}{}
	var needed []*KeyState[TReference, TMetadata]
	stack := slices.Clone(roots)
	for len(stack) > 0 {
		ks := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := seen[ks]; ok {
			continue
		}
		seen[ks] = struct{}{}
		if ks.valueState.isEvaluated() {
			continue
		}
		if _, ok := ks.valueState.(*waitingValueState[TReference, TMetadata]); ok {
			needed = append(needed, ks)
			continue
		}
		stack = append(stack, ks.blockedOnKeys...)
	}
	return needed
}

// checkCycles makes the next stall run the cycle detector.
func (rc *RecursiveComputer[TReference, TMetadata]) checkCycles() {
	rc.lock.Lock()
	rc.cycleCheck = true
	rc.stalled = false
	for _, ks := range rc.keys {
		ks.evaluationQueue.queuedKeysWait.Broadcast()
		ks.cacheLookupQueue.queuedKeysWait.Broadcast()
		break
	}
	rc.lock.Unlock()
}

// isQuiescent returns whether nothing is queued, being evaluated or
// being uploaded.
func (rc *RecursiveComputer[TReference, TMetadata]) isQuiescent() bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.evaluatableKeysCount == 0 && rc.evaluatingKeys.empty() && rc.evaluatedKeys.empty() && rc.uploadingKeys.empty()
}

// FanOutRunInfo describes one run of a batch.
type FanOutRunInfo struct {
	Units       int
	NeededKeys  int
	Failed      bool
	Seconds     float64
	KeysCreated uint64
	KeysAtEnd   uint64
	Session     int
}

type reuseSession[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	index  int
	rc     *RecursiveComputer[TReference, TMetadata]
	cancel context.CancelFunc
	// Per unit of a batch that ended with "needs these units": the
	// waiting keys that were reported.
	needed map[object.LocalReference][]*KeyState[TReference, TMetadata]

	errLock sync.Mutex
	err     error
}

// ReusingInProcessFanOutBatchRunner is a FanOutBatchRunner that keeps
// a RecursiveComputer per evaluator ("session") for the duration of
// the build, and runs batches in them.
type ReusingInProcessFanOutBatchRunner[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	NewRecursiveComputer func() (*RecursiveComputer[TReference, TMetadata], RecursiveComputerEvaluationQueues[TReference, TMetadata], error)
	UploadConcurrency    int
	// The number of sessions, and of buckets by route hash.
	Sessions int
	// If set, a batch runs in the session of its bucket, waiting
	// for it if needed. Otherwise it runs in any idle session.
	Affine bool
	// If set, the number of key states above which a session is
	// dropped before its next run.
	MaximumSessionKeys uint64
	NoRecheck          bool
	OnRun              func(info FanOutRunInfo)
	// Called when a session is dropped or closed.
	OnSessionEnd func(rc *RecursiveComputer[TReference, TMetadata])

	lock     sync.Mutex
	cond     *sync.Cond
	sessions []*reuseSession[TReference, TMetadata]
	busy     []bool
	Dropped  int
}

func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) acquire(bucket int) int {
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.cond == nil {
		r.cond = sync.NewCond(&r.lock)
		r.sessions = make([]*reuseSession[TReference, TMetadata], r.Sessions)
		r.busy = make([]bool, r.Sessions)
	}
	for {
		if r.Affine {
			if !r.busy[bucket] {
				r.busy[bucket] = true
				return bucket
			}
		} else {
			// Prefer the session of the bucket.
			if !r.busy[bucket] {
				r.busy[bucket] = true
				return bucket
			}
			for i := range r.busy {
				if !r.busy[i] {
					r.busy[i] = true
					return i
				}
			}
		}
		r.cond.Wait()
	}
}

func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) release(i int) {
	r.lock.Lock()
	r.busy[i] = false
	r.cond.Broadcast()
	r.lock.Unlock()
}

func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) newSession(index int) (*reuseSession[TReference, TMetadata], error) {
	rc, queues, err := r.NewRecursiveComputer()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &reuseSession[TReference, TMetadata]{
		index:  index,
		rc:     rc,
		cancel: cancel,
		needed: map[object.LocalReference][]*KeyState[TReference, TMetadata]{},
	}
	q := queues.(*simpleRecursiveComputerEvaluationQueues[TReference, TMetadata])
	for i := uint32(0); i < q.concurrency; i++ {
		go func() {
			for rc.ProcessNextEvaluatableKey(ctx, q.queue) {
			}
		}()
	}
	for i := 0; i < max(r.UploadConcurrency, 1); i++ {
		go func() {
			for {
				if shouldContinue, err := rc.ProcessNextUploadableKey(ctx); err != nil {
					if ctx.Err() == nil {
						s.errLock.Lock()
						s.err = err
						s.errLock.Unlock()
					}
					return
				} else if !shouldContinue {
					return
				}
			}
		}()
	}
	return s, nil
}

func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) endSession(s *reuseSession[TReference, TMetadata]) {
	if r.OnSessionEnd != nil {
		r.OnSessionEnd(s.rc)
	}
	s.rc.GracefullyStopUploading()
	s.cancel()
}

// Close ends all sessions.
func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) Close() {
	r.lock.Lock()
	defer r.lock.Unlock()
	for i, s := range r.sessions {
		if s != nil {
			r.endSession(s)
			r.sessions[i] = nil
		}
	}
}

// RunBatch evaluates a batch of units in a session.
func (r *ReusingInProcessFanOutBatchRunner[TReference, TMetadata]) RunBatch(ctx context.Context, batch FanOutBatch[TReference]) (FanOutBatchResult[TReference], error) {
	var bucket int
	// Determine the bucket from the first key, which requires a
	// RecursiveComputer to compute its reference. Use a session
	// independent computation instead.
	firstReference, err := model_core.ComputeTopLevelMessageReference(batch.Keys[0], object.SHA256V1ReferenceFormat)
	if err != nil {
		return FanOutBatchResult[TReference]{}, err
	}
	bucket = int(GetRouteHash(firstReference) % uint64(r.Sessions))
	index := r.acquire(bucket)
	defer r.release(index)
	start := time.Now()

	s := r.sessions[index]
	if s != nil && r.MaximumSessionKeys > 0 && s.rc.GetStatistics().Keys > r.MaximumSessionKeys {
		r.endSession(s)
		r.lock.Lock()
		r.Dropped++
		r.lock.Unlock()
		s = nil
	}
	if s == nil {
		s, err = r.newSession(index)
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		r.sessions[index] = s
	}
	rc := s.rc
	keysBefore := rc.GetStatistics().Keys

	localKeys := make(map[object.LocalReference]struct{}, len(batch.LocalKeys)+len(batch.Keys))
	for keyReference := range batch.LocalKeys {
		localKeys[keyReference] = struct{}{}
	}
	// The router must be in place before the keys of the batch are
	// created, as they are queued upon creation.
	var roots []*KeyState[TReference, TMetadata]
	for _, key := range batch.Keys {
		keyReference, err := model_core.ComputeTopLevelMessageReference(key, object.SHA256V1ReferenceFormat)
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		localKeys[keyReference] = struct{}{}
	}
	rc.BeginRun(!r.NoRecheck)
	rc.SetFanOutRouter(NewLocalKeysFanOutRouter(localKeys))
	retry := map[*KeyState[TReference, TMetadata]]struct{}{}
	for _, key := range batch.Keys {
		ks, err := rc.GetOrCreateKeyState(key)
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		rc.EvaluateLocally(ks)
		rc.Demand(ks)
		roots = append(roots, ks)
		retry[ks] = struct{}{}
		for _, ksNeeded := range s.needed[ks.keyReference] {
			retry[ksNeeded] = struct{}{}
		}
		delete(s.needed, ks.keyReference)
	}
	for ks := range retry {
		rc.RetryWaitingKey(ks)
	}
	failedKeys := getFailedKeyErrors(batch.FailedKeys)

	var result FanOutBatchResult[TReference]
evaluation:
	for {
		stalled := false
		for _, ks := range roots {
			err := rc.WaitForEvaluation(ctx, ks)
			if err == nil {
				continue
			}
			if errors.Is(err, ErrStalled) {
				stalled = true
				break
			}
			if ctx.Err() != nil {
				return FanOutBatchResult[TReference]{}, err
			}
			result.Failure = NestedError[TReference, TMetadata]{KeyState: ks, Err: err}
			break evaluation
		}
		if !stalled {
			break
		}
		needed := rc.getNeededWaitingKeys(roots)
		resumed := false
		for _, ksWaiting := range needed {
			if err, ok := failedKeys[ksWaiting.keyReference]; ok {
				rc.FailWaitingKey(ksWaiting, err)
				resumed = true
			} else if _, ok := localKeys[ksWaiting.keyReference]; ok {
				rc.ResumeWaitingKey(ksWaiting)
				resumed = true
			}
		}
		if resumed {
			continue
		}
		if len(needed) == 0 {
			// The stall was observed before the keys queued
			// above were picked up. Check again.
			if rc.IsStalled() {
				allEvaluated := true
				rc.lock.RLock()
				for _, ks := range roots {
					if !ks.valueState.isEvaluated() {
						allEvaluated = false
					}
				}
				rc.lock.RUnlock()
				if !allEvaluated {
					// Blocked without waiting on a unit:
					// let the cycle detector look.
					rc.checkCycles()
				}
			}
			time.Sleep(100 * time.Microsecond)
			continue
		}
		slices.SortFunc(needed, func(a, b *KeyState[TReference, TMetadata]) int {
			return compareKeyReferences(a.keyReference, b.keyReference)
		})
		neededKeys := make([]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], 0, len(needed))
		for _, ksWaiting := range needed {
			key, err := ksWaiting.keyMessageFetcher.getAny(ctx, rc)
			if err != nil {
				return FanOutBatchResult[TReference]{}, err
			}
			neededKeys = append(neededKeys, key)
		}
		result.NeededKeys = neededKeys
		rc.lock.RLock()
		for _, ks := range roots {
			if !ks.valueState.isEvaluated() {
				s.needed[ks.keyReference] = needed
			}
		}
		rc.lock.RUnlock()
		break
	}

	// Wait for everything that was started to finish, and for
	// results to be uploaded, before reporting.
	for !rc.isQuiescent() {
		s.errLock.Lock()
		err := s.err
		s.errLock.Unlock()
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		select {
		case <-ctx.Done():
			return FanOutBatchResult[TReference]{}, ctx.Err()
		case <-time.After(200 * time.Microsecond):
		}
	}

	if r.OnRun != nil {
		keysAfter := rc.GetStatistics().Keys
		r.OnRun(FanOutRunInfo{
			Units:       len(batch.Keys),
			NeededKeys:  len(result.NeededKeys),
			Failed:      result.Failure != nil,
			Seconds:     time.Since(start).Seconds(),
			KeysCreated: keysAfter - keysBefore,
			KeysAtEnd:   keysAfter,
			Session:     index,
		})
	}
	return result, nil
}

// BeginRun starts a new run of a session: keys that earlier runs
// evaluated locally are no longer local, and keys that are suspended
// look up the cache again before they are evaluated.
func (rc *RecursiveComputer[TReference, TMetadata]) BeginRun(recheck bool) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	rc.run++
	rc.sessionMode = true
	rc.noRecheck = !recheck
	rc.parkLeftovers = recheck
	rc.cycleCheck = false
}

// demandLocked marks a key as needed by the current run. State of
// earlier runs below it becomes active: parked keys are queued, and
// units that waited are looked up again.
func (rc *RecursiveComputer[TReference, TMetadata]) demandLocked(ksRoot *KeyState[TReference, TMetadata]) {
	stack := []*KeyState[TReference, TMetadata]{ksRoot}
	for len(stack) > 0 {
		ks := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if ks.valueState.isEvaluated() || ks.demandRun == rc.run {
			continue
		}
		ks.demandRun = rc.run
		if ks.parked {
			ks.parked = false
			rc.enqueueForEvaluation(ks)
			continue
		}
		if _, ok := ks.valueState.(*waitingValueState[TReference, TMetadata]); ok {
			if ks.blockedRun != rc.run {
				rc.waitingKeys.remove(ks)
				ks.valueState = initialValueState[TReference, TMetadata]{}
				rc.enqueueForEvaluation(ks)
			}
			continue
		}
		if ks.blockedCount > 0 {
			stack = append(stack, ks.blockedOnKeys...)
		}
	}
}

// Demand marks a key as needed by the current run.
func (rc *RecursiveComputer[TReference, TMetadata]) Demand(ks *KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	rc.demandLocked(ks)
	rc.lock.Unlock()
}
