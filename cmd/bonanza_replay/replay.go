package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"bonanza.build/pkg/bazelclient/commands/build"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	"bonanza.build/pkg/model/evaluation/graphanalysis/buildersim"
)

// recordingsFlags are the flags of commands that read an archive of
// recordings.
type recordingsFlags struct {
	remoteEncryptionSeed *string
	recordings           *string
}

func (rf *recordingsFlags) register(fs *flag.FlagSet) {
	rf.remoteEncryptionSeed = fs.String("remote_encryption_seed", "", "Value of --remote_encryption_seed with which the builds were recorded")
	rf.recordings = fs.String("recordings", "", "Path of an archive created by \"bonanza_bazel record-build-graphs\"")
}

func (rf *recordingsFlags) open(ctx context.Context) (*graphanalysis.RecordingArchiveReader, func(), error) {
	if *rf.recordings == "" || *rf.remoteEncryptionSeed == "" {
		return nil, nil, fmt.Errorf("-recordings and -remote_encryption_seed are required")
	}
	archive, closer, err := build.OpenRecordingArchive(ctx, *rf.remoteEncryptionSeed, *rf.recordings)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open %#v: %w", *rf.recordings, err)
	}
	return archive, func() { closer.Close() }, nil
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %q", fs.Args())
	}
	return nil
}

// doReplay replays the builds of an archive of recordings in the order
// in which they were recorded. Every build is replayed against the
// cache contents left behind by the builds preceding it. The first
// build is replayed against an empty cache.
func doReplay(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	var recordingsFlags recordingsFlags
	recordingsFlags.register(fs)
	var replayFlags replayFlags
	replayFlags.register(fs, "")
	noop := fs.Bool("noop", false, "Replay the last build once more, as a build without any changes")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	kt, err := newKeyTypes()
	if err != nil {
		return err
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

	fmt.Println("build\tprevious\t" + resultColumns)
	previousName := "-"
	var previousBuilds []*buildersim.Build
	keysCount := 0
	for i, name := range archive.GetNames() {
		outcomes, err := archive.ReadOutcomes(ctx, i)
		if err != nil {
			return fmt.Errorf("failed to read recording %#v: %w", name, err)
		}
		builds, err := sr.newBuilds(outcomes)
		if err != nil {
			return fmt.Errorf("recording %#v: %w", name, err)
		}
		keysCount = len(outcomes.Keys)
		sr.writeResults(os.Stdout, []string{name, previousName}, keysCount, sr.replay(builds, true))
		previousName, previousBuilds = name, builds
	}
	if *noop && previousBuilds != nil {
		sr.writeResults(os.Stdout, []string{previousName, previousName}, keysCount, sr.replay(previousBuilds, true))
	}
	return nil
}
