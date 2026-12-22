package main

import (
	"testing"

	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestParsePolicy(t *testing.T) {
	for spec, expected := range map[string]namedPolicy{
		"abstract":                      {name: "abstract"},
		"main":                          {name: "main", policy: buildersim.CachePolicy{MinimumGraphletHeight: 6, Lookups: true, Feedback: true}},
		"h6=height=6,lookups":           {name: "h6", policy: buildersim.CachePolicy{MinimumGraphletHeight: 6, Lookups: true}},
		"fb=feedback,height=2":          {name: "fb", policy: buildersim.CachePolicy{MinimumGraphletHeight: 2, Feedback: true}},
		"everything=":                   {name: "everything"},
		"lookups_only=lookups,height=0": {name: "lookups_only", policy: buildersim.CachePolicy{Lookups: true}},
	} {
		policy, err := parsePolicy(spec)
		require.NoError(t, err, spec)
		require.Equal(t, expected, policy, spec)
	}

	for _, spec := range []string{"unknown", "=lookups", "x=height=-1", "x=lookup"} {
		_, err := parsePolicy(spec)
		require.Error(t, err, spec)
	}
}

func TestGetSets(t *testing.T) {
	kt, err := newKeyTypes()
	require.NoError(t, err)
	references, err := kt.getReferences([]string{"RawActionResult", "HTTPFileContents"})
	require.NoError(t, err)

	rf := replayFlags{sets: stringList{"none=none", "impure=types:RawActionResult,HTTPFileContents"}}
	sets, err := rf.getSets(kt, nil)
	require.NoError(t, err)
	require.Len(t, sets, 2)
	require.Equal(t, "none", sets[0].name)
	require.Nil(t, sets[0].keys)
	require.Equal(t, "impure", sets[1].name)
	for _, reference := range references {
		require.True(t, sets[1].keys.Contains(model_evaluation_pb.KeyReferenceType_KEY_TYPE, reference))
	}
	require.False(t, rf.usesTrained())

	rf = replayFlags{sets: stringList{"x=types:NoSuchType"}}
	_, err = rf.getSets(kt, nil)
	require.Error(t, err)

	rf = replayFlags{sets: stringList{"t=trained+types:RawActionResult"}}
	require.True(t, rf.usesTrained())
}
