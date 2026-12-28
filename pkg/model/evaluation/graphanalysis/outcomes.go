package graphanalysis

import (
	"context"
	"encoding/binary"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Key that was evaluated as part of a build. Keys are identified by the
// leading 64 bits of their key references, interpreted as a
// little-endian integer. Key references that collide are treated as
// being the same key.
type Key uint64

// Outcome of the successful evaluation of a single key, containing just
// the information that is needed to compare builds.
type Outcome struct {
	// References of the equivalence classes to which the key
	// belongs, ordered from fine to coarse. Each of these consists
	// of the leading 64 bits, interpreted as a little-endian
	// integer. Keys belong to the same class if their references at
	// the same index are equal. How these references are computed is
	// specified in Outcomes.KeyReferenceTypes.
	KeyReferences []uint64

	// The leading 64 bits of the reference of the value of the key,
	// interpreted as a little-endian integer. This is zero if the
	// value is an empty message, as objects can't be empty.
	ValueReference uint64

	// The direct variable dependencies of the key.
	Dependencies []Key
}

// Outcomes of all keys that were evaluated successfully as part of a
// single build. This only includes keys that are variable (i.e., depend
// on an overridden key), and ones that were requested.
type Outcomes struct {
	// Describes each of the entries of Outcome.KeyReferences. The
	// first one is different for every key, and is the one by which
	// keys are identified in the fields below. Analysis should not
	// interpret any of these, but copy them into its results, so
	// that it is known to which keys these apply.
	KeyReferenceTypes []model_evaluation_pb.KeyReferenceType

	// The outcomes of the evaluation of each of the keys.
	Keys map[Key]Outcome

	// The minimum height that graphlets needed to have to be
	// written into the cache during the build (see
	// bonanza.model.evaluation.Result.minimum_cached_graphlet_height),
	// or nil if the result of the build did not state it.
	MinimumCachedGraphletHeight *uint32
}

// GetRoots returns the keys on which no other keys depend, sorted. All
// other keys can be reached from these. If the build succeeded, these
// are keys that were requested. If it failed, these may also be keys on
// which only keys that failed depend.
//
// If this returns no keys while outcomes are present, the graph contains
// a cycle.
func (o *Outcomes) GetRoots() []Key {
	dependencies := make(map[Key]struct{}, len(o.Keys))
	for _, outcome := range o.Keys {
		for _, dependency := range outcome.Dependencies {
			dependencies[dependency] = struct{}{}
		}
	}
	var roots []Key
	for key := range o.Keys {
		if _, ok := dependencies[key]; !ok {
			roots = append(roots, key)
		}
	}
	slices.Sort(roots)
	return roots
}

// OutcomesReaders contains the readers that are needed to traverse the
// outcomes of a build.
type OutcomesReaders[TReference object.BasicReference] struct {
	Evaluations model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.EvaluationsView]]
	Graphlet    model_parser.MessageObjectReader[TReference, model_evaluation_pb.GraphletView]
	Evaluation  model_parser.MessageObjectReader[TReference, model_evaluation_pb.EvaluationView]
	Keys        model_parser.MessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]]
}

// NewOutcomesReaders creates the readers that are needed to traverse the
// outcomes of a build, given the encoder that was used to create them.
func NewOutcomesReaders[TReference object.BasicReference](parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference], encoder model_encoding.DeterministicBinaryEncoder) *OutcomesReaders[TReference] {
	encodedObjectParser := model_parser.NewEncodedObjectParser[TReference](encoder)
	return &OutcomesReaders[TReference]{
		Evaluations: newMessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.EvaluationsView]](parsedObjectPoolIngester, encodedObjectParser),
		Graphlet:    newMessageObjectReader[TReference, model_evaluation_pb.GraphletView](parsedObjectPoolIngester, encodedObjectParser),
		Evaluation:  newMessageObjectReader[TReference, model_evaluation_pb.EvaluationView](parsedObjectPoolIngester, encodedObjectParser),
		Keys:        newMessageObjectReader[TReference, list_pb.ListView[model_evaluation_pb.KeysView]](parsedObjectPoolIngester, encodedObjectParser),
	}
}

func newMessageObjectReader[TReference object.BasicReference, TMessage model_core.ViewParser[TMessage]](
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[TReference],
	encodedObjectParser model_parser.ObjectParser[TReference, model_core.Message[[]byte, TReference]],
) model_parser.MessageObjectReader[TReference, TMessage] {
	return model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			encodedObjectParser,
			model_parser.NewProtoObjectParser[TReference, TMessage](),
		),
	)
}

// ReadOutcomes reads the outcomes of a build, given the keys that were
// requested, and the reference that is stored in
// bonanza.model.evaluation.Result.outcomes_reference.
func (r *OutcomesReaders[TReference]) ReadOutcomes(
	ctx context.Context,
	referenceFormat object.ReferenceFormat,
	requestedKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference],
	outcomesReference model_core.Decodable[TReference],
) (*Outcomes, error) {
	outcomesList, err := r.Evaluations.ReadObject(ctx, outcomesReference)
	if err != nil {
		return nil, err
	}
	return ReadOutcomes(ctx, r, referenceFormat, requestedKeys, model_core.Nested(outcomesList, outcomesList.Message.GetElements()))
}

// outcomesReader is the state that is kept while traversing the
// outcomes of a build.
type outcomesReader[TReference object.BasicReference] struct {
	context         context.Context
	readers         *OutcomesReaders[TReference]
	referenceFormat object.ReferenceFormat
	outcomes        Outcomes
	parentsSeen     map[model_core.Decodable[object.LocalReference]]struct{}

	// Values of Outcome.KeyReferences for all keys whose messages
	// have been encountered. The messages of keys are not stored
	// next to their outcomes, and may belong to keys that failed.
	keyReferences map[Key][]uint64
}

// keyReferenceTypes describes the references that are computed by
// outcomesReader.addKey().
var keyReferenceTypes = []model_evaluation_pb.KeyReferenceType{
	model_evaluation_pb.KeyReferenceType_KEY,
	model_evaluation_pb.KeyReferenceType_ERASED_KEY,
	model_evaluation_pb.KeyReferenceType_KEY_TYPE,
}

// addKey computes the references of the equivalence classes of a key
// from its message. These must correspond to keyReferenceTypes.
func (r *outcomesReader[TReference]) addKey(keyMessage model_core.Message[model_core_pb.AnyView, TReference]) (Key, error) {
	keyAny, err := model_core.FlattenAny(keyMessage)
	if err != nil {
		return 0, util.StatusWrap(err, "Failed to flatten")
	}
	keyReference, err := model_core.ComputeTopLevelMessageReference(keyAny, r.referenceFormat)
	if err != nil {
		return 0, util.StatusWrap(err, "Failed to compute reference")
	}
	key := Key(binary.LittleEndian.Uint64(keyReference.GetRawReference()))
	if _, ok := r.keyReferences[key]; !ok {
		keyTypeReference, err := model_evaluation.NewKeyTypeReference(keyAny.Message.GetType(), r.referenceFormat)
		if err != nil {
			return 0, util.StatusWrap(err, "Failed to compute reference of type")
		}
		erasedKeyReference, err := model_evaluation.GetErasedKeyReference(keyAny, r.referenceFormat)
		if err != nil {
			return 0, util.StatusWrap(err, "Failed to erase links")
		}
		r.keyReferences[key] = []uint64{
			uint64(key),
			uint64(erasedKeyReference),
			uint64(keyTypeReference),
		}
	}
	return key, nil
}

func (r *outcomesReader[TReference]) addEvaluation(key Key, graphlet model_core.Message[model_evaluation_pb.GraphletView, TReference]) error {
	evaluation, err := spill.Get(r.context, r.readers.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetEvaluation)
	if err != nil {
		return util.StatusWrap(err, "Failed to get evaluation")
	}

	// Process dependencies of keys that failed as well, as these may
	// have been evaluated successfully. This list may be the only
	// place from which the messages of their keys can be obtained.
	var outcome Outcome
	dependencyKeys, err := spill.GetList(r.context, r.readers.Evaluation, evaluation, model_evaluation_pb.EvaluationView.GetDirectVariableDependencyKeys)
	if err != nil {
		return util.StatusWrap(err, "Failed to get direct variable dependency keys")
	}
	var errIter error
	for dependencyKey := range btree.AllLeaves(r.context, r.readers.Keys, dependencyKeys, &errIter) {
		dependency, err := r.addKey(dependencyKey)
		if err != nil {
			return util.StatusWrap(err, "Direct variable dependency key")
		}
		outcome.Dependencies = append(outcome.Dependencies, dependency)
	}
	if errIter != nil {
		return util.StatusWrap(errIter, "Failed to iterate direct variable dependency keys")
	}

	encodedValue := evaluation.Message.GetValue()
	if !encodedValue.IsSet() {
		// Key failed to evaluate.
		return nil
	}
	value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, encodedValue))
	if err != nil {
		return util.StatusWrap(err, "Failed to flatten value")
	}
	if len(value.Message) > 0 || value.OutgoingReferences.GetDegree() > 0 {
		// Values are only compared for equality, meaning that
		// storing a reference suffices.
		valueReference, err := object.NewLocalReferenceFromData(r.referenceFormat, value.OutgoingReferences, value.Message)
		if err != nil {
			return util.StatusWrap(err, "Failed to compute reference of value")
		}
		outcome.ValueReference = binary.LittleEndian.Uint64(valueReference.GetRawReference())
	}
	r.outcomes.Keys[key] = outcome
	return nil
}

func (r *outcomesReader[TReference]) addEvaluations(evaluations model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.EvaluationsView], TReference]) error {
	// The same key may be nested in the graphlets of multiple keys.
	// If a list of evaluations is large, all of these graphlets tend
	// to refer to the same objects. Only traverse each of them once.
	var errIter error
	for evaluatedKey := range btree.AllLeavesSkippingDuplicateParents(r.context, r.readers.Evaluations, evaluations, r.parentsSeen, &errIter) {
		rawKeyReference := evaluatedKey.Message.GetKeyReference()
		if len(rawKeyReference) < 8 {
			return status.Error(codes.InvalidArgument, "Key reference is too short")
		}
		key := Key(binary.LittleEndian.Uint64(rawKeyReference))
		if _, ok := r.outcomes.Keys[key]; ok {
			continue
		}

		graphlet := model_core.Nested(evaluatedKey, evaluatedKey.Message.GetGraphlet())
		if err := r.addEvaluation(key, graphlet); err != nil {
			return util.StatusWrapf(err, "Key with reference %x", rawKeyReference)
		}

		dependencyEvaluations, err := spill.GetList(r.context, r.readers.Graphlet, graphlet, model_evaluation_pb.GraphletView.GetDependencyEvaluations)
		if err != nil {
			return util.StatusWrapf(err, "Failed to get dependency evaluations of key with reference %x", rawKeyReference)
		}
		if err := r.addEvaluations(dependencyEvaluations); err != nil {
			return err
		}
	}
	return errIter
}

// ReadOutcomes traverses the outcomes of a build, as referenced by
// bonanza.model.evaluation.Result.outcomes_reference. Evaluations that
// are nested in graphlets are traversed as well, so that the outcomes
// of all keys that are part of the build are returned.
//
// Keys that failed to evaluate are left out. The outcomes of builds that
// failed thus only contain the part of the graph that was evaluated
// successfully.
//
// Outcomes only contain the messages of keys on which other keys depend.
// The keys that were requested (i.e.,
// bonanza.model.evaluation.Action.requested_keys) therefore need to be
// provided separately.
func ReadOutcomes[TReference object.BasicReference](
	ctx context.Context,
	readers *OutcomesReaders[TReference],
	referenceFormat object.ReferenceFormat,
	requestedKeys model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.KeysView], TReference],
	evaluations model_core.Message[protorecord.RepeatedMessage[model_evaluation_pb.EvaluationsView], TReference],
) (*Outcomes, error) {
	r := outcomesReader[TReference]{
		context:         ctx,
		readers:         readers,
		referenceFormat: referenceFormat,
		outcomes: Outcomes{
			KeyReferenceTypes: slices.Clone(keyReferenceTypes),
			Keys:              map[Key]Outcome{},
		},
		parentsSeen:   map[model_core.Decodable[object.LocalReference]]struct{}{},
		keyReferences: map[Key][]uint64{},
	}
	var errIter error
	for requestedKey := range btree.AllLeaves(ctx, readers.Keys, requestedKeys, &errIter) {
		if _, err := r.addKey(requestedKey); err != nil {
			return nil, util.StatusWrap(err, "Requested key")
		}
	}
	if errIter != nil {
		return nil, util.StatusWrap(errIter, "Failed to iterate requested keys")
	}
	if err := r.addEvaluations(evaluations); err != nil {
		return nil, err
	}
	for key, outcome := range r.outcomes.Keys {
		// Keys that were evaluated successfully can't depend on
		// ones that failed.
		for _, dependency := range outcome.Dependencies {
			if _, ok := r.outcomes.Keys[dependency]; !ok {
				return nil, status.Errorf(codes.InvalidArgument, "Key %016x depends on key %016x, for which no outcome is available", uint64(key), uint64(dependency))
			}
		}
		keyReferences, ok := r.keyReferences[key]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Key %016x was not requested, nor does any other key depend on it, which may be because the requested keys belong to a different evaluation", uint64(key))
		}
		outcome.KeyReferences = keyReferences
		r.outcomes.Keys[key] = outcome
	}
	return &r.outcomes, nil
}
