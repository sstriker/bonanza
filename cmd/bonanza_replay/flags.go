package main

import (
	"flag"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"bonanza.build/pkg/bazelclient/commands/build"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
)

// stringList is a flag that may be provided multiple times.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, " ") }

func (l *stringList) Set(s string) error {
	*l = append(*l, s)
	return nil
}

// namedSet is a set of hoisted keys that is replayed, identified by the
// name under which results are reported. A nil set means that builders
// don't use a set, meaning that only values are cached.
type namedSet struct {
	name string
	keys *model_evaluation.HoistedKeys
}

// namedPolicy is a cache policy that is replayed, identified by the
// name under which results are reported.
type namedPolicy struct {
	name   string
	policy buildersim.CachePolicy
}

// replayFlags are the flags that all commands replaying builds accept.
type replayFlags struct {
	sets        stringList
	policies    stringList
	impureTypes *string
	parallelism *int
}

const setUsage = `Set of hoisted keys to replay, as NAME=SPEC, where SPEC is "none" (no set: only values are cached) or one or more of the following, joined by "+": the path of a file created by "bonanza_bazel train-hoisted-keys"; "types:" followed by a comma separated list of key types that are hoisted in their entirety`

const policyUsage = `Cache policy to replay, as NAME or NAME=OPTIONS, where NAME is "abstract" (all graphlets and values are written) or "main" (height=6,lookups,feedback), and OPTIONS is a comma separated list of "height=N" (minimum_cached_graphlet_height), "lookups" (values of lookups are neither written nor looked up) and "feedback" (graphlets that turned out to be needed are written)`

func (rf *replayFlags) register(fs *flag.FlagSet, setUsageSuffix string) {
	fs.Var(&rf.sets, "set", setUsage+setUsageSuffix+". May be provided multiple times")
	fs.Var(&rf.policies, "policy", policyUsage+". May be provided multiple times. Default: abstract and main")
	rf.impureTypes = fs.String("impure_types", "RawActionResult,HTTPFileContents", "Comma separated list of key types whose lookups are reported as impure_lookups")
	rf.parallelism = fs.Int("j", min(runtime.NumCPU(), 4), "Number of replays performed in parallel")
}

// usesTrained returns whether any of the sets includes the set named
// "trained".
func (rf *replayFlags) usesTrained() bool {
	for _, spec := range rf.sets {
		if _, definition, ok := strings.Cut(spec, "="); ok && slices.Contains(strings.Split(definition, "+"), "trained") {
			return true
		}
	}
	return false
}

// getSets parses the values of the -set flags. trained provides the
// set named "trained", if supported.
func (rf *replayFlags) getSets(kt *keyTypes, trained func() (*model_evaluation.HoistedKeys, error)) ([]namedSet, error) {
	if len(rf.sets) == 0 {
		return nil, fmt.Errorf("at least one -set is required")
	}
	var sets []namedSet
	for _, spec := range rf.sets {
		name, definition, ok := strings.Cut(spec, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid -set %#v: expected NAME=SPEC", spec)
		}
		if definition == "none" {
			sets = append(sets, namedSet{name: name})
			continue
		}
		keyReferences := map[model_evaluation_pb.KeyReferenceType][]uint64{}
		add := func(hoistedKeys *model_evaluation.HoistedKeys) {
			for keyReferenceType, keyReference := range hoistedKeys.All() {
				keyReferences[keyReferenceType] = append(keyReferences[keyReferenceType], keyReference)
			}
		}
		for _, part := range strings.Split(definition, "+") {
			if typeNames, ok := strings.CutPrefix(part, "types:"); ok {
				references, err := kt.getReferences(strings.Split(typeNames, ","))
				if err != nil {
					return nil, fmt.Errorf("invalid -set %#v: %w", spec, err)
				}
				keyReferences[model_evaluation_pb.KeyReferenceType_KEY_TYPE] = append(keyReferences[model_evaluation_pb.KeyReferenceType_KEY_TYPE], references...)
			} else if part == "trained" && trained != nil {
				hoistedKeys, err := trained()
				if err != nil {
					return nil, err
				}
				add(hoistedKeys)
			} else {
				hoistedKeys, err := build.ReadHoistedKeysFile(part)
				if err != nil {
					return nil, fmt.Errorf("invalid -set %#v: %w", spec, err)
				}
				add(hoistedKeys)
			}
		}
		sets = append(sets, namedSet{name: name, keys: model_evaluation.NewHoistedKeys(keyReferences)})
	}
	return sets, nil
}

// presetPolicies are the cache policies that can be referred to by
// name.
var presetPolicies = map[string]buildersim.CachePolicy{
	"abstract": {},
	"main": {
		MinimumGraphletHeight: 6,
		Lookups:               true,
		Feedback:              true,
	},
}

func parsePolicy(spec string) (namedPolicy, error) {
	name, options, hasOptions := strings.Cut(spec, "=")
	if !hasOptions {
		policy, ok := presetPolicies[name]
		if !ok {
			return namedPolicy{}, fmt.Errorf("unknown policy %#v: expected one of %s, or NAME=OPTIONS", name, strings.Join(slices.Sorted(maps.Keys(presetPolicies)), ", "))
		}
		return namedPolicy{name: name, policy: policy}, nil
	}
	if name == "" {
		return namedPolicy{}, fmt.Errorf("invalid policy %#v: name is empty", spec)
	}
	var policy buildersim.CachePolicy
	if options != "" {
		for _, option := range strings.Split(options, ",") {
			switch {
			case option == "lookups":
				policy.Lookups = true
			case option == "feedback":
				policy.Feedback = true
			case strings.HasPrefix(option, "height="):
				height, err := strconv.ParseUint(strings.TrimPrefix(option, "height="), 10, 32)
				if err != nil {
					return namedPolicy{}, fmt.Errorf("invalid policy %#v: invalid height: %w", spec, err)
				}
				policy.MinimumGraphletHeight = uint32(height)
			default:
				return namedPolicy{}, fmt.Errorf("invalid policy %#v: unknown option %#v", spec, option)
			}
		}
	}
	return namedPolicy{name: name, policy: policy}, nil
}

func (rf *replayFlags) getPolicies() ([]namedPolicy, error) {
	specs := rf.policies
	if len(specs) == 0 {
		specs = []string{"abstract", "main"}
	}
	policies := make([]namedPolicy, 0, len(specs))
	for _, spec := range specs {
		policy, err := parsePolicy(spec)
		if err != nil {
			return nil, err
		}
		policies = append(policies, policy)
	}
	return policies, nil
}
