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
	"strings"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// writeGraph writes the build graph of a recording as text, with one
// line per key, sorted by key: the key, the name of its type, the
// number of dependencies, and the dependencies separated by commas.
// Keys are written as 16 hexadecimal digits.
func writeGraph(w io.Writer, kt *keyTypes, outcomes *graphanalysis.Outcomes) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	typeIndex := getTypeIndex(outcomes)
	var dependencies []string
	for _, key := range slices.Sorted(maps.Keys(outcomes.Keys)) {
		outcome := outcomes.Keys[key]
		dependencies = dependencies[:0]
		for _, dependency := range outcome.Dependencies {
			dependencies = append(dependencies, fmt.Sprintf("%016x", uint64(dependency)))
		}
		fmt.Fprintf(bw, "%016x %s %d %s\n", uint64(key), kt.getName(outcomes, typeIndex, key), len(dependencies), strings.Join(dependencies, ","))
	}
	return bw.Flush()
}

// doExport writes the build graph of one of the recordings of an
// archive as text, for analysis by other tools.
func doExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	var recordingsFlags recordingsFlags
	recordingsFlags.register(fs)
	build := fs.String("build", "", "Name of the build to export. Default: the first one")
	outputPath := fs.String("output", "", "Path of the file to write")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *outputPath == "" {
		return fmt.Errorf("-output is required")
	}

	kt, err := newKeyTypes()
	if err != nil {
		return err
	}
	ctx := context.Background()
	archive, closeArchive, err := recordingsFlags.open(ctx)
	if err != nil {
		return err
	}
	defer closeArchive()
	names := archive.GetNames()
	index := 0
	if *build != "" {
		index = slices.Index(names, *build)
		if index < 0 {
			return fmt.Errorf("archive does not contain build %#v; it contains %s", *build, strings.Join(names, ", "))
		}
	}
	outcomes, err := archive.ReadOutcomes(ctx, index)
	if err != nil {
		return fmt.Errorf("failed to read recording %#v: %w", names[index], err)
	}

	f, err := os.Create(*outputPath)
	if err != nil {
		return err
	}
	if err := writeGraph(f, kt, outcomes); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
