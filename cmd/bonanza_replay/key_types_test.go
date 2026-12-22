package main

import (
	"testing"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

// newTypedOutcomes creates the outcomes of a build whose keys have the
// provided types and dependencies. Keys are numbered from 1.
func newTypedOutcomes(t *testing.T, kt *keyTypes, keys []typedKey) *graphanalysis.Outcomes {
	outcomes := &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
			model_evaluation_pb.KeyReferenceType_KEY_TYPE,
		},
		Keys: map[graphanalysis.Key]graphanalysis.Outcome{},
	}
	for i, key := range keys {
		typeReferences, err := kt.getReferences([]string{key.typeName})
		require.NoError(t, err)
		outcomes.Keys[graphanalysis.Key(i+1)] = graphanalysis.Outcome{
			KeyReferences:  []uint64{uint64(i + 1), typeReferences[0]},
			ValueReference: uint64(100 + i),
			Dependencies:   key.dependencies,
		}
	}
	return outcomes
}

type typedKey struct {
	typeName     string
	dependencies []graphanalysis.Key
}

func TestKeyTypesIsLookup(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)
	outcomes := newTypedOutcomes(t, kt, []typedKey{
		/* 1 */ {"RawActionResult", nil},
		/* 2 */ {"ActionResult", []graphanalysis.Key{1}},
		/* 3 */ {"SourceTree", nil},
		/* 4 */ {"DirectoryAccessParameters", nil},
		/* 5 */ {"SourceTree", []graphanalysis.Key{3, 4}},
		/* 6 */ {"SourceTree", []graphanalysis.Key{3, 1}},
		/* 7 */ {"ConfiguredTarget", nil},
		/* 8 */ {"ConfiguredAspect", nil},
		/* 9 */ {"TargetProviders", []graphanalysis.Key{7}},
		/* 10 */ {"TargetProviders", []graphanalysis.Key{7, 8}},
		/* 11 */ {"RuleUsageIncomingEdgeTransition", nil},
		/* 12 */ {"StarlarkValueEncoders", nil},
		/* 13 */ {"TargetIncomingEdgeTransition", []graphanalysis.Key{11}},
		/* 14 */ {"TargetIncomingEdgeTransition", []graphanalysis.Key{11, 12}},
	})

	for key, expected := range map[graphanalysis.Key]bool{
		// Decided by computer.json.
		1: false,
		2: true,
		// Nested source trees are obtained from their parent.
		5: true,
		6: false,
		// Target providers without aspects.
		9:  true,
		10: false,
		// Transitions that perform Starlark work in older
		// recordings.
		13: true,
		14: false,
	} {
		require.Equal(t, expected, kt.isLookup(outcomes, key), "key %d", key)
	}
}

func TestKeyTypesGetName(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)
	outcomes := newTypedOutcomes(t, kt, []typedKey{{"HTTPFileContents", nil}})
	require.Equal(t, "HTTPFileContents", kt.getName(outcomes, getTypeIndex(outcomes), 1))

	outcome := outcomes.Keys[1]
	outcome.KeyReferences = []uint64{1, 0x1234}
	outcomes.Keys[1] = outcome
	require.Equal(t, "type_0000000000001234", kt.getName(outcomes, getTypeIndex(outcomes), 1))
}
