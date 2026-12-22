package main

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
)

// sequenceReplayer replays a sequence of builds for every combination
// of a set of hoisted keys and a cache policy. Each combination has a
// cache of its own.
type sequenceReplayer struct {
	keyTypes    *keyTypes
	sets        []namedSet
	policies    []namedPolicy
	parallelism int
	replayers   []buildersim.Replayer
	// The contents of the cache of every combination, indexed by
	// set first and policy second.
	caches []*buildersim.Cache
}

func newSequenceReplayer(kt *keyTypes, rf *replayFlags, sets []namedSet, policies []namedPolicy) (*sequenceReplayer, error) {
	var isImpure func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool
	if *rf.impureTypes != "" {
		var err error
		isImpure, err = kt.newTypeMatcher(strings.Split(*rf.impureTypes, ","))
		if err != nil {
			return nil, fmt.Errorf("invalid -impure_types: %w", err)
		}
	}
	if *rf.parallelism < 1 {
		return nil, fmt.Errorf("-j must be at least 1")
	}
	sr := &sequenceReplayer{
		keyTypes:    kt,
		sets:        sets,
		policies:    policies,
		parallelism: *rf.parallelism,
		replayers:   make([]buildersim.Replayer, 0, len(policies)),
		caches:      make([]*buildersim.Cache, len(sets)*len(policies)),
	}
	for _, policy := range policies {
		sr.replayers = append(sr.replayers, buildersim.Replayer{
			Policy:   policy.policy,
			IsImpure: isImpure,
		})
	}
	for i := range sr.caches {
		sr.caches[i] = &buildersim.Cache{}
	}
	return sr, nil
}

// forEach calls a function for every index in [0, n), with at most
// sr.parallelism calls running in parallel.
func (sr *sequenceReplayer) forEach(n int, f func(i int)) {
	semaphore := make(chan struct{}, sr.parallelism)
	var wg sync.WaitGroup
	for i := range n {
		semaphore <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(i)
			<-semaphore
		}()
	}
	wg.Wait()
}

// newBuilds computes the properties of the keys of a build under each
// of the sets of hoisted keys.
func (sr *sequenceReplayer) newBuilds(outcomes *graphanalysis.Outcomes) ([]*buildersim.Build, error) {
	for _, policy := range sr.policies {
		if policy.policy.Lookups && getTypeIndex(outcomes) < 0 {
			return nil, fmt.Errorf("policy %#v requires lookups to be known, while the recording does not contain KEY_TYPE references", policy.name)
		}
	}
	builds := make([]*buildersim.Build, len(sr.sets))
	sr.forEach(len(sr.sets), func(i int) {
		builds[i] = buildersim.NewBuild(outcomes, sr.sets[i].keys, sr.keyTypes.isLookup)
	})
	return builds, nil
}

// replay a build for every combination of a set and a policy. builds
// contains the build for every set. If advance is set, the caches are
// updated to contain the entries that the build writes. Otherwise, the
// build is replayed without affecting subsequent builds.
func (sr *sequenceReplayer) replay(builds []*buildersim.Build, advance bool) []buildersim.Result {
	results := make([]buildersim.Result, len(sr.caches))
	sr.forEach(len(sr.caches), func(i int) {
		var newCache *buildersim.Cache
		results[i], newCache = sr.replayers[i%len(sr.policies)].Replay(sr.caches[i], builds[i/len(sr.policies)])
		if advance {
			sr.caches[i] = newCache
		}
	})
	return results
}

// resultColumns contains the names of the columns written by
// writeResult(), separated by tabs.
const resultColumns = "set\tpolicy\tkeys\tlookups\timpure_lookups\tresolves\trounds\tcertain_misses\tgraphlet_hits\tvalue_hits\texecuted\texecuted_lookups\tvalue_writes\tgraphlet_writes\tfeedback_graphlet_writes\tstuck"

// writeResults writes one line for every combination of a set and a
// policy, starting with the provided columns.
func (sr *sequenceReplayer) writeResults(w io.Writer, columns []string, keysCount int, results []buildersim.Result) {
	prefix := strings.Join(columns, "\t")
	for i, r := range results {
		fmt.Fprintf(
			w,
			"%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
			prefix,
			sr.sets[i/len(sr.policies)].name,
			sr.policies[i%len(sr.policies)].name,
			keysCount,
			r.Lookups,
			r.ImpureLookups,
			r.Resolves,
			r.Rounds,
			r.CertainMisses,
			r.GraphletHits,
			r.ValueHits,
			r.Executed,
			r.ExecutedLookups,
			r.ValuesWritten,
			r.GraphletsWritten,
			r.FeedbackGraphletsWritten,
			r.Stuck,
		)
	}
}
