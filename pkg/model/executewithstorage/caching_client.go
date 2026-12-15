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

	cachingClientFlakesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "action_cache",
			Name:      "flakes_total",
			Help:      "Number of actions for which both a success and a failure of their command were observed, either because a cached failure was executed again and succeeded, or because another build stored a success while the action failed.",
		},
		[]string{"direction"})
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
// UpdateActionResult() is told whether the result is of a command that
// ran to completion with a non-zero exit code. Implementations should
// prefer results of commands that succeeded over such failures,
// regardless of the order in which they are stored, as failures may not
// be reproducible.
type ActionCache[TReference any] interface {
	GetActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	) (resultReference *model_core.Decodable[TReference], found bool, err error)
	UpdateActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
		resultReference *model_core.Decodable[TReference],
		commandFailed bool,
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
// The ResultPreparer also reports the outcome of the action, as only
// it is capable of interpreting the result. The outcome determines
// whether the result may be stored in the cache, and whether a result
// obtained from the cache may be returned.
type ResultPreparer[TReference any] func(ctx context.Context, resultReference *model_core.Decodable[TReference]) (preparedResultReference *model_core.Decodable[TReference], outcome ResultOutcome, err error)

// CommandFailurePolicy determines how the client returned by
// NewCachingClient() handles results of actions whose command ran to
// completion with a non-zero exit code.
type CommandFailurePolicy int

const (
	// CommandFailuresNotCached causes such results to neither be
	// stored in the cache, nor be returned from it. This should be
	// used for actions whose results depend on state that is not
	// captured by the action, as their failures may not be
	// reproducible.
	CommandFailuresNotCached CommandFailurePolicy = iota
	// CommandFailuresReturned causes such results to be stored in
	// the cache, and be returned from it. This should be used for
	// actions that are expected to fail deterministically (e.g.,
	// compilation errors).
	CommandFailuresReturned
	// CommandFailuresRerun causes such results to be stored in the
	// cache, but not be returned from it. Instead, the action is
	// run again, and its result replaces the one in the cache. This
	// should be used for actions whose failures are often not
	// reproducible (e.g., tests).
	CommandFailuresRerun
)

// FlakeReporter is called by the client returned by NewCachingClient()
// if both a success and a failure of the command of an action were
// observed. If failureThenSuccess is set, the action was run again
// because the cache contained a failure, while running it again
// succeeded. If not set, the action failed, while another build stored
// a success in the cache in the meantime.
type FlakeReporter[TReference any] func(failureThenSuccess bool, failureResultReference, successResultReference *model_core.Decodable[TReference])

type cachingClient[TReference any] struct {
	base                 remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]]
	cache                ActionCache[TReference]
	resultPreparer       ResultPreparer[TReference]
	commandFailurePolicy CommandFailurePolicy
	flakeReporter        FlakeReporter[TReference]
	errorLogger          util.ErrorLogger
}

// NewCachingClient creates a decorator for the remote execution client
// that looks up results of actions in a cache before running them. If
// a result is present, the action is not run, and no execution events
// are yielded. Results of actions that are run to completion are
// written to the cache.
//
// This decorator should only be used for actions whose results are
// fully determined by the action. Notably, it should not be used for
// actions that fetch data from external sources, as the cache would
// cause clients to observe stale data.
//
// If resultPreparer is not nil, it is applied to all results, and
// determines their outcome. Results of actions that succeeded are
// stored in the cache, and returned from it. Results of actions whose
// command ran to completion with a non-zero exit code are handled as
// specified by commandFailurePolicy. Results of actions whose command
// did not run to completion (e.g., because it timed out) are never
// stored in the cache, nor returned from it, as these say more about
// the worker than about the action. If resultPreparer is nil, all
// results of actions that are run to completion are considered to be
// successful.
//
// Successes are preferred over failures. Failures are stored such that
// they never replace a success. If running an action fails while
// another build stored a success in the meantime, the success is
// returned instead.
//
// If a cached failure is not returned and the action is run again,
// while the outcome of running it again is a success, or if the success
// of another build is returned instead of a failure, the action is
// counted as being flaky, and reported to flakeReporter if not nil.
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
	commandFailurePolicy CommandFailurePolicy,
	flakeReporter FlakeReporter[TReference],
	errorLogger util.ErrorLogger,
) remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]] {
	cachingClientPrometheusMetrics.Do(func() {
		prometheus.MustRegister(cachingClientFlakesTotal)
	})

	return &cachingClient[TReference]{
		base:                 base,
		cache:                cache,
		resultPreparer:       resultPreparer,
		commandFailurePolicy: commandFailurePolicy,
		flakeReporter:        flakeReporter,
		errorLogger:          errorLogger,
	}
}

// mayStore returns true if a result having a given outcome may be
// stored in the cache.
func (c *cachingClient[TReference]) mayStore(outcome ResultOutcome) bool {
	switch outcome {
	case ResultOutcomeSucceeded:
		return true
	case ResultOutcomeCommandFailed:
		return c.commandFailurePolicy != CommandFailuresNotCached
	default:
		return false
	}
}

// mayReturnCached returns true if a result having a given outcome may
// be returned from the cache.
func (c *cachingClient[TReference]) mayReturnCached(outcome ResultOutcome) bool {
	switch outcome {
	case ResultOutcomeSucceeded:
		return true
	case ResultOutcomeCommandFailed:
		return c.commandFailurePolicy == CommandFailuresReturned
	default:
		return false
	}
}

// prepareResult applies the ResultPreparer to a result, if one is
// provided.
func (c *cachingClient[TReference]) prepareResult(ctx context.Context, resultReference *model_core.Decodable[TReference]) (*model_core.Decodable[TReference], ResultOutcome, error) {
	if c.resultPreparer == nil || resultReference == nil {
		return resultReference, ResultOutcomeSucceeded, nil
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
	// If the cache contains a failure that may not be returned,
	// keep track of it, so that the action can be reported as
	// flaky if running it again succeeds.
	var cachedFailureReference *model_core.Decodable[TReference]
	if cachedResultReference, found, err := c.cache.GetActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData); err != nil {
		c.errorLogger.Log(util.StatusWrap(err, "Failed to look up cached action result"))
	} else if found {
		preparedResultReference, outcome, err := c.prepareResult(ctx, cachedResultReference)
		if err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to prepare cached action result"))
		} else if c.mayReturnCached(outcome) {
			*resultReferenceOut = preparedResultReference
			*errOut = nil
			return noUpdates
		} else if outcome == ResultOutcomeCommandFailed {
			cachedFailureReference = preparedResultReference
		}
		// The cached result may not be returned. Run the
		// action, so that its result replaces it.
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
		preparedResultReference, outcome, err := c.prepareResult(ctx, baseResultReference)
		if err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to prepare action result for storage in cache"))
			*resultReferenceOut = baseResultReference
			*errOut = nil
			return
		}
		*resultReferenceOut = preparedResultReference
		*errOut = nil
		if cachedFailureReference != nil && outcome == ResultOutcomeSucceeded {
			c.reportFlake(true, cachedFailureReference, preparedResultReference)
		}
		if !c.mayStore(outcome) {
			return
		}
		commandFailed := outcome == ResultOutcomeCommandFailed
		if commandFailed {
			// Another build may have stored a success while
			// this action ran. Prefer it over the failure.
			if successResultReference := c.getCachedSuccess(ctx, platformECDHPublicKey, action, actionAdditionalData); successResultReference != nil {
				c.reportFlake(false, preparedResultReference, successResultReference)
				*resultReferenceOut = successResultReference
				return
			}
		}
		if err := c.cache.UpdateActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData, preparedResultReference, commandFailed); err != nil {
			c.errorLogger.Log(util.StatusWrap(err, "Failed to store action result in cache"))
		}
	}
}

// reportFlake records that both a success and a failure of the command
// of an action were observed.
func (c *cachingClient[TReference]) reportFlake(failureThenSuccess bool, failureResultReference, successResultReference *model_core.Decodable[TReference]) {
	direction := "success_then_failure"
	if failureThenSuccess {
		direction = "failure_then_success"
	}
	cachingClientFlakesTotal.WithLabelValues(direction).Inc()
	if c.flakeReporter != nil {
		c.flakeReporter(failureThenSuccess, failureResultReference, successResultReference)
	}
}

// getCachedSuccess returns the result that is stored in the cache for
// an action if it records a success. Failures to look up or prepare
// the result are logged.
func (c *cachingClient[TReference]) getCachedSuccess(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
) *model_core.Decodable[TReference] {
	cachedResultReference, found, err := c.cache.GetActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData)
	if err != nil {
		c.errorLogger.Log(util.StatusWrap(err, "Failed to look up cached action result"))
		return nil
	}
	if !found {
		return nil
	}
	preparedResultReference, outcome, err := c.prepareResult(ctx, cachedResultReference)
	if err != nil {
		c.errorLogger.Log(util.StatusWrap(err, "Failed to prepare cached action result"))
		return nil
	}
	if outcome != ResultOutcomeSucceeded {
		return nil
	}
	return preparedResultReference
}
