package executewithstorage

import (
	"context"
	"crypto/ecdh"
	"iter"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	cachingClientPrometheusMetrics sync.Once

	cachingClientFlakesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "action_cache",
			Name:      "flakes_total",
			Help:      "Number of actions that were run again because the action cache recorded a failure of their command, and that succeeded.",
		},
	)
)

// ActionCache stores results of actions that have been executed
// previously. It plays the same role as the ActionCache service of the
// Remote Execution API, with GetActionResult() and UpdateActionResult()
// corresponding to the RPCs of the same name.
//
// Implementations must only return a result for an action that is
// identical to the one for which the result was stored. This means
// that the cache key needs to cover everything that is sent to the
// worker: the platform, the action (including its encoders and type)
// and its execution timeout.
//
// Results are stored together with the exit code of the command, so
// that lookups can determine whether a result records a failure without
// reading it. The exit code of results of commands that succeeded is
// zero.
type ActionCache[TReference any] interface {
	GetActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	) (resultReference *model_core.Decodable[TReference], exitCode int64, found bool, err error)
	UpdateActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
		resultReference *model_core.Decodable[TReference],
		exitCode int64,
	) error
}

// ResultOutcome describes how an action completed, as determined by
// a ResultPreparer.
type ResultOutcome int

const (
	// ResultOutcomeSucceeded indicates that the command of the
	// action ran to completion, and terminated with exit code zero.
	ResultOutcomeSucceeded ResultOutcome = iota
	// ResultOutcomeCommandFailed indicates that the command of the
	// action ran to completion, but terminated with a non-zero exit
	// code.
	ResultOutcomeCommandFailed
	// ResultOutcomeNotCompleted indicates that the command of the
	// action did not run to completion (e.g., because it timed out,
	// the worker failed to download its inputs or to start the
	// command, or failed to capture its outputs). Such results say
	// more about the worker than about the action.
	ResultOutcomeNotCompleted
)

// ResultPreparer is called by the client returned by
// NewCachingClient() for every result of an action, both for results
// of actions that were run, and for results that were obtained from
// the cache. The result that it returns is returned to the caller in
// place of the original one, and is the one that is stored in the
// cache.
//
// This can be used to remove fields from results that do not describe
// the outcome of the action, but differ between runs (e.g., the ID of
// the worker that ran the action, or its resource usage). This ensures
// that results obtained from the cache and results of actions that are
// run are identical.
//
// The ResultPreparer also reports the outcome of the action and the
// exit code of its command, as only it is capable of interpreting the
// result. The outcome determines whether the result may be stored in
// the cache, and whether a result obtained from the cache may be
// returned.
type ResultPreparer[TReference any] func(ctx context.Context, resultReference *model_core.Decodable[TReference]) (preparedResultReference *model_core.Decodable[TReference], outcome ResultOutcome, exitCode int64, err error)

// CachedFailurePolicy determines how the client returned by
// NewCachingClient() handles results in the cache that record that the
// command of the action ran to completion with a non-zero exit code.
type CachedFailurePolicy int

const (
	// CachedFailuresAccepted causes such results to be returned
	// without running the action.
	CachedFailuresAccepted CachedFailurePolicy = iota
	// CachedFailuresRerun causes the action to be run again. If it
	// succeeds, its result replaces the failure in the cache.
	CachedFailuresRerun
)

// FlakeReporter is called by the client returned by NewCachingClient()
// if an action was run again because the cache recorded a failure of
// its command, while running it again succeeded.
type FlakeReporter[TReference any] func(failureResultReference, successResultReference *model_core.Decodable[TReference])

type cachingClient[TReference any] struct {
	base                remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]]
	cache               ActionCache[TReference]
	resultPreparer      ResultPreparer[TReference]
	cachedFailurePolicy CachedFailurePolicy
	flakeReporter       FlakeReporter[TReference]
	errorLogger         util.ErrorLogger
}

// NewCachingClient creates a decorator for the remote execution client
// that looks up results of actions in a cache before running them. If
// a result is present and may be returned, the action is not run, and
// no execution events are yielded. Results of actions that are run to
// completion are written to the cache, regardless of the exit code of
// their command.
//
// This decorator should only be used for actions whose results are
// fully determined by the action. Notably, it should not be used for
// actions that fetch data from external sources, as the cache would
// cause clients to observe stale data.
//
// If resultPreparer is not nil, it is applied to all results, and
// determines their outcome. If resultPreparer is nil, all results of
// actions that are run to completion are considered to be successful.
// Results of actions whose command did not run to completion are never
// stored, nor returned from the cache. Results of commands that ran to
// completion with a non-zero exit code are returned from the cache if
// cachedFailurePolicy is CachedFailuresAccepted. Otherwise the action
// is run again:
//
//   - If it succeeds, its result replaces the failure in the cache, and
//     the action is reported to flakeReporter if not nil.
//   - If it fails again, nothing is written to the cache, regardless
//     of whether the result is identical to the one in the cache. The
//     failure that was stored first is kept.
//
// The cache is used on a best-effort basis. Failures to look up or
// prepare cached results cause the action to be run, while failures to
// prepare or store results of actions that are run cause the result of
// the action to be returned without storing it. Such failures are
// reported through errorLogger. This ensures that the cache being
// unavailable does not cause actions to fail that would otherwise have
// succeeded.
func NewCachingClient[TReference any](
	base remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]],
	cache ActionCache[TReference],
	resultPreparer ResultPreparer[TReference],
	cachedFailurePolicy CachedFailurePolicy,
	flakeReporter FlakeReporter[TReference],
	errorLogger util.ErrorLogger,
) remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]] {
	cachingClientPrometheusMetrics.Do(func() {
		prometheus.MustRegister(cachingClientFlakesTotal)
	})

	return &cachingClient[TReference]{
		base:                base,
		cache:               cache,
		resultPreparer:      resultPreparer,
		cachedFailurePolicy: cachedFailurePolicy,
		flakeReporter:       flakeReporter,
		errorLogger:         errorLogger,
	}
}

// prepareResult applies the ResultPreparer to a result, if one is
// provided.
func (c *cachingClient[TReference]) prepareResult(ctx context.Context, resultReference *model_core.Decodable[TReference]) (*model_core.Decodable[TReference], ResultOutcome, int64, error) {
	if c.resultPreparer == nil || resultReference == nil {
		return resultReference, ResultOutcomeSucceeded, 0, nil
	}
	return c.resultPreparer(ctx, resultReference)
}

func (c *cachingClient[TReference]) RunAction(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReferenceOut **model_core.Decodable[TReference],
	errOut *error,
) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]] {
	noUpdates := func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]) bool) {}

	// If the cache records a failure that may not be returned, keep
	// track of it, so that it is only replaced by a success.
	var recordedFailureReference *model_core.Decodable[TReference]
	if cachedResultReference, cachedExitCode, found, err := c.cache.GetActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData); err != nil {
		c.errorLogger.Log(util.StatusWrap(err, "Failed to look up cached action result"))
	} else if found {
		if cachedExitCode != 0 && c.cachedFailurePolicy == CachedFailuresRerun {
			// The entry records a failure that is not
			// returned. There is no need to read it.
			recordedFailureReference = cachedResultReference
		} else if preparedResultReference, outcome, _, err := c.prepareResult(ctx, cachedResultReference); err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to prepare cached action result"))
		} else {
			switch outcome {
			case ResultOutcomeSucceeded:
				*resultReferenceOut = preparedResultReference
				*errOut = nil
				return noUpdates
			case ResultOutcomeCommandFailed:
				if c.cachedFailurePolicy == CachedFailuresAccepted {
					*resultReferenceOut = preparedResultReference
					*errOut = nil
					return noUpdates
				}
				recordedFailureReference = preparedResultReference
			}
			// Results of commands that did not run to
			// completion are never returned. Entries
			// written by older versions may contain them.
		}
	}

	var baseResultReference *model_core.Decodable[TReference]
	var baseErr error
	updates := c.base.RunAction(
		ctx,
		platformECDHPublicKey,
		action,
		actionAdditionalData,
		&baseResultReference,
		&baseErr,
	)
	return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]) bool) {
		stopped := false
		for update := range updates {
			if !yield(update) {
				// The caller is no longer interested
				// in the outcome. Let the base client
				// finish, so that it reports the
				// cancelation.
				stopped = true
				break
			}
		}
		if baseErr != nil {
			*errOut = baseErr
			return
		}
		if stopped {
			// Don't store a result that may not have
			// been reported in full.
			*resultReferenceOut = baseResultReference
			*errOut = nil
			return
		}
		preparedResultReference, outcome, exitCode, err := c.prepareResult(ctx, baseResultReference)
		if err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to prepare action result for storage in cache"))
			*resultReferenceOut = baseResultReference
			*errOut = nil
			return
		}
		*resultReferenceOut = preparedResultReference
		*errOut = nil

		switch outcome {
		case ResultOutcomeSucceeded:
			if recordedFailureReference != nil {
				cachingClientFlakesTotal.Inc()
				if c.flakeReporter != nil {
					c.flakeReporter(recordedFailureReference, preparedResultReference)
				}
			}
		case ResultOutcomeCommandFailed:
			if recordedFailureReference != nil {
				// Keep the failure that was stored first,
				// even if this one is different.
				return
			}
		default:
			return
		}
		if err := c.cache.UpdateActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData, preparedResultReference, exitCode); err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to store action result in cache"))
		}
	}
}
