package starlark_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

type largeStringSource struct {
	*strings.Reader
}

func (s largeStringSource) SizeBytes() int64 {
	return s.Size()
}

func (s largeStringSource) ReadAt(t *eval.Thread, p []byte, off int64) error {
	_, err := s.Reader.ReadAt(p, off)
	return err
}

func TestVisitLabels(t *testing.T) {
	// Values that don't contain any labels should be skipped. This
	// includes strings that are too large to be kept in memory, which
	// may also reside in lists and dicts.
	thread := newTestThread(t)
	large := eval.NewLargeString(largeStringSource{strings.NewReader("large")})
	d := eval.NewDict()
	require.NoError(t, d.SetKey(
		thread,
		model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel("@@rules+//foo:bar"))),
		large,
	))
	var labels []string
	require.NoError(t, model_starlark.VisitLabels(
		thread,
		eval.NewList([]eval.Value{
			eval.Bool(true),
			eval.None,
			eval.String("small"),
			large,
			eval.NewList([]eval.Value{large}),
			d,
		}),
		nil,
		func(l label.ResolvedLabel) error {
			labels = append(labels, l.String())
			return nil
		},
	))
	require.Equal(t, []string{"@@rules+//foo:bar"}, labels)
}
