package evaluation_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Keys of the graph used by tests of RepoCut. Source keys are numbered
// repo*1000+directory, directory 0 being the root of the repo. Repo 1
// is local, as its bit is set in the value of the specification key.
// Repo 2 is fetched.
const (
	repoCutTestSpecification = 9
	repoCutTestMainContents  = 1
	repoCutTestExtContents   = 2

	repoCutTestMainRoot = cacheTestSourceKeyBase + 1000
	repoCutTestMain1    = cacheTestSourceKeyBase + 1001
	repoCutTestMain2    = cacheTestSourceKeyBase + 1002
	repoCutTestExtRoot  = cacheTestSourceKeyBase + 2000
	repoCutTestExt1     = cacheTestSourceKeyBase + 2001
	repoCutTestExt2     = cacheTestSourceKeyBase + 2002
	repoCutTestExt3     = cacheTestSourceKeyBase + 2003

	repoCutTestL1 = cacheTestFrontierKeyBase + 1
	repoCutTestL2 = cacheTestFrontierKeyBase + 2
	repoCutTestL3 = cacheTestFrontierKeyBase + 3
	repoCutTestR  = cacheTestTopKeyBase + 1
)

// repoCutTestRepoCut is a RepoCut that passes through the source keys
// of directories of repos whose bits are not set in the value of the
// specification key.
type repoCutTestRepoCut struct{}

func (repoCutTestRepoCut) GetName() string {
	return "test"
}

func (repoCutTestRepoCut) GetSpecificationKey() model_core_pb.TopLevelAnyView {
	return cacheTestKey(repoCutTestSpecification).Message
}

func (repoCutTestRepoCut) NewClassifier(specification []byte, degree int) (model_evaluation.RepoCutClassifier, error) {
	var localRepos wrapperspb.UInt32Value
	if err := unmarshalTestMessage(specification, &localRepos); err != nil {
		return nil, err
	}
	return func(keyTypeName string, key model_core_pb.TopLevelAnyView, degree int) bool {
		if keyTypeName != "google.protobuf.DoubleValue" {
			return false
		}
		var k wrapperspb.DoubleValue
		if err := unmarshalTestMessage(key.GetValue(), &k); err != nil {
			return false
		}
		n := uint32(k.Value) - cacheTestSourceKeyBase
		repo, directory := n/1000, n%1000
		return directory != 0 && localRepos.Value&(1<<repo) == 0
	}, nil
}

// repoCutTestTiers is shaped like the global frontier of
// pkg/model/analysis: keys in the "low" tier have deep entries that
// stop at the "source" tier, and the "top" tier has a whole-build
// entry and an entry that stops at the "source" tier.
var repoCutTestTiers = []model_evaluation.FrontierTier{
	{
		Name:     "source",
		KeyTypes: []string{"google.protobuf.DoubleValue"},
	},
	{
		Name:         "low",
		KeyTypes:     []string{"google.protobuf.Int64Value"},
		DeepStopSets: [][]string{{"source"}},
	},
	{
		Name:         "top",
		KeyTypes:     []string{"google.protobuf.Int32Value"},
		DeepStopSets: [][]string{{}, {"source"}},
	},
}

// repoCutTestGraph returns the graph:
//
//	R -> L1, L2, L3
//	L1 -> Main1
//	L2 -> Main2, Ext2, Ext3
//	L3 -> Ext2
//	Main1, Main2 -> MainRoot -> main contents (override)
//	Ext2 -> Ext1 -> ExtRoot -> ext contents (override)
//	Ext3 -> ExtRoot
//
// Directories are narrowed from their parents: Main1 and Ext1 are the
// lowest byte of their parent, Main2 and Ext3 the second byte, and
// Ext2 is Ext1 modulo 7.
func repoCutTestGraph() map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	narrow := func(parent uint32, f func(uint32) uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(parent)
			return f(v), ok
		}
	}
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v += vDependency
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	lowByte := func(v uint32) uint32 { return v & 0xff }
	secondByte := func(v uint32) uint32 { return (v >> 8) & 0xff }
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		repoCutTestMainRoot: sum(0, repoCutTestMainContents),
		repoCutTestMain1:    narrow(repoCutTestMainRoot, lowByte),
		repoCutTestMain2:    narrow(repoCutTestMainRoot, secondByte),
		repoCutTestExtRoot:  sum(0, repoCutTestExtContents),
		repoCutTestExt1:     narrow(repoCutTestExtRoot, lowByte),
		repoCutTestExt2:     narrow(repoCutTestExt1, func(v uint32) uint32 { return v % 7 }),
		repoCutTestExt3:     narrow(repoCutTestExtRoot, secondByte),
		repoCutTestL1:       sum(10, repoCutTestMain1),
		repoCutTestL2:       sum(20, repoCutTestMain2, repoCutTestExt2, repoCutTestExt3),
		repoCutTestL3:       sum(30, repoCutTestExt2),
		repoCutTestR:        sum(1000, repoCutTestL1, repoCutTestL2, repoCutTestL3),
	}
}

// repoCutTestExpectedValue computes the value of R.
func repoCutTestExpectedValue(main, ext uint32) uint32 {
	ext2 := (ext & 0xff) % 7
	return 1000 + (10 + main&0xff) + (20 + (main>>8)&0xff + ext2 + (ext>>8)&0xff) + (30 + ext2)
}

func TestRepoCut(t *testing.T) {
	ctx := context.Background()
	functions := repoCutTestGraph()
	extDirectories := []uint32{repoCutTestExt1, repoCutTestExt2, repoCutTestExt3}

	// buildResult describes the outcome of a build.
	type buildResult struct {
		value     uint32
		evaluated []uint32
		created   map[uint32]bool
		resolves  int
	}
	build := func(h *cacheTestHarness, main, ext uint32) buildResult {
		var r buildResult
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			r.created = map[uint32]bool{}
			for key := range functions {
				r.created[key] = model_evaluation.KeyStateExistsForTesting(rc, cacheTestKeyReference(key))
			}
		}
		before := h.storage.tagResolves
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{
			repoCutTestSpecification: 1 << 1,
			repoCutTestMainContents:  main,
			repoCutTestExtContents:   ext,
		}, repoCutTestR)
		r.value = value
		r.resolves = h.storage.tagResolves - before
		for key := range evaluations {
			r.evaluated = append(r.evaluated, key)
		}
		slices.Sort(r.evaluated)
		require.Equal(t, repoCutTestExpectedValue(main, ext), value, "main=%#x ext=%#x", main, ext)
		return r
	}

	for _, resultTagMode := range []model_tag.ResultTagMode{model_tag.ResultTagModeMutable, model_tag.ResultTagModeResult} {
		// The number of tags resolved by the edit of the local
		// repo, with and without RepoCut.
		editResolves := map[bool]int{}
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/RepoCut=%v", resultTagMode, enabled), func(t *testing.T) {
				frontier := model_evaluation.NewFrontier(repoCutTestTiers)
				if enabled {
					// Builders remove the key types that
					// are never cached from the frontier,
					// which must retain the RepoCut.
					tiers := slices.Clone(repoCutTestTiers)
					tiers[0].KeyTypes = append(slices.Clone(tiers[0].KeyTypes), "google.protobuf.FloatValue")
					frontier = model_evaluation.NewFrontierWithRepoCut(tiers, repoCutTestRepoCut{}).
						WithoutKeyTypes([]string{"google.protobuf.FloatValue"})
				}
				newHarness := func(storage *cacheTestStorage) *cacheTestHarness {
					h := newCacheTestHarnessWithStorage(storage)
					h.frontier = frontier
					h.resultTagMode = resultTagMode
					return h
				}
				h := newHarness(newCacheTestStorage())

				// The initial build computes everything.
				r := build(h, 0x0201, 0x0503)
				require.Len(t, r.evaluated, len(functions))

				// Edit the first directory of the local repo.
				// The deep entries of L2 and L3 hit. With
				// RepoCut, their cuts contain the root of the
				// fetched repo instead of its directories, so
				// that none of these is created.
				r = build(h, 0x0202, 0x0503)
				require.Equal(t, []uint32{repoCutTestL1, repoCutTestR, repoCutTestMainRoot, repoCutTestMain1, repoCutTestMain2}, r.evaluated)
				require.True(t, r.created[repoCutTestExtRoot])
				for _, key := range extDirectories {
					require.Equal(t, !enabled, r.created[key], "key %d", key)
				}
				editResolves[enabled] = r.resolves

				// Another edit of the same directory, done by
				// a second builder sharing the storage, hits
				// in the same way.
				h2 := newHarness(h.storage)
				r = build(h2, 0x0203, 0x0503)
				require.Equal(t, []uint32{repoCutTestL1, repoCutTestR, repoCutTestMainRoot, repoCutTestMain1, repoCutTestMain2}, r.evaluated)
				for _, key := range extDirectories {
					require.Equal(t, !enabled, r.created[key], "key %d", key)
				}

				// Changing the fetched repo in a way that
				// changes Ext2 recomputes L2 and L3.
				r = build(h, 0x0201, 0x0504)
				require.Subset(t, r.evaluated, []uint32{repoCutTestExtRoot, repoCutTestExt1, repoCutTestExt2, repoCutTestL2, repoCutTestL3, repoCutTestR})

				// Changing the fetched repo in a way that
				// changes none of the directories that are
				// used still yields a different root. With
				// RepoCut, this invalidates the deep entries of
				// L2 and L3, which then obtain their values
				// through their own graphlets, after the
				// directories have been evaluated. Without
				// RepoCut, the deep entries hit.
				r = build(h, 0x0201, 0x0504+7)
				for _, key := range []uint32{repoCutTestL1, repoCutTestL2, repoCutTestL3, repoCutTestR} {
					require.NotContains(t, r.evaluated, key)
				}
				require.Subset(t, r.evaluated, []uint32{repoCutTestExtRoot, repoCutTestExt2, repoCutTestExt3})

				// Returning to earlier inputs evaluates
				// nothing.
				r = build(h, 0x0202, 0x0503)
				require.Empty(t, r.evaluated)
			})
		}

		// Without RepoCut, the edit also looks up the three
		// directories of the fetched repo. Each of them costs
		// two resolves: one of its initial lookup result, and
		// one of its graphlet.
		require.Equal(t, editResolves[false]-2*3, editResolves[true])
	}
}
