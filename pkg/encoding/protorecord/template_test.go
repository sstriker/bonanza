package protorecord_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	"bonanza.build/pkg/proto/encoding/protorecord/testlinks"
	"bonanza.build/pkg/proto/encoding/protorecord/testmessages"
	"bonanza.build/pkg/proto/encoding/protorecord/testtemplates"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// countLeaves counts the leaves of a tree. As it is generic, it can be
// used for any instance of template Tree.
func countLeaves[TLeaf messagetype.TemplateArgument[TLeaf], TSummary messagetype.TemplateArgument[TSummary]](tree testtemplates.TreeView[TLeaf, TSummary]) int {
	switch tree.WhichLevel() {
	case testtemplates.Tree_Leaf_case:
		return 1
	case testtemplates.Tree_Parent_case:
		count := 0
		for child := range tree.GetParent().GetChildren().Values() {
			count += countLeaves(child)
		}
		return count
	default:
		return 0
	}
}

func TestTemplate(t *testing.T) {
	scalars := func(s string) protorecord.Built[testmessages.ScalarsView] {
		return (&testmessages.ScalarsBuilder{}).SetString_(s).Build()
	}
	annotation := func(s string) protorecord.Built[testmessages.AnnotationView] {
		return (&testmessages.AnnotationBuilder{}).SetText(s).Build()
	}
	leaf := func(s string) protorecord.Built[testtemplates.ScalarsTreeView] {
		return (&testtemplates.ScalarsTreeBuilder{}).SetLeaf(scalars(s)).Build()
	}

	// A tree having a parent with two leaves, one of which is a
	// parent itself.
	tree := (&testtemplates.ScalarsTreeBuilder{}).
		SetParent(
			(&testtemplates.ScalarsTree_ParentBuilder{}).
				SetChildren(protorecord.BuildRepeatedMessage(leaf("a"), (&testtemplates.ScalarsTreeBuilder{}).
					SetParent(
						(&testtemplates.ScalarsTree_ParentBuilder{}).
							SetChildren(protorecord.BuildRepeatedMessage(leaf("b"), leaf("c"))).
							SetSummary(annotation("b-c")).
							Build(),
					).
					Build())).
				SetSummary(annotation("a-c")).
				SetLink(new(testlinks.Link(0))).
				Build(),
		).
		SetAllLeaves(protorecord.BuildRepeatedMessage(scalars("a"), scalars("b"))).
		Build()

	container := (&testtemplates.ContainerBuilder{}).
		SetTree(tree).
		SetPairs(protorecord.BuildRepeatedMessage((&testtemplates.PairBuilder[testmessages.ScalarsView, testtemplates.ScalarsTreeView]{}).
			SetFirst(scalars("first")).
			SetSecond(leaf("second")).
			Build())).
		SetNestedPair(
			(&testtemplates.PairBuilder[
				testtemplates.Container_AnnotationPairView,
				testmessages.AnnotationView,
			]{}).
				SetFirst(
					(&testtemplates.Container_AnnotationPairBuilder{}).
						SetFirst(annotation("inner")).
						Build(),
				).
				SetSecond(annotation("outer")).
				Build(),
		).
		SetPlain(scalars("plain")).
		Build()
	data := util.Must(protorecord.Marshal(container))

	t.Run("Accessors", func(t *testing.T) {
		v, err := protorecord.Parse[testtemplates.ContainerView](data, 1)
		require.NoError(t, err)
		require.True(t, v.ContainsLinks())
		require.False(t, v.HasUnknownFields())

		tree := v.GetTree()
		require.Equal(t, 3, countLeaves(tree))
		require.Equal(t, testtemplates.Tree_Parent_case, tree.WhichLevel())
		parent := tree.GetParent()
		require.Equal(t, "a-c", parent.GetSummary().GetText())
		link, ok := parent.GetLink()
		require.True(t, ok)
		require.Equal(t, testlinks.Link(0), link)
		require.Equal(t, "a", parent.GetChildren().At(0).GetLeaf().GetString_())
		require.Equal(t, "c", parent.GetChildren().At(1).GetParent().GetChildren().At(1).GetLeaf().GetString_())

		require.Equal(t, 2, tree.GetAllLeaves().Len())

		pair := v.GetPairs().At(0)
		require.Equal(t, "first", pair.GetFirst().GetString_())
		require.Equal(t, "second", pair.GetSecond().GetLeaf().GetString_())
		require.Equal(t, "inner", v.GetNestedPair().GetFirst().GetFirst().GetText())
		require.Equal(t, "outer", v.GetNestedPair().GetSecond().GetText())
		require.Equal(t, "plain", v.GetPlain().GetString_())
	})

	t.Run("Type", func(t *testing.T) {
		// Types of instances of templates are derived from the
		// types of their type arguments, and are named using
		// their canonical form, regardless of aliases.
		const (
			scalars    = "bonanza.encoding.protorecord.testmessages.Scalars"
			annotation = "bonanza.encoding.protorecord.testmessages.Annotation"
			pair       = "bonanza.encoding.protorecord.testtemplates.Pair"
			tree       = "bonanza.encoding.protorecord.testtemplates.Tree"
		)
		require.Equal(t, tree+"<"+scalars+","+annotation+">", protorecord.ToView(testtemplates.ScalarsTreeView{}.Type()).String())
		require.Equal(t, tree+"<"+scalars+","+annotation+">.Parent", protorecord.ToView(testtemplates.ScalarsTree_ParentView{}.Type()).String())
		require.Equal(
			t,
			pair+"<"+pair+"<"+annotation+","+annotation+">,"+tree+"<"+scalars+","+annotation+">>",
			protorecord.ToView(testtemplates.PairView[testtemplates.PairView[testmessages.AnnotationView, testmessages.AnnotationView], testtemplates.ScalarsTreeView]{}.Type()).String(),
		)

		// The short form of types should omit the names of
		// packages, including those of type arguments.
		require.Equal(t, "Tree<Scalars,Annotation>.Parent", protorecord.ToView(testtemplates.ScalarsTree_ParentView{}.Type()).ShortString())
		require.Equal(
			t,
			"Pair<Pair<Annotation,Annotation>,Tree<Scalars,Annotation>>",
			protorecord.ToView(testtemplates.PairView[testtemplates.PairView[testmessages.AnnotationView, testmessages.AnnotationView], testtemplates.ScalarsTreeView]{}.Type()).ShortString(),
		)

		// Types of messages that aren't instances of templates
		// consist of a name only.
		require.Equal(
			t,
			util.Must(protorecord.NewKey(messagetype.NewType("bonanza.encoding.protorecord.testmessages", messagetype.NewMessage("Scalars")))),
			util.Must(protorecord.NewKey(testmessages.ScalarsView{}.Type())),
		)

		// Types of instances can be compared.
		require.Equal(
			t,
			util.Must(protorecord.NewKey(testtemplates.ScalarsTreeView{}.Type())),
			util.Must(protorecord.NewKey(testtemplates.TreeView[testmessages.ScalarsView, testmessages.AnnotationView]{}.Type())),
		)
		require.NotEqual(
			t,
			util.Must(protorecord.NewKey(testtemplates.ScalarsTreeView{}.Type())),
			util.Must(protorecord.NewKey(testtemplates.TreeView[testmessages.AnnotationView, testmessages.ScalarsView]{}.Type())),
		)
	})

	t.Run("LinkOutOfBounds", func(t *testing.T) {
		// Links contained in fields whose type is an instance
		// of a template should be validated.
		_, err := protorecord.Parse[testtemplates.ContainerView](data, 0)
		require.Error(t, err)
	})

	t.Run("InvalidTypeArgument", func(t *testing.T) {
		// Fields whose type is a type parameter should be
		// validated against the schema of the type argument.
		// Field 1 of Annotation is a string, while it is a
		// boolean for Scalars. Booleans are stored as bitmasks,
		// which never end with a zero byte.
		data := util.Must(protorecord.Marshal((&testtemplates.TreeBuilder[testmessages.AnnotationView, testmessages.AnnotationView]{}).
			SetLeaf(annotation("not a boolean\x00")).
			Build()))
		_, err := protorecord.Parse[testtemplates.TreeView[testmessages.AnnotationView, testmessages.AnnotationView]](data, 0)
		require.NoError(t, err)
		_, err = protorecord.Parse[testtemplates.ScalarsTreeView](data, 0)
		require.Error(t, err)
	})

	t.Run("UnknownFields", func(t *testing.T) {
		// Unknown fields contained in messages whose type is a
		// type argument should be detected. Field 4 of Scalars
		// is unknown to Annotation.
		unknownAnnotation := util.Must(protorecord.Parse[testmessages.AnnotationView](
			util.Must(protorecord.Marshal((&testmessages.ScalarsBuilder{}).SetInt64(5).Build())),
			0,
		))
		pair := (&testtemplates.PairBuilder[testmessages.ScalarsView, testmessages.AnnotationView]{}).
			SetFirst(scalars("first")).
			SetSecond(protorecordtest.EmbedWithSameLinks(unknownAnnotation)).
			Build()
		_, err := protorecord.NewKey(pair)
		require.EqualError(t, err, "message contains fields that are unknown to the schema")
		require.True(t, protorecord.ToView(pair).HasUnknownFields())

		// Without unknown fields, instances of templates can be
		// converted to keys.
		key := util.Must(protorecord.NewKey(
			(&testtemplates.PairBuilder[testmessages.ScalarsView, testmessages.AnnotationView]{}).
				SetFirst(scalars("first")).
				SetSecond(annotation("second")).
				Build(),
		))
		require.Equal(t, "second", key.View().GetSecond().GetText())
	})
}

// requireSameField checks that a function that is generated to obtain a
// field of an instance of a template returns the same value as accessing
// the field through the getters of the view.
func requireSameField[TView protorecord.ParsableView[TView], TValue any](t *testing.T, data []byte, generated, getters func(TView) (TValue, bool)) bool {
	view, err := protorecord.Parse[TView](data, 2)
	if err != nil {
		return false
	}
	expectedValue, expectedOK := getters(view)
	actualValue, actualOK := generated(view)
	require.Equal(t, expectedOK, actualOK, "message %x", data)
	require.Equal(t, expectedValue, actualValue, "message %x", data)
	return expectedOK
}

func TestTemplateAliasGetters(t *testing.T) {
	// The number of times the fields were found to be set.
	var scalarsLeafCount, firstCount, secondCount int
	requireSame := func(data []byte) {
		// Scalars contains multiple fields, so its view should
		// be returned.
		if requireSameField(t, data, testtemplates.GetScalarsTreeLeaf, func(v testtemplates.ScalarsTreeView) (testmessages.ScalarsView, bool) {
			return v.GetLeaf(), v.GetLeaf().IsSet()
		}) {
			scalarsLeafCount++
		}
		// Annotation only contains a string, so it should be
		// returned directly.
		if requireSameField(t, data, testtemplates.GetContainer_AnnotationPairFirst, func(v testtemplates.Container_AnnotationPairView) (string, bool) {
			return v.GetFirst().GetText(), v.GetFirst().IsSet()
		}) {
			firstCount++
		}
		if requireSameField(t, data, testtemplates.GetContainer_AnnotationPairSecond, func(v testtemplates.Container_AnnotationPairView) (string, bool) {
			return v.GetSecond().GetText(), v.GetSecond().IsSet()
		}) {
			secondCount++
		}
		// Scalars of other types.
		requireSameField(t, data, testtemplates.GetBoolBytesPairFirst, func(v testtemplates.BoolBytesPairView) (bool, bool) {
			return v.GetFirst().GetValue(), v.GetFirst().IsSet()
		})
		requireSameField(t, data, testtemplates.GetBoolBytesPairSecond, func(v testtemplates.BoolBytesPairView) ([]byte, bool) {
			return v.GetSecond().GetValue(), v.GetSecond().IsSet()
		})
		requireSameField(t, data, testtemplates.GetInt64FloatPairFirst, func(v testtemplates.Int64FloatPairView) (int64, bool) {
			return v.GetFirst().GetValue(), v.GetFirst().IsSet()
		})
		// Compare the bits of floating point numbers, as NaN is
		// not equal to itself.
		requireSameField(t, data, func(v testtemplates.Int64FloatPairView) (uint32, bool) {
			value, ok := testtemplates.GetInt64FloatPairSecond(v)
			return math.Float32bits(value), ok
		}, func(v testtemplates.Int64FloatPairView) (uint32, bool) {
			return math.Float32bits(v.GetSecond().GetValue()), v.GetSecond().IsSet()
		})
		requireSameField(t, data, testtemplates.GetColorExplicitPresencePairFirst, func(v testtemplates.ColorExplicitPresencePairView) (testmessages.Color, bool) {
			return v.GetFirst().GetColor(), v.GetFirst().IsSet()
		})
		// The value of a field having explicit presence does not
		// indicate whether it is set, so the view should be
		// returned.
		requireSameField(t, data, testtemplates.GetColorExplicitPresencePairSecond, func(v testtemplates.ColorExplicitPresencePairView) (testtemplates.OnlyExplicitPresenceView, bool) {
			return v.GetSecond(), v.GetSecond().IsSet()
		})
	}

	// All messages of up to two bytes, and ones consisting of three
	// bytes that hold either of the fields.
	requireSame(nil)
	for c := range 256 {
		requireSame([]byte{byte(c)})
		for d := range 256 {
			requireSame([]byte{byte(c), byte(d)})
			requireSame([]byte{0x04, byte(c), byte(d)})
			requireSame([]byte{0x08, byte(c), byte(d)})
		}
	}

	annotation := func(s string) protorecord.Built[testmessages.AnnotationView] {
		return (&testmessages.AnnotationBuilder{}).SetText(s).Build()
	}
	messages := [][]byte{
		// An annotation whose text is stored using a schema in
		// which the field is repeated.
		protorecord.AppendList(
			[]byte{0x04, 0x04 | byte(protorecord.FieldLayoutListOfFlaggedElements)},
			[]int{5, 5},
			protorecord.NoLinks,
			func(dst []byte, i int) []byte {
				return append(dst, []string{"Hello", "world"}[i]...)
			},
		),
		// An annotation that contains an unknown field.
		util.Must(protorecord.Marshal(
			(&testtemplates.PairBuilder[testtemplates.Container_AnnotationPairView, testmessages.AnnotationView]{}).
				SetFirst((&testtemplates.Container_AnnotationPairBuilder{}).
					SetFirst(annotation("Hello")).
					SetSecond(annotation("world")).
					Build()).
				Build(),
		)),
		util.Must(protorecord.Marshal((&testtemplates.Container_AnnotationPairBuilder{}).SetFirst(annotation("Hello")).Build())),
		util.Must(protorecord.Marshal((&testtemplates.Container_AnnotationPairBuilder{}).SetSecond(annotation("Hello")).Build())),
		util.Must(protorecord.Marshal((&testtemplates.Container_AnnotationPairBuilder{}).SetFirst(annotation("Hello")).SetSecond(annotation("world")).Build())),
		util.Must(protorecord.Marshal((&testtemplates.ScalarsTreeBuilder{}).SetLeaf((&testmessages.ScalarsBuilder{}).SetBool(true).Build()).Build())),
		util.Must(protorecord.Marshal((&testtemplates.ScalarsTreeBuilder{}).SetLeaf((&testmessages.ScalarsBuilder{}).SetInt32(5).SetString_("Hello").Build()).Build())),
	}
	for i, message := range messages[:2] {
		oldFirstCount := firstCount
		requireSame(message)
		require.Equal(t, oldFirstCount+1, firstCount, "message %d", i)
	}

	// Corrupt messages, so that all kinds of malformed records are
	// covered as well.
	random := rand.New(rand.NewPCG(1, 2))
	for range 100000 {
		data := append([]byte(nil), messages[random.IntN(len(messages))]...)
		for range random.IntN(4) {
			data[random.IntN(len(data))] = byte(random.Uint32())
		}
		requireSame(data)
	}
	require.Greater(t, scalarsLeafCount, 1000)
	require.Greater(t, firstCount, 1000)
	require.Greater(t, secondCount, 1000)
}
