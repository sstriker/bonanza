package starlark

import (
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	pg_label "bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"
)

type repositoryRule[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	LateNamedValue
	definition RepositoryRuleDefinition[TReference, TMetadata]
}

var (
	_ eval.Callable                                                       = (*repositoryRule[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ EncodableValue[object.LocalReference, model_core.ReferenceMetadata] = (*repositoryRule[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ NamedGlobal                                                         = (*repositoryRule[object.LocalReference, model_core.ReferenceMetadata])(nil)
)

// NewRepositoryRule creates a Starlark repository_rule object. The
// resulting object can be called to register a repository.
//
// The definition may be omitted if the repository rule was reloaded from
// storage, as calling it only requires its identifier. The definition is
// obtained when the resulting repo is fetched.
func NewRepositoryRule[TReference any, TMetadata model_core.ReferenceMetadata](identifier *pg_label.CanonicalStarlarkIdentifier, definition RepositoryRuleDefinition[TReference, TMetadata]) eval.Value {
	return &repositoryRule[TReference, TMetadata]{
		LateNamedValue: LateNamedValue{
			Identifier: identifier,
		},
		definition: definition,
	}
}

// Repr writes the representation of the value.
func (repositoryRule[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<repository_rule>")
	return nil
}

func (repositoryRule[TReference, TMetadata]) Type() string {
	return "repository_rule"
}

func (repositoryRule[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (rr *repositoryRule[TReference, TMetadata]) Name() string {
	if rr.Identifier == nil {
		return "repository_rule"
	}
	return rr.Identifier.GetStarlarkIdentifier().String()
}

// RepoRegistrarKey is a Starlark thread local variable key that is used
// by repository rule objects to obtain the RepoRegistrar object
// belonging to the module extension that is currently being evaluated.
// If this thread local variable is not set, it is not possible to
// register repositories from within the current context.
const RepoRegistrarKey = "repo_registrar"

func (rr *repositoryRule[TReference, TMetadata]) CallInternal(thread *eval.Thread, args eval.Args) (eval.Value, error) {
	if rr.Identifier == nil {
		return nil, errors.New("repository rule does not have a name")
	}
	repoRegistrarValue := thread.Local(RepoRegistrarKey)
	if repoRegistrarValue == nil {
		return nil, fmt.Errorf("repository rule cannot be invoked from within this context")
	}
	repoRegistrar := repoRegistrarValue.(*RepoRegistrar[TMetadata])

	if len(args.Positional) > 0 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want 0", rr.Name(), len(args.Positional))
	}
	var name *pg_label.ApparentRepo
	attrs := make(map[string]eval.Value, len(args.Named))
	for _, arg := range args.Named {
		if arg.Name == "name" {
			if err := unpack.Pointer(unpack.ApparentRepo).UnpackInto(thread, arg.Value, &name); err != nil {
				return nil, fmt.Errorf("%s: for parameter %s: %w", rr.Name(), arg.Name, err)
			}
		} else {
			attrs[arg.Name] = arg.Value
		}
	}
	if name == nil {
		return nil, fmt.Errorf("%s: missing name argument", rr.Name())
	}

	// Labels provided as strings may refer to repos that are
	// declared later on by the same module extension. Store the
	// attributes as is, so that they can be canonicalized when the
	// repo is fetched.
	attrValues, err := EncodeStructFields(
		thread,
		attrs,
		thread.Local(ValueEncodingOptionsKey).(*ValueEncodingOptions[TReference, TMetadata]),
	)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rr.Name(), err)
	}

	nameStr := name.String()
	return eval.None, repoRegistrar.registerRepo(
		nameStr,
		model_core.NewPatchedMessage(
			(&model_starlark_pb.RepoBuilder{}).
				SetName(nameStr).
				SetDefinition((&model_starlark_pb.Repo_DefinitionBuilder{}).
					SetRepositoryRuleIdentifier(rr.Identifier.String()).
					SetAttrValues(attrValues.Message.Build()).
					SetLabelBasePackage(thread.Local(CanonicalPackageKey).(pg_label.CanonicalPackage).String()).Build()),
			attrValues.Patcher,
		),
	)
}

// EncodeValue encodes the value to a Value message.
func (rr *repositoryRule[TReference, TMetadata]) EncodeValue(thread *eval.Thread, currentIdentifier *pg_label.CanonicalStarlarkIdentifier, ec *ValueEncodingContext[TReference, TMetadata]) (EncodedValue[TMetadata], error) {
	if rr.Identifier == nil {
		return EncodedValue[TMetadata]{}, errors.New("repository_rule does not have a name")
	}
	if currentIdentifier == nil || *currentIdentifier != *rr.Identifier {
		// Not the canonical identifier under which this
		// repository rule is known. Emit a reference.
		return newSimpleEncodedValue[TMetadata](
			(&model_starlark_pb.ValueBuilder{}).SetRepositoryRule(
				(&model_starlark_pb.RepositoryRuleBuilder{}).SetReference(rr.Identifier.String()).Build(),
			),
		), nil
	}

	definition, err := rr.definition.Encode(thread, ec)
	if err != nil {
		return EncodedValue[TMetadata]{}, err
	}
	return newEncodedValue(
		(&model_starlark_pb.ValueBuilder{}).SetRepositoryRule(
			(&model_starlark_pb.RepositoryRuleBuilder{}).SetDefinition(definition.Message.Build()).Build(),
		),
		definition.Patcher,
	), nil
}

// RepositoryRuleDefinition contains the definition of a repository
// rule.
type RepositoryRuleDefinition[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	Encode(thread *eval.Thread, ec *ValueEncodingContext[TReference, TMetadata]) (model_core.PatchedMessage[*model_starlark_pb.RepositoryRule_DefinitionBuilder, TMetadata], error)
}

type starlarkRepositoryRuleDefinition[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	implementation eval.Function
	attrs          map[pg_label.StarlarkIdentifier]*Attr[TReference, TMetadata]
}

// NewStarlarkRepositoryRuleDefinition creates a
// RepositoryRuleDefinition object that is backed by Starlark values.
// This is called when a repository rule object is created from within
// Starlark code.
func NewStarlarkRepositoryRuleDefinition[TReference any, TMetadata model_core.ReferenceMetadata](implementation eval.Function, attrs map[pg_label.StarlarkIdentifier]*Attr[TReference, TMetadata]) RepositoryRuleDefinition[TReference, TMetadata] {
	return &starlarkRepositoryRuleDefinition[TReference, TMetadata]{
		implementation: implementation,
		attrs:          attrs,
	}
}

func (rrd *starlarkRepositoryRuleDefinition[TReference, TMetadata]) Encode(thread *eval.Thread, ec *ValueEncodingContext[TReference, TMetadata]) (model_core.PatchedMessage[*model_starlark_pb.RepositoryRule_DefinitionBuilder, TMetadata], error) {
	implementation, err := EncodeFunction(thread, rrd.implementation, ec)
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.RepositoryRule_DefinitionBuilder, TMetadata]{}, err
	}
	patcher := implementation.Patcher

	namedAttrs, err := encodeNamedAttrs(thread, rrd.attrs, ec)
	if err != nil {
		patcher.Discard()
		return model_core.PatchedMessage[*model_starlark_pb.RepositoryRule_DefinitionBuilder, TMetadata]{}, err
	}

	definition := (&model_starlark_pb.RepositoryRule_DefinitionBuilder{}).
		SetImplementation(implementation.Message)
	definition.SetAttrs(protorecord.BuildAll(namedAttrs.Merge(patcher)))
	return model_core.NewPatchedMessage(definition, patcher), nil
}
