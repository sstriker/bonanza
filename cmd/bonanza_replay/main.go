// bonanza_replay replays recordings of builds against a model of the
// cache behaviour of bonanza_builder, to estimate how changes to the
// builder's cache policy or to the set of hoisted keys affect the
// number of lookups, sequential lookup rounds and cache entries written
// by builds. See docs/tools/replay.md.
package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

type command struct {
	name        string
	description string
	run         func(args []string) error
}

var commands = []command{
	{"replay", "Replay the recordings of an archive", doReplay},
	{"perturb", "Replay the recordings of an archive with impure values perturbed", doPerturb},
	{"synth", "Replay edits of a synthetic build graph", doSynth},
	{"export", "Write the build graph of a recording as text", doExport},
	{"fanout", "Simulate builders handing out keys of a cold build to each other", doFanOut},
}

func main() {
	if len(os.Args) >= 2 {
		if i := slices.IndexFunc(commands, func(c command) bool { return c.name == os.Args[1] }); i >= 0 {
			if err := commands[i].run(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "bonanza_replay %s: %s\n", os.Args[1], err)
				os.Exit(1)
			}
			return
		}
	}
	var usage strings.Builder
	usage.WriteString("Usage: bonanza_replay <command> [flags]\n\nCommands:\n")
	for _, c := range commands {
		fmt.Fprintf(&usage, "  %-8s %s\n", c.name, c.description)
	}
	usage.WriteString("\nRun \"bonanza_replay <command> -help\" for the flags of a command.\n")
	fmt.Fprint(os.Stderr, usage.String())
	os.Exit(2)
}
