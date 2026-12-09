package analysis

import (
	"maps"
	"slices"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"
)

// repositoryOS is the repository_os object that is exposed as
// module_ctx.os and repository_ctx.os. Properties of the repo platform
// are only requested when its attributes are read.
type repositoryOS[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	moduleOrRepositoryContext *moduleOrRepositoryContext[TReference, TMetadata]
}

var (
	_ eval.Value    = (*repositoryOS[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ eval.HasAttrs = (*repositoryOS[object.LocalReference, model_core.ReferenceMetadata])(nil)
)

// Repr writes the representation of the value.
func (repositoryOS[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<repository_os>")
	return nil
}

func (repositoryOS[TReference, TMetadata]) Type() string {
	return "repository_os"
}

func (repositoryOS[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (ro *repositoryOS[TReference, TMetadata]) Attr(thread *eval.Thread, name string) (eval.Value, error) {
	mrc := ro.moduleOrRepositoryContext
	switch name {
	case "arch":
		v := mrc.environment.GetRegisteredRepoPlatformOperatingSystemValue(&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder{})
		if !v.IsSet() {
			return nil, evaluation.ErrMissingDependency
		}
		return eval.String(v.Message.GetArch()), nil
	case "environ":
		// TODO: Looking up a single variable in this dict causes
		// the module extension or repository rule to depend on
		// all environment variables. Request variables
		// individually, like getenv() does.
		if err := mrc.maybeGetRepoEnvironmentVariables(); err != nil {
			return nil, err
		}
		repoEnvironmentVariables := mrc.repoEnvironmentVariables
		environEntries := make([][2]eval.Value, 0, len(repoEnvironmentVariables))
		for _, variableName := range slices.Sorted(maps.Keys(repoEnvironmentVariables)) {
			environEntries = append(environEntries, [2]eval.Value{eval.String(variableName), eval.String(repoEnvironmentVariables[variableName])})
		}
		return eval.NewImmutableDict(thread, environEntries)
	case "name":
		v := mrc.environment.GetRegisteredRepoPlatformOperatingSystemValue(&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder{})
		if !v.IsSet() {
			return nil, evaluation.ErrMissingDependency
		}
		return eval.String(v.Message.GetName()), nil
	default:
		return nil, eval.NoSuchAttrError{Value: ro, Name: name}
	}
}

func (repositoryOS[TReference, TMetadata]) AttrNames(*eval.Thread) ([]string, error) {
	return []string{
		"arch",
		"environ",
		"name",
	}, nil
}
