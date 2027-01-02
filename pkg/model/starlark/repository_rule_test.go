package starlark_test

import (
	"testing"

	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestRepositoryRuleCall(t *testing.T) {
	// Calling a repository rule should register a repo without
	// loading the definition of the repository rule. Labels that are
	// provided as strings should not be resolved, as they may refer
	// to repos that have not been declared yet.
	thread := newTestThread(t)
	repositoryRule, err := model_starlark.DecodeValue[object.LocalReference, model_core.NoopReferenceMetadata](
		thread,
		model_core.NewSimpleMessage[object.LocalReference](model_core.MustBuildView[model_starlark_pb.ValueView]((&model_starlark_pb.ValueBuilder{}).
			SetRepositoryRule((&model_starlark_pb.RepositoryRuleBuilder{}).
				SetReference("@@rules+//:defs.bzl%my_repository_rule").Build()))),
		/* currentIdentifier = */ nil,
	)
	require.NoError(t, err)

	repos := map[string]model_core.PatchedMessage[*model_starlark_pb.RepoBuilder, model_core.NoopReferenceMetadata]{}
	thread.SetLocal(model_starlark.RepoRegistrarKey, model_starlark.NewRepoRegistrar(repos))
	thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@rules+//ext")))
	thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.NoopReferenceMetadata]{
		Context:                  t.Context(),
		ObjectCreators:           model_starlark.NewValueCreators[model_core.NoopReferenceMetadata](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
		ObjectManager:            discardingObjectManager{},
		ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
	})

	_, err = eval.Call(thread, repositoryRule, eval.Args{
		Named: namedArgs("name", eval.String("hub"), "dep", eval.String("@impl//:f")),
	})
	require.NoError(t, err)
	require.Contains(t, repos, "hub")
	repo, err := toTopLevelView[model_starlark_pb.RepoView](repos["hub"], nil)
	require.NoError(t, err)
	definition := repo.Message.GetDefinition()
	require.Equal(t, "@@rules+//:defs.bzl%my_repository_rule", definition.GetRepositoryRuleIdentifier())
	require.Equal(t, "@@rules+//ext", definition.GetLabelBasePackage())
	require.Equal(t, []string{"dep"}, definition.GetAttrValues().GetKeys().ToSlice())
	require.Equal(t, "@impl//:f", mustGetString(definition.GetAttrValues().GetValues().At(0).GetLeaf()))

	_, err = eval.Call(thread, repositoryRule, eval.Args{
		Positional: []eval.Value{eval.String("hub")},
	})
	require.ErrorContains(t, err, "my_repository_rule: got 1 positional arguments, want 0")

	_, err = eval.Call(thread, repositoryRule, eval.Args{})
	require.ErrorContains(t, err, "my_repository_rule: missing name argument")
}

func TestRepositoryRuleReservedAttr(t *testing.T) {
	// The name of the repo is provided implicitly, meaning that
	// repository rules cannot declare an attribute for it.
	_, err := execBzlFile(
		newTestThread(t),
		util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl")),
		`
def _impl(rctx):
    pass

my_repository_rule = repository_rule(implementation = _impl, attrs = {"name": attr.string()})
`,
		nil,
	)
	require.ErrorContains(t, err, `repository rule uses attribute with reserved name "name"`)
}
