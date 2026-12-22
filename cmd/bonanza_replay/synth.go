package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
)

// syntheticGraphMagic is the header of files containing synthetic
// build graphs.
const syntheticGraphMagic = "M131G1"

// mix is a bijective hash function (SplitMix64's finalizer), used to
// derive references of keys and values.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// syntheticGraph is a build graph created by a generator. Edits are
// applied by incrementing the versions of the keys whose values they
// change.
type syntheticGraph struct {
	keyReferences [][]uint64
	dependencies  [][]graphanalysis.Key
	versions      []uint32
}

// readSyntheticGraph reads a graph from a directory containing a file
// named graph.bin, consisting of the magic "M131G1", the number of keys
// n and the number of edges m as 64-bit integers, the type of every
// key as a 16-bit index into the list of type names in vocab.json, and
// the dependencies of all keys in compressed sparse row format: n+1
// 64-bit offsets followed by m 32-bit key indices. All integers are
// little endian.
func readSyntheticGraph(dir string, kt *keyTypes) (*syntheticGraph, error) {
	vocabData, err := os.ReadFile(filepath.Join(dir, "vocab.json"))
	if err != nil {
		return nil, err
	}
	var vocab struct {
		Vocab []string `json:"vocab"`
	}
	if err := json.Unmarshal(vocabData, &vocab); err != nil {
		return nil, fmt.Errorf("invalid vocab.json: %w", err)
	}
	// Use the KEY_TYPE references of the key types of the analysis
	// computer, so that the policy can determine which keys are
	// lookups. Generators may use the names of the messages of keys.
	typeReferences := make([]uint64, 0, len(vocab.Vocab))
	for _, name := range vocab.Vocab {
		name = strings.ReplaceAll(name, "Http", "HTTP")
		if reference, ok := kt.byName[name]; ok {
			typeReferences = append(typeReferences, reference)
		} else {
			h := fnv.New64a()
			h.Write([]byte(name))
			typeReferences = append(typeReferences, h.Sum64())
		}
	}

	f, err := os.Open(filepath.Join(dir, "graph.bin"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	magic := make([]byte, len(syntheticGraphMagic))
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != syntheticGraphMagic {
		return nil, fmt.Errorf("graph.bin does not start with %#v", syntheticGraphMagic)
	}
	var header [2]uint64
	if err := binary.Read(r, binary.LittleEndian, &header); err != nil {
		return nil, fmt.Errorf("graph.bin: %w", err)
	}
	keysCount, edgesCount := int(header[0]), int(header[1])
	types := make([]uint16, keysCount)
	offsets := make([]int64, keysCount+1)
	indices := make([]int32, edgesCount)
	for _, data := range []any{types, offsets, indices} {
		if err := binary.Read(r, binary.LittleEndian, data); err != nil {
			return nil, fmt.Errorf("graph.bin: %w", err)
		}
	}

	g := &syntheticGraph{
		keyReferences: make([][]uint64, keysCount),
		dependencies:  make([][]graphanalysis.Key, keysCount),
		versions:      make([]uint32, keysCount),
	}
	allDependencies := make([]graphanalysis.Key, edgesCount)
	for i, index := range indices {
		if index < 0 || int(index) >= keysCount {
			return nil, fmt.Errorf("graph.bin: dependency %d refers to key %d, while %d keys exist", i, index, keysCount)
		}
		allDependencies[i] = graphanalysis.Key(index + 1)
	}
	allKeyReferences := make([]uint64, 3*keysCount)
	for i := range keysCount {
		if offsets[i] < 0 || offsets[i] > offsets[i+1] || offsets[i+1] > int64(edgesCount) {
			return nil, fmt.Errorf("graph.bin: invalid offsets of the dependencies of key %d", i)
		}
		if int(types[i]) >= len(typeReferences) {
			return nil, fmt.Errorf("graph.bin: key %d has type %d, while vocab.json contains %d types", i, types[i], len(typeReferences))
		}
		g.dependencies[i] = allDependencies[offsets[i]:offsets[i+1]:offsets[i+1]]
		reference := mix(uint64(i + 1))
		g.keyReferences[i] = allKeyReferences[3*i : 3*i+3 : 3*i+3]
		g.keyReferences[i][0], g.keyReferences[i][1], g.keyReferences[i][2] = reference, reference, typeReferences[types[i]]
	}
	return g, nil
}

// getOutcomes returns the outcomes of a build of the graph at the
// current versions of all keys.
func (g *syntheticGraph) getOutcomes() *graphanalysis.Outcomes {
	outcomes := &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
			model_evaluation_pb.KeyReferenceType_ERASED_KEY,
			model_evaluation_pb.KeyReferenceType_KEY_TYPE,
		},
		Keys: make(map[graphanalysis.Key]graphanalysis.Outcome, len(g.versions)),
	}
	for i, version := range g.versions {
		outcomes.Keys[graphanalysis.Key(i+1)] = graphanalysis.Outcome{
			KeyReferences:  g.keyReferences[i],
			ValueReference: mix(uint64(i+1)<<20 ^ uint64(version)),
			Dependencies:   g.dependencies[i],
		}
	}
	return outcomes
}

// applyEdit changes the values of the keys contained in a mask: a
// bitmap with one bit per key, least significant bit first. Edits are
// reverted by applying them with a negative delta. It returns the
// number of keys whose values changed.
func (g *syntheticGraph) applyEdit(mask []byte, delta int32) (int, error) {
	if len(mask)*8 < len(g.versions) {
		return 0, fmt.Errorf("mask contains %d bits, while the graph has %d keys", len(mask)*8, len(g.versions))
	}
	changed := 0
	for i := range g.versions {
		if mask[i/8]&(1<<(i%8)) != 0 {
			g.versions[i] = uint32(int32(g.versions[i]) + delta)
			changed++
		}
	}
	return changed, nil
}

// syntheticBuild is an edit listed in builds.tsv.
type syntheticBuild struct {
	name  string
	mask  []byte
	train bool
}

// readSyntheticBuilds reads builds.tsv, which contains one line per
// edit: "train" or "eval", followed by the name of the edit, separated
// by a tab. Any further fields are ignored. The keys whose values an
// edit changes are stored in a mask named after the edit.
func readSyntheticBuilds(dir string) ([]syntheticBuild, error) {
	data, err := os.ReadFile(filepath.Join(dir, "builds.tsv"))
	if err != nil {
		return nil, err
	}
	var builds []syntheticBuild
	for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 2 || (fields[0] != "train" && fields[0] != "eval") {
			return nil, fmt.Errorf("builds.tsv line %d: expected \"train\" or \"eval\", followed by a name", i+1)
		}
		mask, err := os.ReadFile(filepath.Join(dir, fields[1]+".mask"))
		if err != nil {
			return nil, err
		}
		builds = append(builds, syntheticBuild{name: fields[1], mask: mask, train: fields[0] == "train"})
	}
	return builds, nil
}

// applyTrainingEdits applies the edits marked "train" one after the
// other. If train is set, it returns a trainer that has observed the
// graph before and after each of them.
func (g *syntheticGraph) applyTrainingEdits(builds []syntheticBuild, train bool) (*graphanalysis.HoistedKeysTrainer, error) {
	var trainer *graphanalysis.HoistedKeysTrainer
	if train {
		trainer = graphanalysis.NewHoistedKeysTrainer(model_evaluation_pb.KeyReferenceType_ERASED_KEY)
		if err := trainer.Observe(g.getOutcomes()); err != nil {
			return nil, err
		}
	}
	for _, build := range builds {
		if build.train {
			if _, err := g.applyEdit(build.mask, 1); err != nil {
				return nil, fmt.Errorf("edit %#v: %w", build.name, err)
			}
			if trainer != nil {
				if err := trainer.Observe(g.getOutcomes()); err != nil {
					return nil, err
				}
			}
		}
	}
	return trainer, nil
}

// doSynth replays edits of a synthetic build graph. The edits marked
// "train" are applied one after the other, as a series of builds.
// Every edit marked "eval" is then applied on top of the resulting
// graph, and replayed against the cache contents left behind by a cold
// build of that graph. The set named "trained" is obtained by training
// on the series of builds.
func doSynth(args []string) error {
	fs := flag.NewFlagSet("synth", flag.ExitOnError)
	dir := fs.String("dir", "", "Directory containing the synthetic graph (graph.bin, vocab.json, builds.tsv and masks)")
	var replayFlags replayFlags
	replayFlags.register(fs, `, or "trained" for the set obtained by training on the edits marked "train"`)
	maximumHoistedKeys := fs.Int("maximum_hoisted_keys", 1000, "Maximum number of keys in the set named \"trained\"")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *dir == "" {
		return fmt.Errorf("-dir is required")
	}

	kt, err := newKeyTypes()
	if err != nil {
		return err
	}
	g, err := readSyntheticGraph(*dir, kt)
	if err != nil {
		return err
	}
	builds, err := readSyntheticBuilds(*dir)
	if err != nil {
		return err
	}

	// Apply the edits used for training. Only train if any set
	// needs it, as it is expensive.
	ctx := context.Background()
	trainer, err := g.applyTrainingEdits(builds, replayFlags.usesTrained())
	if err != nil {
		return err
	}
	sets, err := replayFlags.getSets(kt, func() (*model_evaluation.HoistedKeys, error) {
		return trainer.GetHoistedKeys(ctx, *maximumHoistedKeys)
	})
	if err != nil {
		return err
	}
	trainer = nil
	policies, err := replayFlags.getPolicies()
	if err != nil {
		return err
	}
	sr, err := newSequenceReplayer(kt, &replayFlags, sets, policies)
	if err != nil {
		return err
	}

	fmt.Println("build\tchanged\t" + resultColumns)
	baseOutcomes := g.getOutcomes()
	baseBuilds, err := sr.newBuilds(baseOutcomes)
	if err != nil {
		return err
	}
	sr.writeResults(os.Stdout, []string{"cold", strconv.Itoa(len(baseOutcomes.Keys))}, len(baseOutcomes.Keys), sr.replay(baseBuilds, true))
	replayEdit := func(name string, changed int) {
		editedOutcomes := g.getOutcomes()
		editedBuilds := make([]*buildersim.Build, 0, len(baseBuilds))
		for _, build := range baseBuilds {
			editedBuilds = append(editedBuilds, build.WithValues(editedOutcomes))
		}
		sr.writeResults(os.Stdout, []string{name, strconv.Itoa(changed)}, len(editedOutcomes.Keys), sr.replay(editedBuilds, false))
	}
	replayEdit("noop", 0)
	for _, build := range builds {
		if !build.train {
			changed, err := g.applyEdit(build.mask, 1)
			if err != nil {
				return fmt.Errorf("edit %#v: %w", build.name, err)
			}
			replayEdit(build.name, changed)
			if _, err := g.applyEdit(build.mask, -1); err != nil {
				return err
			}
		}
	}
	return nil
}
