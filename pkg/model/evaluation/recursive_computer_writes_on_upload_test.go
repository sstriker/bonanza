package evaluation

import (
	"errors"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestWritesOnUpload(t *testing.T) {
	type (
		testKeyState   = KeyState[object.LocalReference, model_core.ReferenceMetadata]
		testValueState = valueState[object.LocalReference, model_core.ReferenceMetadata]
	)
	rc := &RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]{
		minimumCachedGraphletHeight: 4,
	}
	computed := func(height uint32, valueIsCached bool) testValueState {
		return &variableDependenciesComputedValueState[object.LocalReference, model_core.ReferenceMetadata]{
			variableDependencyValueState: variableDependencyValueState[object.LocalReference, model_core.ReferenceMetadata]{
				graphletHeight: height,
			},
			valueIsCached: valueIsCached,
		}
	}
	marshaled := func(height uint32, valueIsCached bool) testValueState {
		return &variableDependenciesMarshaledValueState[object.LocalReference, model_core.ReferenceMetadata]{
			variableDependencyValueState: variableDependencyValueState[object.LocalReference, model_core.ReferenceMetadata]{
				graphletHeight: height,
			},
			valueIsCached: valueIsCached,
		}
	}

	for _, tc := range []struct {
		name string
		ks   *testKeyState
		vs   testValueState
		// Results without and with mustUploadGraphlet set.
		writes, writesIfMustUploadGraphlet bool
	}{
		{"EarlyFailed", &testKeyState{}, &earlyFailedValueState[object.LocalReference, model_core.ReferenceMetadata]{err: errors.New("failure")}, false, false},
		{"EvaluationFailed", &testKeyState{}, &evaluationFailedValueState[object.LocalReference, model_core.ReferenceMetadata]{err: errors.New("failure")}, false, false},
		{"Tainted", &testKeyState{}, &taintedValueState[object.LocalReference, model_core.ReferenceMetadata]{}, false, false},
		{"NoDependencies", &testKeyState{}, &noDependenciesComputedValueState[object.LocalReference, model_core.ReferenceMetadata]{}, true, true},
		{"NoDependenciesLookup", &testKeyState{isLookup: true}, &noDependenciesComputedValueState[object.LocalReference, model_core.ReferenceMetadata]{}, false, false},
		{"NoDependenciesUploaded", &testKeyState{}, &noDependenciesUploadedValueState[object.LocalReference, model_core.ReferenceMetadata]{}, false, false},

		// Values are written unless they are cached or trivial
		// to compute. Graphlets are written if they are tall
		// enough, or must be uploaded.
		{"Computed", &testKeyState{}, computed(0, false), true, true},
		{"ComputedValueIsCached", &testKeyState{}, computed(3, true), false, true},
		{"ComputedValueIsCachedTall", &testKeyState{}, computed(4, true), true, true},
		{"ComputedLookup", &testKeyState{isLookup: true}, computed(3, false), false, true},
		{"ComputedLookupTall", &testKeyState{isLookup: true}, computed(4, false), true, true},
		{"Marshaled", &testKeyState{}, marshaled(0, false), true, true},
		{"MarshaledValueIsCached", &testKeyState{}, marshaled(3, true), false, true},
		{"MarshaledValueIsCachedTall", &testKeyState{}, marshaled(5, true), true, true},
		{"MarshaledLookup", &testKeyState{isLookup: true}, marshaled(0, false), false, true},

		// Impure keys only write the lookup results leading to
		// their claims, unless the claim was obtained from the
		// cache.
		{"ComputedImpure", &testKeyState{isImpure: true}, computed(4, false), true, true},
		{"ComputedImpureValueIsCached", &testKeyState{isImpure: true}, computed(4, true), false, false},
		{"MarshaledImpureValueIsCached", &testKeyState{isImpure: true}, marshaled(4, true), false, false},

		{"GraphletUploaded", &testKeyState{}, &variableDependenciesUploadedValueState[object.LocalReference, model_core.ReferenceMetadata]{}, false, false},
		{"Overridden", &testKeyState{}, &overriddenValueState[object.LocalReference, model_core.ReferenceMetadata]{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.writes, tc.vs.writesOnUpload(rc, tc.ks, false))
			require.Equal(t, tc.writesIfMustUploadGraphlet, tc.vs.writesOnUpload(rc, tc.ks, true))
		})
	}
}
