package starlark

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	pg_label "bonanza.build/pkg/label"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/starlark/unpack"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// commandLineOptionRepoRootPackage is the package that labels of the
// fictive //command_line_option package are resolved against. Bazel
// uses this package to refer to integrated command line options. We map
// it to a package under @bazel_tools containing regular user defined
// build settings.
var commandLineOptionRepoRootPackage = util.Must(pg_label.NewCanonicalPackage("@@bazel_tools+"))

// GetApparentBuildSettingLabel converts a string containing the label
// of a build setting that is read or written by a transition to an
// apparent label.
func GetApparentBuildSettingLabel(transitionPackage pg_label.CanonicalPackage, buildSettingLabel string) (pg_label.ApparentLabel, error) {
	pkg := transitionPackage
	if strings.HasPrefix(buildSettingLabel, "//command_line_option:") {
		pkg = commandLineOptionRepoRootPackage
	}
	return pkg.AppendLabel(buildSettingLabel)
}

// TransitionOutput is the value that a transition assigns to a build
// setting. The value has not been canonicalized to the type of the
// build setting yet.
type TransitionOutput struct {
	BuildSettingLabel pg_label.ResolvedLabel
	Value             eval.Value
}

type buildSettingLabelUnpackerInto struct {
	transitionPackage pg_label.CanonicalPackage
}

// newBuildSettingLabelUnpackerInto creates an unpacker for the label
// of a build setting that is written by a transition declared in a
// given package. The label is resolved immediately.
func newBuildSettingLabelUnpackerInto(transitionPackage pg_label.CanonicalPackage) unpack.UnpackerInto[pg_label.ResolvedLabel] {
	return buildSettingLabelUnpackerInto{
		transitionPackage: transitionPackage,
	}
}

func (ui buildSettingLabelUnpackerInto) UnpackInto(thread *eval.Thread, v eval.Value, dst *pg_label.ResolvedLabel) error {
	var buildSettingLabel string
	if err := unpack.String.UnpackInto(thread, v, &buildSettingLabel); err != nil {
		return err
	}
	labelResolver := thread.Local(LabelResolverKey)
	if labelResolver == nil {
		return fmt.Errorf("build setting label %#v cannot be resolved from within this context", buildSettingLabel)
	}
	apparentLabel, err := GetApparentBuildSettingLabel(ui.transitionPackage, buildSettingLabel)
	if err != nil {
		return fmt.Errorf("invalid build setting label %#v: %w", buildSettingLabel, err)
	}
	resolvedLabel, err := pg_label.Resolve(labelResolver.(pg_label.Resolver), ui.transitionPackage.GetCanonicalRepo(), apparentLabel)
	if err != nil {
		return fmt.Errorf("build setting label %#v: %w", buildSettingLabel, err)
	}
	*dst = resolvedLabel
	return nil
}

func (ui buildSettingLabelUnpackerInto) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	// Keep the label as written, as resolved labels that refer to
	// unknown repos cannot be parsed as labels again.
	var l pg_label.ResolvedLabel
	if err := ui.UnpackInto(thread, v, &l); err != nil {
		return nil, err
	}
	return v, nil
}

func (buildSettingLabelUnpackerInto) GetConcatenationOperator() syntax.Token {
	return 0
}

// TransitionOutputConfiguration is one of the configurations returned
// by a transition's implementation function. Outputs are keyed by the
// build setting labels, as unpacked by the label unpacker provided to
// NewTransitionOutputConfigurationsUnpackerInto().
type TransitionOutputConfiguration[TLabel comparable] struct {
	Key     string
	Outputs map[TLabel]eval.Value
}

type transitionOutputConfigurationsUnpackerInto[TLabel comparable] struct {
	labelUnpacker unpack.UnpackerInto[TLabel]
}

// NewTransitionOutputConfigurationsUnpackerInto creates an unpacker for
// the return value of a transition's implementation function. A 1:1
// transition returns a single dict of build setting values, while a
// 1:2+ transition returns a list or a dict of such dicts. The labels of
// the build settings are unpacked using the provided unpacker. The
// resulting list is sorted by key.
func NewTransitionOutputConfigurationsUnpackerInto[TLabel comparable](labelUnpacker unpack.UnpackerInto[TLabel]) unpack.UnpackerInto[[]TransitionOutputConfiguration[TLabel]] {
	return transitionOutputConfigurationsUnpackerInto[TLabel]{
		labelUnpacker: labelUnpacker,
	}
}

func (ui transitionOutputConfigurationsUnpackerInto[TLabel]) UnpackInto(thread *eval.Thread, v eval.Value, dst *[]TransitionOutputConfiguration[TLabel]) error {
	outputsUnpackerInto := unpack.Dict(ui.labelUnpacker, unpack.Any)
	var configurations map[string]map[TLabel]eval.Value
	switch typedV := v.(type) {
	case eval.List, eval.Tuple:
		// 1:2+ transition in the form of a list.
		var outputsList []map[TLabel]eval.Value
		if err := unpack.List(outputsUnpackerInto).UnpackInto(thread, typedV, &outputsList); err != nil {
			return err
		}
		configurations = make(map[string]map[TLabel]eval.Value, len(outputsList))
		for i, outputs := range outputsList {
			configurations[strconv.FormatInt(int64(i), 10)] = outputs
		}
	case eval.Dict:
		// If the implementation function returns a dict, this
		// can either be a 1:1 transition or a 1:2+ transition
		// in the form of a dictionary of dictionaries. Check
		// whether the return value is a dict of dicts.
		gotEntries := false
		dictOfDicts := true
		var errIter error
		for _, value := range typedV.Items(thread, &errIter) {
			gotEntries = true
			if _, ok := value.(eval.Dict); !ok {
				dictOfDicts = false
				break
			}
		}
		if errIter != nil {
			return errIter
		}
		if gotEntries && dictOfDicts {
			// 1:2+ transition in the form of a dictionary.
			if err := unpack.Dict(unpack.String, outputsUnpackerInto).UnpackInto(thread, typedV, &configurations); err != nil {
				return err
			}
		} else {
			// 1:1 transition. Like in Bazel, its configuration
			// has key "", which is also the key of an edge
			// without a transition.
			var outputs map[TLabel]eval.Value
			if err := outputsUnpackerInto.UnpackInto(thread, typedV, &outputs); err != nil {
				return err
			}
			configurations = map[string]map[TLabel]eval.Value{
				"": outputs,
			}
		}
	default:
		return fmt.Errorf("got %s, want list or dict", v.Type())
	}

	sortedConfigurations := make([]TransitionOutputConfiguration[TLabel], 0, len(configurations))
	for key, outputs := range configurations {
		sortedConfigurations = append(sortedConfigurations, TransitionOutputConfiguration[TLabel]{
			Key:     key,
			Outputs: outputs,
		})
	}
	slices.SortFunc(sortedConfigurations, func(a, b TransitionOutputConfiguration[TLabel]) int {
		return strings.Compare(a.Key, b.Key)
	})
	*dst = sortedConfigurations
	return nil
}

func (ui transitionOutputConfigurationsUnpackerInto[TLabel]) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var configurations []TransitionOutputConfiguration[TLabel]
	if err := ui.UnpackInto(thread, v, &configurations); err != nil {
		return nil, err
	}
	return v, nil
}

func (transitionOutputConfigurationsUnpackerInto[TLabel]) GetConcatenationOperator() syntax.Token {
	return 0
}
