package evaluation

// PROTOTYPE for buildbarn/bonanza issue 42. Not intended to be merged
// in this form. It adds three switches that change how graphlets are
// built, and statistics that are logged at the end of every build.
//
// BONANZA_GRAPHLET_SKIP_CACHED_UPLOAD=1
//	Do not upload a graphlet for keys whose value was obtained
//	through a HitValue lookup. Graphlets of such keys are still
//	built on demand when a parent nests them.
// BONANZA_GRAPHLET_NEST_CAP=<n>
//	Once a graphlet nests n keys, hoist all further dependencies.
// BONANZA_GRAPHLET_ALWAYS_HOIST=<type>,<type>,...
//	Always hoist keys of these types (short names, e.g.
//	ConfiguredTarget), as is done for lookup keys.

import (
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

var (
	prototypeSkipCachedUpload = os.Getenv("BONANZA_GRAPHLET_SKIP_CACHED_UPLOAD") == "1"
	prototypeNestCap          = func() int {
		n, _ := strconv.Atoi(os.Getenv("BONANZA_GRAPHLET_NEST_CAP"))
		return n
	}()
	prototypeAlwaysHoist = func() map[string]struct{} {
		m := map[string]struct{}{}
		for _, name := range strings.Split(os.Getenv("BONANZA_GRAPHLET_ALWAYS_HOIST"), ",") {
			if name != "" {
				m[name] = struct{}{}
			}
		}
		return m
	}()
)

// prototypeHoistLarge, if non-zero, causes keys whose hoisted closure
// contains at least this many keys to be hoisted (option 2 in #42).
var prototypeHoistLarge = func() int {
	n, _ := strconv.Atoi(os.Getenv("BONANZA_GRAPHLET_HOIST_LARGE"))
	return n
}()

// SetPrototypeHoistLarge overrides BONANZA_GRAPHLET_HOIST_LARGE.
func SetPrototypeHoistLarge(n int) {
	prototypeHoistLarge = n
}

func prototypeHasLargeHoistedClosure[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](hoistedVariableDependencies []*KeyState[TReference, TMetadata], limit int) bool {
	closure := map[*KeyState[TReference, TMetadata]]struct{}{}
	stack := slices.Clone(hoistedVariableDependencies)
	for len(stack) > 0 {
		ks := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if ks.isLookup || ks.hasLargeHoistedClosure {
			continue
		}
		if _, ok := closure[ks]; ok {
			continue
		}
		if len(closure)+1 >= limit {
			return true
		}
		closure[ks] = struct{}{}
		stack = append(stack, ks.valueState.getHoistedDependencies()...)
	}
	return false
}

// SetPrototypeOptions overrides the options that are normally taken
// from environment variables. It is used by tests that compare
// strategies within a single process.
func SetPrototypeOptions(skipCachedUpload bool, nestCap int, alwaysHoist []string) {
	prototypeSkipCachedUpload = skipCachedUpload
	prototypeNestCap = nestCap
	prototypeAlwaysHoist = map[string]struct{}{}
	for _, name := range alwaysHoist {
		prototypeAlwaysHoist[name] = struct{}{}
	}
}

func init() {
	log.Printf("Graphlet prototype: skip_cached_upload=%v nest_cap=%d always_hoist=%v", prototypeSkipCachedUpload, prototypeNestCap, slices.Sorted(func(yield func(string) bool) {
		for k := range prototypeAlwaysHoist {
			if !yield(k) {
				return
			}
		}
	}))
}

type prototypeTypeStatistics struct {
	lookupNoEntry, hitGraphlet, hitValue, computeCalls int
	graphletsBuilt, nestedTotal, nestedMax             int
	graphletTime                                       time.Duration
	uploads, uploadsSkipped                            int
}

type prototypeStatistics struct {
	lock                    sync.Mutex
	types                   map[string]*prototypeTypeStatistics
	tagResolves, tagUpdates int
}

func (s *prototypeStatistics) update(typeName string, f func(ts *prototypeTypeStatistics)) {
	s.lock.Lock()
	if s.types == nil {
		s.types = map[string]*prototypeTypeStatistics{}
	}
	ts, ok := s.types[typeName]
	if !ok {
		ts = &prototypeTypeStatistics{}
		s.types[typeName] = ts
	}
	f(ts)
	s.lock.Unlock()
}

func (s *prototypeStatistics) countTagResolve() {
	s.lock.Lock()
	s.tagResolves++
	s.lock.Unlock()
}

func (s *prototypeStatistics) countTagUpdate() {
	s.lock.Lock()
	s.tagUpdates++
	s.lock.Unlock()
}

// PrototypeStatistics returns the statistics gathered during the
// build, one line per key type, followed by a line containing totals.
func (rc *RecursiveComputer[TReference, TMetadata]) PrototypeStatistics() (perType, total string) {
	s := &rc.prototypeStatistics
	s.lock.Lock()
	defer s.lock.Unlock()
	var t prototypeTypeStatistics
	var b strings.Builder
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for k := range s.types {
			if !yield(k) {
				return
			}
		}
	}) {
		ts := s.types[name]
		fmt.Fprintf(&b, "GRAPHLETSTATS type=%s noentry=%d hit_graphlet=%d hit_value=%d compute_calls=%d graphlets=%d nested_total=%d nested_max=%d graphlet_time=%.1fs uploads=%d uploads_skipped=%d\n",
			name, ts.lookupNoEntry, ts.hitGraphlet, ts.hitValue, ts.computeCalls, ts.graphletsBuilt, ts.nestedTotal, ts.nestedMax, ts.graphletTime.Seconds(), ts.uploads, ts.uploadsSkipped)
		t.lookupNoEntry += ts.lookupNoEntry
		t.hitGraphlet += ts.hitGraphlet
		t.hitValue += ts.hitValue
		t.computeCalls += ts.computeCalls
		t.graphletsBuilt += ts.graphletsBuilt
		t.nestedTotal += ts.nestedTotal
		t.nestedMax = max(t.nestedMax, ts.nestedMax)
		t.graphletTime += ts.graphletTime
		t.uploads += ts.uploads
		t.uploadsSkipped += ts.uploadsSkipped
	}
	rc.lock.RLock()
	keys := len(rc.keys)
	rc.lock.RUnlock()
	total = fmt.Sprintf("keys=%d noentry=%d hit_graphlet=%d hit_value=%d compute_calls=%d graphlets=%d nested_total=%d nested_max=%d graphlet_time=%.1fs uploads=%d uploads_skipped=%d tag_resolves=%d tag_updates=%d",
		keys, t.lookupNoEntry, t.hitGraphlet, t.hitValue, t.computeCalls, t.graphletsBuilt, t.nestedTotal, t.nestedMax, t.graphletTime.Seconds(), t.uploads, t.uploadsSkipped, s.tagResolves, s.tagUpdates)
	return b.String(), total
}

// LogPrototypeStatistics writes the statistics gathered during the
// build to the log, one line per key type and one line of totals.
func (rc *RecursiveComputer[TReference, TMetadata]) LogPrototypeStatistics() {
	perType, total := rc.PrototypeStatistics()
	log.Print(perType + "GRAPHLETSTATS TOTAL " + total + "\n")
}

// LogPrototypeStatisticsAndDumpGraph logs statistics and, if enabled,
// writes the build graph to disk.
func (rc *RecursiveComputer[TReference, TMetadata]) LogPrototypeStatisticsAndDumpGraph() {
	rc.LogPrototypeStatistics()
	rc.prototypeDumpGraph()
}

// prototypeKeyInfoProvider may be implemented by a Computer to provide
// the type name, whether the key is a lookup key, and the ordering key
// of keys. This is used by tests that replay a recorded build graph.
type prototypeKeyInfoProvider interface {
	PrototypeKeyInfo(keyReference object.LocalReference) (typeName string, isLookup bool, orderingKey []byte, ok bool)
}

func (rc *RecursiveComputer[TReference, TMetadata]) prototypeInitKeyState(ks *KeyState[TReference, TMetadata]) {
	ks.orderingKey = ks.keyReference.GetRawReference()
	if p, ok := rc.base.(prototypeKeyInfoProvider); ok {
		if typeName, isLookup, orderingKey, ok := p.PrototypeKeyInfo(ks.keyReference); ok {
			ks.keyTypeName = typeName
			ks.isLookup = isLookup
			ks.orderingKey = orderingKey
		}
	}
	_, ks.alwaysHoist = prototypeAlwaysHoist[ks.keyTypeName]
}

var prototypeGraphDumpDirectory = os.Getenv("BONANZA_GRAPH_DUMP_DIR")

// prototypeDumpGraph writes the variable keys of the build graph to a
// file, one line per key:
//
//	<key reference> <type> <lookup 0/1> <override 0/1> <value fingerprint> <dependency>,<dependency>,...
//
// The value fingerprint is the hash of the key and its value that
// parents use when computing their cache tags.
func (rc *RecursiveComputer[TReference, TMetadata]) prototypeDumpGraph() {
	if prototypeGraphDumpDirectory == "" {
		return
	}
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	var b strings.Builder
	n := 0
	for keyReference, ks := range rc.keys {
		switch ks.valueState.(type) {
		case *evaluationFailedValueState[TReference, TMetadata], *earlyFailedValueState[TReference, TMetadata]:
			continue
		}
		if !ks.valueState.isEvaluated() || !ks.valueState.isVariableDependency() {
			continue
		}
		_, isOverride := ks.valueState.(*overriddenValueState[TReference, TMetadata])
		dependencies := make([]string, 0, len(ks.prototypeDirectDependencies))
		for _, ksDep := range ks.prototypeDirectDependencies {
			dependencies = append(dependencies, hex.EncodeToString(ksDep.keyReference.GetRawReference()))
		}
		lookup, override := 0, 0
		if ks.isLookup {
			lookup = 1
		}
		if isOverride {
			override = 1
		}
		fmt.Fprintf(&b, "%s %s %d %d %s %s\n",
			hex.EncodeToString(keyReference.GetRawReference()),
			ks.keyTypeName,
			lookup,
			override,
			hex.EncodeToString(ks.valueState.getDependenciesHashRecordReference().GetRawReference()),
			strings.Join(dependencies, ","))
		n++
	}
	path := fmt.Sprintf("%s/graph-%d.txt", prototypeGraphDumpDirectory, time.Now().UnixNano())
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		log.Printf("Failed to write graph dump: %s", err)
		return
	}
	log.Printf("GRAPHDUMP wrote %d keys to %s", n, path)
}
