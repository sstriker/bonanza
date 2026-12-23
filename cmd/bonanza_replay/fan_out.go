package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
)

// keyWeights contains the CPU time it takes builders to compute the
// value of a key, per key type, in seconds.
type keyWeights struct {
	byType map[string]float64
	// The weight of key types that are not listed, which is also
	// the overhead of evaluating any key.
	other float64
}

// readKeyWeights reads a file containing one line per key type: the
// name of the type and its weight, separated by a tab. The type "*"
// applies to all types that are not listed. Lines starting with "#"
// and text following a "#" are ignored.
func readKeyWeights(path string) (*keyWeights, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	w := &keyWeights{byType: map[string]float64{}}
	scanner := bufio.NewScanner(f)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s line %d: expected a key type and a weight", path, lineNumber)
		}
		weight, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || weight < 0 {
			return nil, fmt.Errorf("%s line %d: invalid weight %#v", path, lineNumber, fields[1])
		}
		if fields[0] == "*" {
			w.other = weight
		} else {
			w.byType[fields[0]] = weight
		}
	}
	return w, scanner.Err()
}

func (w *keyWeights) get(typeName string) float64 {
	if weight, ok := w.byType[typeName]; ok {
		return weight
	}
	return w.other
}

// parseList parses a comma separated list of values.
func parseList[T any](name, list string, parse func(string) (T, error)) ([]T, error) {
	var values []T
	for _, field := range strings.Split(list, ",") {
		value, err := parse(field)
		if err != nil {
			return nil, fmt.Errorf("invalid -%s: %w", name, err)
		}
		values = append(values, value)
	}
	return values, nil
}

// fanOutRun is a combination of parameters that is simulated.
type fanOutRun struct {
	builders   int
	roundTrip  time.Duration
	latency    time.Duration
	budget     int
	parameters buildersim.FanOutParameters
	result     buildersim.FanOutResult
}

// fanOutColumns contains the names of the columns written by doFanOut,
// separated by tabs.
const fanOutColumns = "graph\tkeys\tbuilders\tfan_out\tslots\trt_ms\tlat_ms\tbudget\tsessions\tmakespan_s\tspeedup\tcpu_s\tcpu_ratio\tdup_cpu_s\tcpu_after_s\tcomputed\tdistinct\treads\trounds\thops\tvalue_writes\tgraphlet_writes\ttasks_submitted\ttasks_started\ttasks_abandoned\ttasks_completed\ttasks_cancelled\tkeys_handed_out\tkeys_taken_back\tkeys_not_found\tkeys_evaluated_twice\tmax_hand_outs\tdepth\tpeak_key_states\troot_peak_key_states\tstuck\tfailed\tend_s"

// doFanOut simulates the evaluation of a cold build by a pool of
// builders that hand out keys to each other, for every combination of
// the provided parameters. Every combination is compared against a
// single builder that does not hand out keys, using the same round
// trip time.
func doFanOut(args []string) error {
	fs := flag.NewFlagSet("fanout", flag.ExitOnError)
	var recordingsFlags recordingsFlags
	recordingsFlags.register(fs)
	dir := fs.String("dir", "", "Directory containing a synthetic graph (see \"synth\"), as an alternative to -recordings")
	textGraph := fs.String("text_graph", "", "Build graph in text format (e.g. envoy.full.txt.gz), as an alternative to -recordings")
	name := fs.String("name", "", "Name of the graph in the output")
	var sets stringList
	fs.Var(&sets, "set", setUsage+`, or "trained" with -dir for the set obtained by training on the edits marked "train"`)
	maximumHoistedKeys := fs.Int("maximum_hoisted_keys", 1000, "Maximum number of keys in the set named \"trained\"")
	policySpec := fs.String("policy", "main", policyUsage)
	weightsPath := fs.String("weights", "", "File containing the CPU time per key type, as \"TYPE\\tSECONDS\" lines; \"*\" applies to other types and is the cost of an attempt that discovers missing dependencies")
	buildersList := fs.String("builders", "1,4,16,64", "Comma separated list of numbers of builders")
	slots := fs.Int("slots", 4, "Number of keys each builder evaluates concurrently (local_evaluation_concurrency)")
	lookupConcurrency := fs.Int("lookup_concurrency", 100, "Number of cache lookups and remote evaluations each builder performs concurrently (remote_evaluation_concurrency)")
	roundTripList := fs.String("rt", "0s", "Comma separated list of times a cache read takes")
	latencyList := fs.String("lat", "0s", "Comma separated list of times between submitting a task and builders being offered it, and between it completing and its submitter receiving the result")
	budgetList := fs.String("budget", "0", "Comma separated list of key state budgets (0: none)")
	sessions := fs.Bool("sessions", true, "Let builders keep their evaluation of the build between tasks")
	probe := fs.Duration("probe", 5*time.Second, "Time within which a builder must start a task")
	cancel := fs.Duration("cancel", time.Minute, "Time after which the scheduler stops a task whose result is not awaited")
	taskSize := fs.Int("task_size", 64, "Maximum number of keys per task")
	tasks := fs.Int("tasks", 32, "Maximum number of tasks per builder that have not returned")
	queuedTasks := fs.Int("queued_tasks", 32, "Maximum number of tasks per builder that no builder has started")
	byTypePath := fs.String("by_type", "", "If set, write the CPU time computed and duplicated per key type of every run to this file")
	parallelism := fs.Int("j", 1, "Number of simulations performed in parallel")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	builderCounts, err := parseList("builders", *buildersList, strconv.Atoi)
	if err != nil {
		return err
	}
	roundTrips, err := parseList("rt", *roundTripList, time.ParseDuration)
	if err != nil {
		return err
	}
	latencies, err := parseList("lat", *latencyList, time.ParseDuration)
	if err != nil {
		return err
	}
	budgets, err := parseList("budget", *budgetList, strconv.Atoi)
	if err != nil {
		return err
	}
	if len(sets) != 1 {
		return fmt.Errorf("exactly one -set is required")
	}
	if *weightsPath == "" {
		return fmt.Errorf("-weights is required")
	}
	if *slots < 1 || *lookupConcurrency < 1 || *taskSize < 1 || *tasks < 1 || *queuedTasks < 1 || *parallelism < 1 || slices.Min(builderCounts) < 1 {
		return fmt.Errorf("-builders, -slots, -lookup_concurrency, -task_size, -tasks, -queued_tasks and -j must be at least 1")
	}
	policy, err := parsePolicy(*policySpec)
	if err != nil {
		return err
	}
	weights, err := readKeyWeights(*weightsPath)
	if err != nil {
		return err
	}
	kt, err := newKeyTypes()
	if err != nil {
		return err
	}

	// Obtain the outcomes of the cold build, and the set of hoisted
	// keys.
	ctx := context.Background()
	var outcomes *graphanalysis.Outcomes
	trained := func() (*model_evaluation.HoistedKeys, error) {
		return nil, fmt.Errorf("the set named \"trained\" requires -dir")
	}
	switch {
	case *recordingsFlags.recordings != "" && *dir == "" && *textGraph == "":
		archive, closeArchive, err := recordingsFlags.open(ctx)
		if err != nil {
			return err
		}
		outcomes, err = archive.ReadOutcomes(ctx, 0)
		closeArchive()
		if err != nil {
			return fmt.Errorf("failed to read the first recording: %w", err)
		}
	case *recordingsFlags.recordings == "" && *dir != "" && *textGraph == "":
		g, err := readSyntheticGraph(*dir, kt)
		if err != nil {
			return err
		}
		outcomes = g.getOutcomes()
		if (&replayFlags{sets: sets}).usesTrained() {
			builds, err := readSyntheticBuilds(*dir)
			if err != nil {
				return err
			}
			trainer, err := g.applyTrainingEdits(builds, true)
			if err != nil {
				return err
			}
			trained = func() (*model_evaluation.HoistedKeys, error) {
				return trainer.GetHoistedKeys(ctx, *maximumHoistedKeys)
			}
		}
	case *recordingsFlags.recordings == "" && *dir == "" && *textGraph != "":
		outcomes, err = readTextGraph(*textGraph, kt)
		if err != nil {
			return fmt.Errorf("failed to read %#v: %w", *textGraph, err)
		}
	default:
		return fmt.Errorf("exactly one of -recordings, -dir and -text_graph is required")
	}
	namedSets, err := (&replayFlags{sets: sets}).getSets(kt, trained)
	if err != nil {
		return err
	}
	if policy.policy.Lookups && getTypeIndex(outcomes) < 0 {
		return fmt.Errorf("policy %#v requires lookups to be known, while the graph does not contain KEY_TYPE references", policy.name)
	}

	build := buildersim.NewBuild(outcomes, namedSets[0].keys, kt.isLookup)
	typeIndex := getTypeIndex(outcomes)
	graph := buildersim.NewFanOutGraph(build, func(key graphanalysis.Key) buildersim.FanOutKeyProperties {
		typeName := kt.getName(outcomes, typeIndex, key)
		return buildersim.FanOutKeyProperties{
			Cost:       weights.get(typeName),
			IsCutPoint: typeName == "ConfiguredTarget",
			IsRemote:   typeName == "RawActionResult" || typeName == "HTTPFileContents",
		}
	})
	typeNames := make([]string, 0, len(graph.Keys()))
	for _, key := range graph.Keys() {
		typeNames = append(typeNames, kt.getName(outcomes, typeIndex, key))
	}

	newParameters := func(builders int, roundTrip, latency time.Duration, budget int) buildersim.FanOutParameters {
		p := buildersim.NewFanOutParameters(policy.policy, builders, *slots)
		p.LookupConcurrency = *lookupConcurrency
		p.RoundTrip = roundTrip
		p.TaskLatency = latency
		p.DiscoveryCost = time.Duration(weights.other * float64(time.Second))
		p.ProbeTime = *probe
		p.CancelDelay = *cancel
		p.Sessions = *sessions
		p.MaximumTaskSize = *taskSize
		p.MaximumConcurrentTasks = *tasks
		p.MaximumQueuedTasks = *queuedTasks
		p.KeyStateBudget = budget
		return p
	}
	// One baseline per round trip time: a single builder that does
	// not hand out keys.
	baselines := map[time.Duration]*fanOutRun{}
	var runs []*fanOutRun
	for _, roundTrip := range roundTrips {
		baseline := &fanOutRun{builders: 1, roundTrip: roundTrip, parameters: newParameters(1, roundTrip, 0, 0)}
		baseline.parameters.FanOut = false
		baselines[roundTrip] = baseline
		runs = append(runs, baseline)
		for _, latency := range latencies {
			for _, budget := range budgets {
				for _, builders := range builderCounts {
					runs = append(runs, &fanOutRun{
						builders:   builders,
						roundTrip:  roundTrip,
						latency:    latency,
						budget:     budget,
						parameters: newParameters(builders, roundTrip, latency, budget),
					})
				}
			}
		}
	}
	semaphore := make(chan struct{}, *parallelism)
	var wg sync.WaitGroup
	for _, run := range runs {
		semaphore <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			run.result = graph.Simulate(&run.parameters)
			<-semaphore
		}()
	}
	wg.Wait()

	graphName := *name
	if graphName == "" {
		graphName = namedSets[0].name
	}
	fmt.Println(fanOutColumns)
	for _, run := range runs {
		writeFanOutRun(os.Stdout, graphName, len(graph.Keys()), run, baselines[run.roundTrip])
	}
	if *byTypePath != "" {
		f, err := os.Create(*byTypePath)
		if err != nil {
			return err
		}
		writeFanOutByType(f, graphName, runs, typeNames, graph)
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func milliseconds(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', -1, 64)
}

func writeFanOutRun(w io.Writer, graphName string, keysCount int, run, baseline *fanOutRun) {
	r, b := &run.result, &baseline.result
	sessions := "off"
	if run.parameters.Sessions {
		sessions = "on"
	}
	fanOut := "off"
	if run.parameters.FanOut {
		fanOut = "on"
	}
	fmt.Fprintf(
		w,
		"%s\t%d\t%d\t%s\t%d\t%s\t%s\t%d\t%s\t%.3f\t%.3f\t%.3f\t%.3f\t%.3f\t%.3f\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%t\t%.3f\n",
		graphName,
		keysCount,
		run.builders,
		fanOut,
		run.parameters.Slots,
		milliseconds(run.roundTrip),
		milliseconds(run.latency),
		run.budget,
		sessions,
		r.Makespan,
		b.Makespan/r.Makespan,
		r.CPU,
		r.CPU/b.CPU,
		r.CPU-r.DistinctCPU,
		r.CPUAfterMakespan,
		r.Computed,
		r.DistinctComputed,
		r.Reads,
		r.Rounds,
		r.Hops,
		r.ValuesWritten,
		r.GraphletsWritten,
		r.TasksSubmitted,
		r.TasksStarted,
		r.TasksAbandoned,
		r.TasksCompleted,
		r.TasksCancelled,
		r.KeysHandedOut,
		r.KeysTakenBack,
		r.KeysNotFound,
		r.KeysEvaluatedTwice,
		r.MaximumHandOuts,
		r.Depth,
		r.PeakKeyStates,
		r.RootPeakKeyStates,
		r.Stuck,
		r.Failed,
		r.End,
	)
}

// writeFanOutByType writes, for every run and key type, the number of
// times keys were computed, the number of distinct keys computed, and
// the CPU time this took in total and in excess of computing every key
// once.
func writeFanOutByType(w io.Writer, graphName string, runs []*fanOutRun, typeNames []string, graph *buildersim.FanOutGraph) {
	fmt.Fprintln(w, "graph\tbuilders\trt_ms\tlat_ms\tbudget\ttype\tcomputed\tdistinct\tcpu_s\tdup_cpu_s")
	type counts struct {
		computed, distinct int
		cpu, dupCPU        float64
	}
	for _, run := range runs {
		byType := map[string]*counts{}
		for i, count := range run.result.ComputeCounts {
			if count == 0 {
				continue
			}
			c, ok := byType[typeNames[i]]
			if !ok {
				c = &counts{}
				byType[typeNames[i]] = c
			}
			cost := graph.Cost(i)
			c.computed += int(count)
			c.distinct++
			c.cpu += float64(count) * cost
			c.dupCPU += float64(count-1) * cost
		}
		for _, typeName := range slices.Sorted(maps.Keys(byType)) {
			c := byType[typeName]
			fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%d\t%s\t%d\t%d\t%.3f\t%.3f\n", graphName, run.builders, milliseconds(run.roundTrip), milliseconds(run.latency), run.budget, typeName, c.computed, c.distinct, c.cpu, c.dupCPU)
		}
	}
}
