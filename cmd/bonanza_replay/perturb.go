package main

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
)

// perturbOutcomes returns a copy of the outcomes of a build in which
// the values of a number of keys are replaced by values that differ
// from the ones they had in the previous build and the current one.
func perturbOutcomes(rng *rand.Rand, previousOutcomes, outcomes *graphanalysis.Outcomes, keys []graphanalysis.Key) *graphanalysis.Outcomes {
	perturbedOutcomes := &graphanalysis.Outcomes{
		KeyReferenceTypes: outcomes.KeyReferenceTypes,
		Keys:              maps.Clone(outcomes.Keys),
	}
	for _, key := range keys {
		outcome := perturbedOutcomes.Keys[key]
		previousValue := previousOutcomes.Keys[key].ValueReference
		value := rng.Uint64()
		for value == 0 || value == outcome.ValueReference || value == previousValue {
			value = rng.Uint64()
		}
		outcome.ValueReference = value
		perturbedOutcomes.Keys[key] = outcome
	}
	return perturbedOutcomes
}

// choosePerturbedKeys returns the keys of a given type that are part
// of both builds, and randomly chooses a fraction of them.
func choosePerturbedKeys(rng *rand.Rand, previousOutcomes, outcomes *graphanalysis.Outcomes, isPerturbedType func(*graphanalysis.Outcomes, graphanalysis.Key) bool, fraction float64) (candidatesCount int, chosen []graphanalysis.Key) {
	var candidates []graphanalysis.Key
	for key := range outcomes.Keys {
		if _, ok := previousOutcomes.Keys[key]; ok && isPerturbedType(outcomes, key) {
			candidates = append(candidates, key)
		}
	}
	slices.Sort(candidates)
	count := int(math.Round(fraction * float64(len(candidates))))
	for i := range count {
		j := i + rng.IntN(len(candidates)-i)
		candidates[i], candidates[j] = candidates[j], candidates[i]
	}
	return len(candidates), candidates[:count]
}

// doPerturb replays the builds of an archive of recordings, with the
// values of a random fraction of the keys of an impure type replaced,
// while the values of all other keys remain unchanged. This models
// builds in which actions yield results that differ only in their
// provenance (e.g., the worker that ran them, or timings). Every
// perturbed build is replayed against the cache contents left behind
// by the unperturbed builds preceding it.
func doPerturb(args []string) error {
	fs := flag.NewFlagSet("perturb", flag.ExitOnError)
	var recordingsFlags recordingsFlags
	recordingsFlags.register(fs)
	var replayFlags replayFlags
	replayFlags.register(fs, "")
	fractionsList := fs.String("fractions", "0,0.001,0.003,0.01,0.03,0.1", "Comma separated list of fractions of the keys of the perturbed type that are part of both builds whose values are replaced")
	perturbedType := fs.String("perturbed_type", "RawActionResult", "Key type whose values are replaced")
	seed := fs.Uint64("seed", 1, "Seed of the random number generators that choose keys and values. Each fraction uses a generator of its own")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	var fractions []float64
	for _, field := range strings.Split(*fractionsList, ",") {
		fraction, err := strconv.ParseFloat(field, 64)
		if err != nil || fraction < 0 || fraction > 1 {
			return fmt.Errorf("invalid fraction %#v", field)
		}
		fractions = append(fractions, fraction)
	}
	kt, err := newKeyTypes()
	if err != nil {
		return err
	}
	isPerturbedType, err := kt.newTypeMatcher([]string{*perturbedType})
	if err != nil {
		return fmt.Errorf("invalid -perturbed_type: %w", err)
	}
	sets, err := replayFlags.getSets(kt, nil)
	if err != nil {
		return err
	}
	policies, err := replayFlags.getPolicies()
	if err != nil {
		return err
	}
	sr, err := newSequenceReplayer(kt, &replayFlags, sets, policies)
	if err != nil {
		return err
	}
	ctx := context.Background()
	archive, closeArchive, err := recordingsFlags.open(ctx)
	if err != nil {
		return err
	}
	defer closeArchive()

	rngs := make([]*rand.Rand, 0, len(fractions))
	for _, fraction := range fractions {
		rngs = append(rngs, rand.New(rand.NewPCG(*seed, math.Float64bits(fraction))))
	}

	fmt.Println("build\tprevious\tfraction\tcandidates\tperturbed\t" + resultColumns)
	var previousName string
	var previousOutcomes *graphanalysis.Outcomes
	for i, name := range archive.GetNames() {
		outcomes, err := archive.ReadOutcomes(ctx, i)
		if err != nil {
			return fmt.Errorf("failed to read recording %#v: %w", name, err)
		}
		builds, err := sr.newBuilds(outcomes)
		if err != nil {
			return fmt.Errorf("recording %#v: %w", name, err)
		}
		if previousOutcomes != nil {
			for j, fraction := range fractions {
				candidatesCount, chosen := choosePerturbedKeys(rngs[j], previousOutcomes, outcomes, isPerturbedType, fraction)
				perturbedOutcomes := perturbOutcomes(rngs[j], previousOutcomes, outcomes, chosen)
				perturbedBuilds := make([]*buildersim.Build, 0, len(builds))
				for _, build := range builds {
					perturbedBuilds = append(perturbedBuilds, build.WithValues(perturbedOutcomes))
				}
				sr.writeResults(
					os.Stdout,
					[]string{name, previousName, strconv.FormatFloat(fraction, 'g', -1, 64), strconv.Itoa(candidatesCount), strconv.Itoa(len(chosen))},
					len(outcomes.Keys),
					sr.replay(perturbedBuilds, false),
				)
			}
		}
		sr.replay(builds, true)
		previousName, previousOutcomes = name, outcomes
	}
	return nil
}
