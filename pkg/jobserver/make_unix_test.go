//go:build freebsd || linux

package jobserver_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"golang.org/x/sys/unix"
)

var makeVersionPattern = regexp.MustCompile(`^GNU Make (\d+)\.(\d+)`)

// TestPoolMake runs GNU make against a FIFO provided by the pool, to
// check that it obtains all of its job slots through it.
func TestPoolMake(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Skip("GNU make is not installed: ", err)
	}
	version, err := exec.Command(makePath, "--version").Output()
	require.NoError(t, err)
	match := makeVersionPattern.FindSubmatch(version)
	if match == nil {
		t.Skipf("%s is not GNU make", makePath)
	}
	if major, minor := atoi(t, match[1]), atoi(t, match[2]); major < 4 || major == 4 && minor < 4 {
		t.Skipf("%s is GNU make %d.%d, while the FIFO style of the jobserver protocol requires 4.4", makePath, major, minor)
	}

	// Let every job record how many jobs are running at the time
	// it starts, being the number of files in a directory.
	const slots, jobs = 4, 16
	directory := t.TempDir()
	runningDirectory := filepath.Join(directory, "running")
	require.NoError(t, os.Mkdir(runningDirectory, 0o755))
	var makefile strings.Builder
	makefile.WriteString("all:")
	for i := range jobs {
		fmt.Fprintf(&makefile, " job%d", i)
	}
	makefile.WriteString("\n")
	for i := range jobs {
		fmt.Fprintf(
			&makefile,
			"job%d:\n\t@touch running/$@ && ls running | wc -l >> concurrency && sleep 0.2 && rm running/$@\n",
			i,
		)
	}
	require.NoError(t, os.WriteFile(filepath.Join(directory, "Makefile"), []byte(makefile.String()), 0o644))

	pool := newPool(t, slots)
	fifoPath := filepath.Join(directory, "fifo")
	require.NoError(t, unix.Mkfifo(fifoPath, 0o600))
	release, err := pool.AddFIFO(fifoPath, 0)
	require.NoError(t, err)

	cmd := exec.Command(makePath, "-C", directory)
	cmd.Env = append(os.Environ(), "MAKEFLAGS=--jobserver-auth=fifo:"+fifoPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	release()

	// make should have run as many jobs as there are slots, as it
	// obtained tokens for all but the first one.
	concurrency, err := os.ReadFile(filepath.Join(directory, "concurrency"))
	require.NoError(t, err)
	peak := 0
	lines := strings.Fields(string(concurrency))
	require.Len(t, lines, jobs)
	for _, line := range lines {
		peak = max(peak, atoi(t, []byte(line)))
	}
	require.Equal(t, slots, peak)

	// All tokens should have been written back by make.
	requireMetrics(t, pool, map[string]float64{
		"tokens_written_total":  slots - 1,
		"tokens_returned_total": slots - 1,
		"tokens_lost_total":     0,
		"tokens_excess_total":   0,
	})
}

func atoi(t *testing.T, s []byte) int {
	n, err := strconv.Atoi(string(s))
	require.NoError(t, err)
	return n
}
