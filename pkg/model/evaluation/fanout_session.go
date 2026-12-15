package evaluation

import (
	"context"
	"errors"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
)

// PROTOTYPE: evaluation sessions (docs/fanout-task-reuse.md on
// sstriker/20261215-fanout-task-reuse-design, §3.1 and §6.2, step 4).
//
// An InProcessFanOutBatchRunner with sessions keeps one
// RecursiveComputer per evaluator for the duration of the build, and
// performs task runs in them (see fanout_run.go for the rules within a
// RecursiveComputer). A session is soft state: nothing refers to it,
// and dropping it at any point only means that the next run starts
// from storage, as a run without sessions does. The runner:
//
//   - runs at most one batch per session at a time, preferring the
//     session of the batch's route hash, and otherwise any idle one;
//   - reports the units on which the batch's own keys depend (S4,
//     through runFanOutBatch()), not every waiting key of the session;
//   - only keeps a session after a run that ended quiescent: everything
//     that was evaluated is uploaded and its tags are written (S5). A
//     run that failed, was cancelled, was given units that failed
//     elsewhere, or ended with an error drops the session, so that
//     failures are never replayed from memory;
//   - drops a session that holds more key states than the budget at
//     the end of a run.

// FanOutSessionStatistics contains counters on the evaluation
// sessions of an InProcessFanOutBatchRunner.
type FanOutSessionStatistics struct {
	// The number of sessions that were created.
	Created uint64
	// The number of sessions that were dropped before the end of
	// the build, because they exceeded the budget, or because a
	// run did not end in a state in which the session can be kept.
	DroppedBudget uint64
	DroppedRun    uint64
	// The number of runs performed in sessions.
	Runs uint64
	// The largest number of key states that a session held at the
	// end of a run.
	MaximumKeys uint64
}

type fanOutSession[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	rc     *RecursiveComputer[TReference, TMetadata]
	cancel context.CancelFunc
	// Closed when the goroutines evaluating and uploading keys of
	// the session have terminated, after which err is set.
	done chan struct{}
	err  error
}

type fanOutSessions[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	lock       sync.Mutex
	cond       *sync.Cond
	sessions   []*fanOutSession[TReference, TMetadata]
	busy       []bool
	statistics FanOutSessionStatistics

	referenceFormat     object.ReferenceFormat
	haveReferenceFormat bool
}

// GetSessionStatistics returns counters on the evaluation sessions of
// the runner.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) GetSessionStatistics() FanOutSessionStatistics {
	r.sessions.lock.Lock()
	defer r.sessions.lock.Unlock()
	return r.sessions.statistics
}

// newSession creates a RecursiveComputer, and starts evaluating and
// uploading its keys in the background, until the session ends.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) newSession() (*fanOutSession[TReference, TMetadata], error) {
	rc, queues, err := r.NewRecursiveComputer()
	if err != nil {
		return nil, err
	}
	return startFanOutSession(context.Background(), rc, queues, r.UploadConcurrency), nil
}

// startFanOutSession starts evaluating and uploading the keys of a
// RecursiveComputer in the background, until the session is ended or
// the provided context is cancelled.
func startFanOutSession[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], queues RecursiveComputerEvaluationQueues[TReference, TMetadata], uploadConcurrency int) *fanOutSession[TReference, TMetadata] {
	ctx, cancel := context.WithCancel(ctx)
	s := &fanOutSession[TReference, TMetadata]{
		rc:     rc,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		s.err = program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			for i := 0; i < max(uploadConcurrency, 1); i++ {
				siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
					for {
						if shouldContinue, err := rc.ProcessNextUploadableKey(ctx); err != nil {
							if ctx.Err() != nil {
								return nil
							}
							return err
						} else if !shouldContinue {
							return nil
						}
					}
				})
			}
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, rc)
			<-ctx.Done()
			return nil
		})
		close(s.done)
	}()
	return s
}

// stop stops the goroutines of a session, and waits for them to
// terminate.
func (s *fanOutSession[TReference, TMetadata]) stop() {
	s.cancel()
	<-s.done
}

// end stops the goroutines of a session, and waits for them to
// terminate.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) endSession(s *fanOutSession[TReference, TMetadata]) {
	s.stop()
	if r.OnSessionEnd != nil {
		r.OnSessionEnd(s.rc)
	}
}

// acquireSession returns the index of an idle session, preferring the
// one of a given bucket. It blocks if all sessions are busy.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) acquireSession(bucket int) int {
	ss := &r.sessions
	ss.lock.Lock()
	defer ss.lock.Unlock()
	if ss.cond == nil {
		ss.cond = sync.NewCond(&ss.lock)
		ss.sessions = make([]*fanOutSession[TReference, TMetadata], r.Sessions)
		ss.busy = make([]bool, r.Sessions)
	}
	for {
		if !ss.busy[bucket] {
			ss.busy[bucket] = true
			return bucket
		}
		for i, busy := range ss.busy {
			if !busy {
				ss.busy[i] = true
				return i
			}
		}
		ss.cond.Wait()
	}
}

// releaseSession marks a session as idle. If the session is to be
// dropped, it is ended first.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) releaseSession(index int, drop bool) {
	ss := &r.sessions
	if drop {
		ss.lock.Lock()
		s := ss.sessions[index]
		ss.sessions[index] = nil
		ss.lock.Unlock()
		if s != nil {
			r.endSession(s)
		}
	}
	ss.lock.Lock()
	ss.busy[index] = false
	ss.cond.Broadcast()
	ss.lock.Unlock()
}

// Close ends all sessions. It must be called once the build has
// completed, when no batches are running.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) Close() {
	ss := &r.sessions
	ss.lock.Lock()
	sessions := ss.sessions
	ss.sessions = nil
	ss.cond = nil
	ss.busy = nil
	ss.lock.Unlock()
	for _, s := range sessions {
		if s != nil {
			r.endSession(s)
		}
	}
}

// runBatchInSession performs a task run in a session.
func (r *InProcessFanOutBatchRunner[TReference, TMetadata]) runBatchInSession(ctx context.Context, batch FanOutBatch[TReference]) (FanOutBatchResult[TReference], error) {
	if len(batch.Keys) == 0 {
		return FanOutBatchResult[TReference]{}, nil
	}
	ss := &r.sessions
	bucket := 0
	index := -1
	drop := true
	defer func() {
		if index >= 0 {
			r.releaseSession(index, drop)
		}
	}()

	// Prefer the session of the batch's bucket, so that batches
	// with the same route hash tend to run in the same session. The
	// reference format is only known once a session exists.
	ss.lock.Lock()
	referenceFormat, haveReferenceFormat := ss.referenceFormat, ss.haveReferenceFormat
	ss.lock.Unlock()
	if haveReferenceFormat {
		first, err := model_core.ComputeTopLevelMessageReference(batch.Keys[0], referenceFormat)
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		bucket = int(GetRouteHash(first) % uint64(r.Sessions))
	}
	index = r.acquireSession(bucket)
	ss.lock.Lock()
	s := ss.sessions[index]
	ss.lock.Unlock()
	if s == nil {
		var err error
		s, err = r.newSession()
		if err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
		ss.lock.Lock()
		ss.sessions[index] = s
		ss.statistics.Created++
		ss.referenceFormat, ss.haveReferenceFormat = s.rc.referenceFormat, true
		ss.lock.Unlock()
	}
	rc := s.rc
	localKeys := make(map[object.LocalReference]struct{}, len(batch.LocalKeys))
	for keyReference := range batch.LocalKeys {
		localKeys[keyReference] = struct{}{}
	}
	_, result, err := s.run(ctx, batch.Keys, localKeys, getFailedKeyErrors(batch.FailedKeys))
	if err != nil {
		return FanOutBatchResult[TReference]{}, err
	}
	if r.AfterUpload != nil {
		if err := r.AfterUpload(ctx); err != nil {
			return FanOutBatchResult[TReference]{}, err
		}
	}

	// Determine whether the session can be kept.
	keys := rc.GetStatistics().Keys
	ss.lock.Lock()
	ss.statistics.Runs++
	ss.statistics.MaximumKeys = max(ss.statistics.MaximumKeys, keys)
	switch {
	case result.Failure != nil || len(batch.FailedKeys) > 0:
		ss.statistics.DroppedRun++
	case r.MaximumSessionKeys > 0 && keys > r.MaximumSessionKeys:
		ss.statistics.DroppedBudget++
	case r.ShouldDropSession != nil && r.ShouldDropSession():
		ss.statistics.DroppedRun++
	default:
		drop = false
	}
	ss.lock.Unlock()
	return result, nil
}

// run performs a task run in a session: it begins a run of the
// session's RecursiveComputer, evaluates the provided keys, and waits
// for the RecursiveComputer to become quiescent. Units in localKeys are
// evaluated by the session if needed, and units in failedKeys are
// failed. It returns the key states of the provided keys, and the
// result of the run. An error is returned if the run could not be
// completed, after which the session must be dropped.
func (s *fanOutSession[TReference, TMetadata]) run(ctx context.Context, keys []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], localKeys map[object.LocalReference]struct{}, failedKeys map[object.LocalReference]error) ([]*KeyState[TReference, TMetadata], FanOutBatchResult[TReference], error) {
	rc := s.rc

	// Stop the run if the goroutines of the session fail.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()

	// The router of the run must be in place before the keys of
	// the batch are created, as they are queued upon creation.
	routerKeys := make(map[object.LocalReference]struct{}, len(localKeys)+len(keys))
	for keyReference := range localKeys {
		routerKeys[keyReference] = struct{}{}
	}
	for _, key := range keys {
		keyReference, err := model_core.ComputeTopLevelMessageReference(key, rc.referenceFormat)
		if err != nil {
			return nil, FanOutBatchResult[TReference]{}, err
		}
		routerKeys[keyReference] = struct{}{}
	}
	rc.BeginRun()
	rc.SetFanOutRouter(NewLocalKeysFanOutRouter(routerKeys))
	keyStates := make([]*KeyState[TReference, TMetadata], 0, len(keys))
	for _, key := range keys {
		ks, err := rc.GetOrCreateKeyState(key)
		if err != nil {
			return nil, FanOutBatchResult[TReference]{}, err
		}
		rc.EvaluateLocally(ks)
		keyStates = append(keyStates, ks)
	}
	rc.Demand(keyStates)

	result, err := runFanOutBatch(ctx, rc, keyStates, failedKeys)
	if err == nil {
		err = rc.WaitForQuiescence(ctx)
	}
	if err != nil {
		select {
		case <-s.done:
			if s.err != nil {
				return nil, FanOutBatchResult[TReference]{}, s.err
			}
			return nil, FanOutBatchResult[TReference]{}, errors.New("evaluation session terminated")
		default:
		}
		return nil, FanOutBatchResult[TReference]{}, err
	}
	return keyStates, result, nil
}
