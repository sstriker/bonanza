# instrument_dump.py <tree>: MEASUREMENT ONLY. With MEASURE_DUMP set, train-hoisted-keys writes the recorded
# graphs as text ("<key> <key type-like classes> <value> <sorted dependencies>") instead of training.
import sys
p=sys.argv[1]+'/pkg/bazelclient/commands/build/do_train_hoisted_keys.go'; s=open(p).read()
a='	// The default value of --remote_hoisted_keys_file is relative\n'; assert s.count(a)==1
s=s.replace(a,'''	if dumpPath := os.Getenv("MEASURE_DUMP"); dumpPath != "" {
		if err := newOutcomesLoader(logger, commonFlags).load(context.Background(), args.Arguments, func(name string, outcomes *graphanalysis.Outcomes) error {
			f, err := os.Create(dumpPath + "." + name)
			if err != nil {
				return err
			}
			defer f.Close()
			w := bufio.NewWriter(f)
			keys := slices.Collect(maps.Keys(outcomes.Keys))
			slices.Sort(keys)
			for _, k := range keys {
				o := outcomes.Keys[k]
				d := slices.Clone(o.Dependencies)
				slices.Sort(d)
				fmt.Fprintf(w, "%016x %016x %016x %x\\n", uint64(k), o.KeyReferences[len(o.KeyReferences)-1], o.ValueReference, d)
			}
			return w.Flush()
		}); err != nil {
			logger.Fatal(formatted.Textf("Failed to dump: %s", err))
		}
		return
	}
'''+a)
s=s.replace('import (\n','import (\n	"bufio"\n	"maps"\n	"bonanza.build/pkg/model/evaluation/graphanalysis"\n',1)
open(p,'w').write(s)
