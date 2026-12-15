package evaluation

import (
	"context"
	"errors"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IsToleratedCode returns whether a failure having a given status code
// may be tolerated if an action has keep_going set. Codes that are
// returned by storage, the scheduler and workers when they are
// unavailable or misbehave are never tolerated. This prevents results
// from silently being incomplete due to an outage. Errors that the
// evaluator raises about itself use code Internal, so that these are
// not tolerated either.
//
// Errors returned by evaluation functions about their input don't have
// a status code, and are therefore tolerated.
func IsToleratedCode(code codes.Code) bool {
	switch code {
	case codes.Canceled,
		codes.DeadlineExceeded,
		codes.Unavailable,
		codes.ResourceExhausted,
		codes.Aborted,
		codes.Internal,
		codes.DataLoss,
		codes.Unauthenticated,
		codes.PermissionDenied:
		return false
	default:
		return true
	}
}

// isToleratedError returns whether an error may be tolerated if an
// action has keep_going set. As failures of keys are wrapped in
// NestedError for every key on the path to the failure, the innermost
// error is inspected.
func isToleratedError[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](err error) bool {
	for {
		var nestedErr NestedError[TReference, TMetadata]
		if !errors.As(err, &nestedErr) {
			break
		}
		err = nestedErr.Err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return IsToleratedCode(status.Code(err))
}

// newEvaluatorError converts an error that the evaluator raised about
// itself (e.g., because a cache entry could not be decoded) to one
// having code Internal, so that it is never tolerated. Errors that
// already have a code that is not tolerated are returned as is.
func newEvaluatorError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !IsToleratedCode(status.Code(err)) {
		return err
	}
	return status.Error(codes.Internal, err.Error())
}
