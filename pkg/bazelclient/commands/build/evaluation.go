package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_parser "bonanza.build/pkg/model/parser"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"
)

// Evaluation contains the results of the successful evaluation of a
// key, as performed by Evaluate().
type Evaluation struct {
	namespace                object.Namespace
	browser                  *browserLinker
	referenceFormat          object.ReferenceFormat
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[object.LocalReference]
	evaluationEncoder        model_encoding.DeterministicBinaryEncoder
	analysisEncoder          model_encoding.DeterministicBinaryEncoder
	starlarkValueEncoder     model_encoding.DeterministicBinaryEncoder
	requestedKey             model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]
	marshaledRequestedKey    []byte
	outcomesReference        *model_core.Decodable[object.LocalReference]
}

// GetOutcomesLink returns a reference to the outcomes of the
// evaluation. If the URL of the Bonanza Browser is known, the
// reference links to the page displaying the value of the requested
// key.
func (e *Evaluation) GetOutcomesLink() (formatted.Node, bool) {
	if e.outcomesReference == nil {
		return nil, false
	}
	outcomesReferenceStr := model_core.DecodableLocalReferenceToString(*e.outcomesReference)
	node := formatted.Text(outcomesReferenceStr)
	if evaluationURL, ok := e.browser.getURL(
		"evaluation",
		e.namespace.InstanceName.AsURLSafeComponent(),
		e.namespace.ReferenceFormat.ToProto().String(),
		outcomesReferenceStr,
		base64.RawURLEncoding.EncodeToString(e.marshaledRequestedKey),
	); ok {
		node = formatted.Link(evaluationURL, node)
	}
	return node, true
}

// GetAnalysisEncoder returns the encoder that was used by analysis
// functions to create objects containing data computed by them, such as
// lists of targets.
func (e *Evaluation) GetAnalysisEncoder() model_encoding.DeterministicBinaryEncoder {
	return e.analysisEncoder
}

// GetStarlarkValueEncoder returns the encoder that was used by analysis
// functions to create objects that are part of Starlark values.
func (e *Evaluation) GetStarlarkValueEncoder() model_encoding.DeterministicBinaryEncoder {
	return e.starlarkValueEncoder
}

// GetParsedObjectPoolIngester returns the ingester of the parsed
// object pool that was used to perform the evaluation. It can be used
// to construct readers for objects referenced by the value of the
// requested key.
func (e *Evaluation) GetParsedObjectPoolIngester() *model_parser.ParsedObjectPoolIngester[object.LocalReference] {
	return e.parsedObjectPoolIngester
}

// GetRequestedValue returns the value of the requested key. As values
// are stored without type information, the caller is responsible for
// unmarshaling it into a message of the right type.
func (e *Evaluation) GetRequestedValue(ctx context.Context) (model_core.Message[model_core_pb.OpaqueView, object.LocalReference], error) {
	if e.outcomesReference == nil {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, errors.New("evaluation did not yield any outcomes")
	}
	keyReference, err := model_core.ComputeTopLevelMessageReference(e.requestedKey, e.referenceFormat)
	if err != nil {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, fmt.Errorf("failed to compute reference of requested key: %w", err)
	}

	readers := graphanalysis.NewOutcomesReaders(e.parsedObjectPoolIngester, e.evaluationEncoder)
	outcomesList, err := readers.Evaluations.ReadObject(ctx, *e.outcomesReference)
	if err != nil {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, fmt.Errorf("failed to read outcomes: %w", err)
	}
	graphlet, err := findGraphlet(ctx, readers, model_core.Nested(outcomesList, outcomesList.Message.GetElements()), keyReference)
	if err != nil {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, fmt.Errorf("failed to look up requested key in outcomes: %w", err)
	}
	if !graphlet.IsSet() {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, errors.New("requested key is not present in outcomes")
	}
	evaluation, err := model_evaluation.GraphletGetEvaluation(ctx, readers.Graphlet, graphlet)
	if err != nil {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, fmt.Errorf("failed to obtain evaluation of requested key: %w", err)
	}
	if !evaluation.Message.GetValue().IsSet() {
		return model_core.Message[model_core_pb.OpaqueView, object.LocalReference]{}, errors.New("evaluation of requested key has no value")
	}
	return model_core.Nested(evaluation, evaluation.Message.GetValue()), nil
}

// evaluationsList is a list of evaluations, which is either stored at
// the top level of the outcomes of a build, or nested in a graphlet.
type evaluationsList = model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.EvaluationsView], object.LocalReference]

// findGraphlet looks up the graphlet of a key in a list of evaluations.
// If the key is not present, a message that is not set is returned.
func findGraphlet(ctx context.Context, readers *graphanalysis.OutcomesReaders[object.LocalReference], evaluations evaluationsList, keyReference object.LocalReference) (model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference], error) {
	evaluatedKey, err := btree.Find(
		ctx,
		readers.Evaluations,
		evaluations,
		model_evaluation.EvaluationsSummarizer,
		func(leaf model_evaluation_pb.EvaluatedKeyView) int {
			return bytes.Compare(keyReference.GetRawReference(), leaf.GetKeyReference())
		},
		func(firstKey []byte) int {
			return bytes.Compare(keyReference.GetRawReference(), firstKey)
		},
	)
	if err != nil || !evaluatedKey.IsSet() {
		return model_core.Message[model_evaluation_pb.GraphletView, object.LocalReference]{}, err
	}
	return model_core.Nested(evaluatedKey, evaluatedKey.Message.GetGraphlet()), nil
}
