package evaluation

import (
	"context"
)

// PROTOTYPE: runs of a RecursiveComputer that is kept across the task
// runs that a builder executes for a build (an evaluation session,
// docs/fanout-task-reuse.md on
// sstriker/20261215-fanout-task-reuse-design, §3.1).
//
// A task run begins with BeginRun(), after which its requested keys
// are demanded. Keys that earlier runs left behind are inert until
// the current run needs them:
//
//   - S1: locality is per run. A unit is only evaluated locally if
//     the current run marked it as such (EvaluateLocally(),
//     ResumeWaitingKey()). A unit that an earlier run evaluated
//     locally and did not finish is delegated again.
//   - S2: state of earlier runs is passive. A key that was blocked in
//     an earlier run, and is no longer blocked, is parked instead of
//     queued. A key is demanded by the current run if it is one of its
//     requested keys, or if a key that is evaluated in this run is
//     blocked on it, directly or indirectly. Demanding a key queues it
//     if it is parked.
//   - S3: resuming goes through the cache. A unit that waited in an
//     earlier run is looked up again when it is demanded, as another
//     builder may have evaluated it in the meantime. A key whose
//     function was suspended in an earlier run is looked up again
//     before its function is called again.
//
// Until BeginRun() is called, all keys belong to run zero, and none of
// this has any effect.

// BeginRun starts a new run of the RecursiveComputer. Keys that were
// evaluated locally by earlier runs are no longer local, and keys that
// earlier runs left blocked or waiting stay as they are until this run
// demands them.
func (rc *RecursiveComputer[TReference, TMetadata]) BeginRun() {
	rc.lock.Lock()
	rc.run++
	rc.lock.Unlock()
}

// Demand marks keys as needed by the current run, so that state of
// earlier runs on which they depend makes progress again.
func (rc *RecursiveComputer[TReference, TMetadata]) Demand(keyStates []*KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	for _, ks := range keyStates {
		rc.demandLocked(ks)
	}
	rc.lock.Unlock()
}

// demandLocked marks a key and the keys it is blocked on as needed by
// the current run. Parked keys are queued, and units that started
// waiting in an earlier run are looked up again. Each key is visited
// at most once per run.
func (rc *RecursiveComputer[TReference, TMetadata]) demandLocked(ksRoot *KeyState[TReference, TMetadata]) {
	if ksRoot.demandRun == rc.run {
		// Also the case for all keys when not using runs.
		return
	}
	stack := []*KeyState[TReference, TMetadata]{ksRoot}
	for len(stack) > 0 {
		ks := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if ks.demandRun == rc.run {
			continue
		}
		ks.demandRun = rc.run
		if ks.valueState.isEvaluated() {
			continue
		}
		if ks.parked {
			ks.parked = false
			rc.parkedKeysCount--
			rc.prepareResumeLocked(ks)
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
			stack = append(stack, ks.blockedOn...)
		}
	}
}

// parkLocked parks a key that was blocked in an earlier run, and is
// no longer blocked, while the current run has not demanded it.
func (rc *RecursiveComputer[TReference, TMetadata]) parkLocked(ks *KeyState[TReference, TMetadata]) {
	ks.parked = true
	rc.parkedKeysCount++
}

// prepareResumeLocked is called before queueing a key that was blocked
// in an earlier run. If its function was being called, the key is
// looked up again instead, as another builder may have stored its
// value in the meantime.
func (*RecursiveComputer[TReference, TMetadata]) prepareResumeLocked(ks *KeyState[TReference, TMetadata]) {
	if _, ok := ks.valueState.(*computingValueState[TReference, TMetadata]); ok {
		ks.valueState = initialValueState[TReference, TMetadata]{}
		ks.consumedDependencies = ks.consumedDependencies[:0]
		ks.consumedDependenciesCarried = false
	}
}

// isQuiescentLocked returns whether no key is queued for evaluation,
// being evaluated, or waiting to be uploaded or being uploaded. Keys
// that are blocked, waiting or parked do not prevent quiescence.
func (rc *RecursiveComputer[TReference, TMetadata]) isQuiescentLocked() bool {
	return rc.evaluatableKeysCount == 0 &&
		rc.evaluatingKeys.empty() &&
		rc.evaluatedKeys.empty() &&
		rc.uploadingKeys.empty()
}

// notifyQuiescenceLocked wakes up callers of WaitForQuiescence() if
// the RecursiveComputer has become quiescent. This is cheap if nobody
// is waiting.
func (rc *RecursiveComputer[TReference, TMetadata]) notifyQuiescenceLocked() {
	if rc.isQuiescentLocked() {
		rc.quiescenceWait.Broadcast()
	}
}

// WaitForQuiescence blocks until nothing is queued for evaluation,
// being evaluated or being uploaded, and the tags of all uploaded keys
// have been written. Unlike GracefullyStopUploading(), it does not
// stop uploading, so that it can be called at the end of every run of
// a RecursiveComputer that is kept across task runs. Keys may be
// uploaded concurrently by calls to ProcessNextUploadableKey().
func (rc *RecursiveComputer[TReference, TMetadata]) WaitForQuiescence(ctx context.Context) error {
	rc.lock.Lock()
	for !rc.isQuiescentLocked() && rc.abortErr == nil {
		if err := rc.quiescenceWait.Wait(ctx, &rc.lock); err != nil {
			return err
		}
	}
	err := rc.abortErr
	rc.lock.Unlock()
	if err != nil {
		return AbortedError{Err: err}
	}
	if err := rc.waitForHeldKeys(ctx); err != nil {
		return err
	}
	if rc.aborted.Load() {
		rc.lock.Lock()
		err := rc.abortErr
		rc.lock.Unlock()
		return AbortedError{Err: err}
	}
	return nil
}
