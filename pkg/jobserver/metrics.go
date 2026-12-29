package jobserver

import (
	"github.com/prometheus/client_golang/prometheus"
)

// pipeOperation is an operation on a pipe whose failures are counted.
type pipeOperation int

const (
	pipeOperationUnread pipeOperation = iota
	pipeOperationTake
	pipeOperationPut
	pipeOperationCount
)

var pipeOperationNames = [pipeOperationCount]string{"Unread", "Take", "Put"}

func newPoolDesc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(prometheus.BuildFQName("bonanza", "jobserver", name), help, labels, nil)
}

var (
	poolSlotsDesc = newPoolDesc(
		"slots",
		"Number of jobs that actions should run in total.",
	)
	poolActionsDesc = newPoolDesc(
		"actions",
		"Number of actions that are running, each of which runs at least one job.",
	)
	poolActionsWithFIFODesc = newPoolDesc(
		"actions_with_fifo",
		"Number of running actions that obtain tokens through a FIFO.",
	)
	poolActionsWithEmptyFIFODesc = newPoolDesc(
		"actions_with_empty_fifo",
		"Number of running actions whose FIFO holds no tokens, meaning that any further job they start waits for a token.",
	)
	poolTokensSpareDesc = newPoolDesc(
		"tokens_spare",
		"Number of tokens that may be given to actions, being the number of slots minus the number of running actions.",
	)
	poolTokensGivenDesc = newPoolDesc(
		"tokens_given",
		"Number of tokens that are given to actions, either held by their jobs or left in their FIFO.",
	)
	poolTokensInUseDesc = newPoolDesc(
		"tokens_in_use",
		"Number of tokens that are held by jobs of actions.",
	)
	poolTokensWrittenDesc = newPoolDesc(
		"tokens_written_total",
		"Number of tokens written into FIFOs of actions.",
	)
	poolTokensTakenDesc = newPoolDesc(
		"tokens_taken_total",
		"Number of tokens taken back from FIFOs of running actions, so that they can be given to others.",
	)
	poolTokensReturnedDesc = newPoolDesc(
		"tokens_returned_total",
		"Number of tokens left in FIFOs of actions when they completed.",
	)
	poolTokensLostDesc = newPoolDesc(
		"tokens_lost_total",
		"Number of tokens held by jobs of actions when they completed, which were reclaimed. These are expected if actions are killed, but otherwise indicate that tools don't return tokens.",
	)
	poolTokensExcessDesc = newPoolDesc(
		"tokens_excess_total",
		"Number of tokens found in FIFOs of actions beyond the ones they were given, meaning that tools wrote more tokens than they read.",
	)
	poolFIFOErrorsDesc = newPoolDesc(
		"fifo_errors_total",
		"Number of failed operations on FIFOs of actions.",
		"operation",
	)
)

// Describe the metrics that are exported by the pool.
func (*Pool) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		poolSlotsDesc,
		poolActionsDesc,
		poolActionsWithFIFODesc,
		poolActionsWithEmptyFIFODesc,
		poolTokensSpareDesc,
		poolTokensGivenDesc,
		poolTokensInUseDesc,
		poolTokensWrittenDesc,
		poolTokensTakenDesc,
		poolTokensReturnedDesc,
		poolTokensLostDesc,
		poolTokensExcessDesc,
		poolFIFOErrorsDesc,
	} {
		ch <- desc
	}
}

// Collect the metrics that are exported by the pool. The number of
// tokens in FIFOs is obtained at the time of collection.
func (p *Pool) Collect(ch chan<- prometheus.Metric) {
	p.lock.Lock()
	defer p.lock.Unlock()

	given, inUse, emptyFIFOs := 0, 0, 0
	for _, m := range p.members {
		unread := p.unread(m)
		given += m.given
		inUse += max(m.given-unread, 0)
		if unread == 0 {
			emptyFIFOs++
		}
	}

	gauge := func(desc *prometheus.Desc, value int) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value))
	}
	gauge(poolSlotsDesc, p.slots)
	gauge(poolActionsDesc, p.running)
	gauge(poolActionsWithFIFODesc, len(p.members))
	gauge(poolActionsWithEmptyFIFODesc, emptyFIFOs)
	gauge(poolTokensSpareDesc, max(p.slots-p.running, 0))
	gauge(poolTokensGivenDesc, given)
	gauge(poolTokensInUseDesc, inUse)

	counter := func(desc *prometheus.Desc, value uint64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(value), labels...)
	}
	counter(poolTokensWrittenDesc, p.tokensWritten)
	counter(poolTokensTakenDesc, p.tokensTaken)
	counter(poolTokensReturnedDesc, p.tokensReturned)
	counter(poolTokensLostDesc, p.tokensLost)
	counter(poolTokensExcessDesc, p.tokensExcess)
	for operation, errors := range p.pipeErrors {
		counter(poolFIFOErrorsDesc, errors, pipeOperationNames[operation])
	}
}
