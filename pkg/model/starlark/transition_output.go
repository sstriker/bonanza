package starlark

import (
	"fmt"
	"maps"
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

// resolveBuildSettingLabel resolves the label of a build setting that
// is written by a transition declared in a given package.
func resolveBuildSettingLabel(labelResolver pg_label.Resolver, transitionPackage pg_label.CanonicalPackage, buildSettingLabel string) (pg_label.ResolvedLabel, error) {
	apparentLabel, err := GetApparentBuildSettingLabel(transitionPackage, buildSettingLabel)
	if err != nil {
		return pg_label.ResolvedLabel{}, fmt.Errorf("invalid build setting label %#v: %w", buildSettingLabel, err)
	}
	return pg_label.Resolve(labelResolver, transitionPackage.GetCanonicalRepo(), apparentLabel)
}

// ResolveTransitionOutputs resolves the labels of the build settings
// that a transition writes. The resulting list is sorted by label.
// Labels that are spelled differently, but resolve to the same build
// setting, are rejected.
func ResolveTransitionOutputs(labelResolver pg_label.Resolver, transitionPackage pg_label.CanonicalPackage, outputs map[string]eval.Value) ([]TransitionOutput, error) {
	resolvedOutputs := make([]TransitionOutput, 0, len(outputs))
	keys := make(map[pg_label.ResolvedLabel]string, len(outputs))
	for _, key := range slices.Sorted(maps.Keys(outputs)) {
		buildSettingLabel, err := resolveBuildSettingLabel(labelResolver, transitionPackage, key)
		if err != nil {
			return nil, err
		}
		if existingKey, ok := keys[buildSettingLabel]; ok {
			return nil, fmt.Errorf("keys %#v and %#v both refer to build setting %#v", existingKey, key, buildSettingLabel.String())
		}
		keys[buildSettingLabel] = key
		resolvedOutputs = append(resolvedOutputs, TransitionOutput{
			BuildSettingLabel: buildSettingLabel,
			Value:             outputs[key],
		})
	}
	slices.SortFunc(resolvedOutputs, func(a, b TransitionOutput) int {
		return strings.Compare(a.BuildSettingLabel.String(), b.BuildSettingLabel.String())
	})
	return resolvedOutputs, nil
}

// TransitionOutputConfiguration is one of the configurations returned
// by a transition's implementation function. Outputs are keyed by the
// build setting labels as written in the returned dict.
type TransitionOutputConfiguration struct {
	Key     string
	Outputs map[string]eval.Value
}

type transitionOutputConfigurationsUnpackerInto struct{}

// NewTransitionOutputConfigurationsUnpackerInto creates an unpacker for
// the return value of a transition's implementation function. A 1:1
// transition returns a single dict of build setting values, while a
// 1:2+ transition returns a list or a dict of such dicts. The resulting
// list is sorted by key.
func NewTransitionOutputConfigurationsUnpackerInto() unpack.UnpackerInto[[]TransitionOutputConfiguration] {
	return transitionOutputConfigurationsUnpackerInto{}
}

func (transitionOutputConfigurationsUnpackerInto) UnpackInto(thread *eval.Thread, v eval.Value, dst *[]TransitionOutputConfiguration) error {
	outputsUnpackerInto := unpack.Dict(unpack.String, unpack.Any)
	var configurations map[string]map[string]eval.Value
	switch typedV := v.(type) {
	case eval.List, eval.Tuple:
		// 1:2+ transition in the form of a list.
		var outputsList []map[string]eval.Value
		if err := unpack.List(outputsUnpackerInto).UnpackInto(thread, typedV, &outputsList); err != nil {
			return err
		}
		configurations = make(map[string]map[string]eval.Value, len(outputsList))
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
			// 1:1 transition. These are implicitly converted to a
			// singleton list.
			//
			// TODO: Bazel uses key "" for 1:1 transitions, like
			// Bonanza does for edges without a transition. Use
			// it here too. This changes the keys of
			// ctx.split_attr.
			var outputs map[string]eval.Value
			if err := outputsUnpackerInto.UnpackInto(thread, typedV, &outputs); err != nil {
				return err
			}
			configurations = map[string]map[string]eval.Value{
				"0": outputs,
			}
		}
	default:
		return fmt.Errorf("got %s, want list or dict", v.Type())
	}

	sortedConfigurations := make([]TransitionOutputConfiguration, 0, len(configurations))
	for key, outputs := range configurations {
		sortedConfigurations = append(sortedConfigurations, TransitionOutputConfiguration{
			Key:     key,
			Outputs: outputs,
		})
	}
	slices.SortFunc(sortedConfigurations, func(a, b TransitionOutputConfiguration) int {
		return strings.Compare(a.Key, b.Key)
	})
	*dst = sortedConfigurations
	return nil
}

func (ui transitionOutputConfigurationsUnpackerInto) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var configurations []TransitionOutputConfiguration
	if err := ui.UnpackInto(thread, v, &configurations); err != nil {
		return nil, err
	}
	return v, nil
}

func (transitionOutputConfigurationsUnpackerInto) GetConcatenationOperator() syntax.Token {
	return 0
}
