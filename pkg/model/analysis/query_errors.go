package analysis

import (
	"cmp"
	"maps"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"
)

// queryError is an error that was tolerated while evaluating a query
// expression, because the action has keep_going set. The subject is the
// package or the label of the target that was left out.
type queryError struct {
	subject string
	message string
}

// queryErrors is a set of errors that were tolerated while evaluating
// a query expression. Values of QueryExpansion and QueryResult contain
// the union of the errors of their operands, and the ones that were
// found while evaluating them. As this set is built from what was left
// out, as opposed to the order in which it was found, it only depends
// on the query expression and the tree.
type queryErrors map[queryError]struct{}

// addAll adds the errors contained in the value of QueryExpansion or
// QueryResult to the set.
func (qe queryErrors) addAll(errs protorecord.RepeatedMessage[model_analysis_pb.QueryErrorView]) {
	for err := range errs.Values() {
		qe[queryError{
			subject: err.GetSubject(),
			message: err.GetMessage(),
		}] = struct{}{}
	}
}

// build converts the set of errors to a list, sorted by subject and
// message, so that it can be stored in a value.
func (qe queryErrors) build() protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.QueryErrorView]] {
	sortedErrors := slices.SortedFunc(maps.Keys(qe), func(a, b queryError) int {
		return cmp.Or(cmp.Compare(a.subject, b.subject), cmp.Compare(a.message, b.message))
	})
	elements := make([]protorecord.Built[model_analysis_pb.QueryErrorView], 0, len(sortedErrors))
	for _, err := range sortedErrors {
		elements = append(elements, (&model_analysis_pb.QueryErrorBuilder{}).
			SetSubject(err.subject).
			SetMessage(err.message).
			Build())
	}
	return protorecord.BuildRepeatedMessage(elements...)
}

// queryErrorReporter can be used by functions evaluating query
// expressions to report elements that were left out because of a
// failure that was tolerated.
type queryErrorReporter interface {
	// reportQueryFailure records that a key that was requested
	// through a tolerant request failed. The element named by the
	// subject is left out.
	reportQueryFailure(subject string, err error)

	// tolerateQueryError reports an error that was found in the
	// values of dependencies. If nil is returned, the error was
	// tolerated and recorded, and the element named by the subject
	// should be left out. Otherwise, the error should be returned.
	tolerateQueryError(subject string, err error) error
}

// queryExpansionEnvironment is the environment that is used by the
// functions evaluating QueryExpansion keys. In addition to providing
// access to dependencies, it collects the errors that need to be
// stored in the value.
type queryExpansionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	QueryExpansionEnvironment[TReference, TMetadata]
	queryErrorReporter
}

// errorCollectingQueryExpansionEnvironment is an implementation of
// queryExpansionEnvironment. It adds the errors contained in the values
// of operands to the set of errors when they are requested.
type errorCollectingQueryExpansionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	QueryExpansionEnvironment[TReference, TMetadata]
	errors queryErrors
}

func newErrorCollectingQueryExpansionEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](e QueryExpansionEnvironment[TReference, TMetadata]) *errorCollectingQueryExpansionEnvironment[TReference, TMetadata] {
	return &errorCollectingQueryExpansionEnvironment[TReference, TMetadata]{
		QueryExpansionEnvironment: e,
		errors:                    queryErrors{},
	}
}

func (e *errorCollectingQueryExpansionEnvironment[TReference, TMetadata]) GetQueryExpansionValue(key *model_analysis_pb.QueryExpansion_KeyBuilder) model_core.Message[model_analysis_pb.QueryExpansion_ValueView, TReference] {
	value := e.QueryExpansionEnvironment.GetQueryExpansionValue(key)
	if value.IsSet() {
		e.errors.addAll(value.Message.GetErrors())
	}
	return value
}

func (e *errorCollectingQueryExpansionEnvironment[TReference, TMetadata]) reportQueryFailure(subject string, err error) {
	e.errors[queryError{subject: subject, message: err.Error()}] = struct{}{}
}

func (e *errorCollectingQueryExpansionEnvironment[TReference, TMetadata]) tolerateQueryError(subject string, err error) error {
	if errTolerated := e.TolerateError(err); errTolerated != nil {
		return errTolerated
	}
	e.reportQueryFailure(subject, err)
	return nil
}
