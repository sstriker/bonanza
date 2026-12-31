package leaserenewing

import (
	"container/list"
	"context"
	"sync"
	"time"

	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	pg_sync "bonanza.build/pkg/sync"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/status"
)

var (
	backgroundRenewerPrometheusMetrics sync.Once

	backgroundRenewerDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "background_lease_renewer_duration_seconds",
			Help:      "Amount of time spent per tag on renewing its lease in the background, in seconds, not including the time spent in the queue. Labeled with whether the lease was renewed (\"Renewed\"), was renewed but remains due for renewal (\"RenewalDue\"), could not be renewed because objects are absent or because an earlier claim was stored in the meantime (\"Incomplete\"), or could not be renewed because of an error (\"Failed\").",
			Buckets:   util.DecimalExponentialBuckets(-3, 6, 2),
		},
		[]string{"outcome", "grpc_code"},
	)
	backgroundRenewerQueuedTags = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "background_lease_renewer_queued_tags",
			Help:      "Number of tags that are queued to have their leases renewed in the background.",
		},
	)
	backgroundRenewerOldestQueuedTimestampSeconds = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "background_lease_renewer_oldest_queued_timestamp_seconds",
			Help:      "The time at which the tag that is at the front of the queue was added to it, in seconds since the Unix epoch, or zero if the queue is empty.",
		},
	)
	backgroundRenewerDroppedTags = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "background_lease_renewer_dropped_tags_total",
			Help:      "Number of times the lease of a tag was due for renewal, but the tag was not queued because the queue was full.",
		},
	)
)

// BackgroundRenewer renews the leases of tags for which this is not
// urgent. Tags are processed in the order in which they were enqueued.
//
// After an attempt has been made to renew the lease of a tag, requests
// to enqueue the same tag are ignored for some time, unless the tag has
// been updated. This prevents tags from being processed over and over
// again if their leases remain due.
// This may happen if the tag is stored on a storage shard whose renewal
// cutoff is ahead of that of the shards storing the objects.
type BackgroundRenewer[TNamespace Namespace[TReference], TReference Reference[TReference], TLease any] struct {
	tagUpdater       tag.Updater[TNamespace, TLease]
	graphRenewer     *GraphRenewer[TReference, TLease]
	clock            clock.Clock
	errorLogger      util.ErrorLogger
	maximumTagsCount int
	retryInterval    time.Duration

	// Fields protected by lock.
	lock             sync.Mutex
	tags             map[backgroundTagKey[TNamespace]]*backgroundTag[TNamespace]
	queuedTags       list.List
	queuedTagsWakeup pg_sync.ConditionVariable
	processedTags    list.List
}

var _ tag.LeaseRenewalQueue[object.Namespace] = (*BackgroundRenewer[object.Namespace, object.GlobalReference, any])(nil)

// NewBackgroundRenewer creates a BackgroundRenewer that does not have
// any tags queued. ProcessSingleTag() needs to be called repeatedly to
// renew the leases of tags that are enqueued.
//
// The provided GraphRenewer should have been created with renewLeases
// set, as leases that remain valid for some time are left alone
// otherwise. The number of tags that is tracked, either because they
// are queued, being processed, or were processed less than
// retryInterval ago, is limited to maximumTagsCount.
func NewBackgroundRenewer[TNamespace Namespace[TReference], TReference Reference[TReference], TLease any](
	tagUpdater tag.Updater[TNamespace, TLease],
	graphRenewer *GraphRenewer[TReference, TLease],
	clock clock.Clock,
	errorLogger util.ErrorLogger,
	maximumTagsCount int,
	retryInterval time.Duration,
) *BackgroundRenewer[TNamespace, TReference, TLease] {
	backgroundRenewerPrometheusMetrics.Do(func() {
		prometheus.MustRegister(backgroundRenewerDurationSeconds)
		prometheus.MustRegister(backgroundRenewerQueuedTags)
		prometheus.MustRegister(backgroundRenewerOldestQueuedTimestampSeconds)
		prometheus.MustRegister(backgroundRenewerDroppedTags)
	})

	return &BackgroundRenewer[TNamespace, TReference, TLease]{
		tagUpdater:       tagUpdater,
		graphRenewer:     graphRenewer,
		clock:            clock,
		errorLogger:      errorLogger,
		maximumTagsCount: maximumTagsCount,
		retryInterval:    retryInterval,

		tags: map[backgroundTagKey[TNamespace]]*backgroundTag[TNamespace]{},
	}
}

// EnqueueLeaseRenewal requests that the lease of a tag is renewed at a
// later point in time. The request is dropped if too many tags are
// queued already.
func (br *BackgroundRenewer[TNamespace, TReference, TLease]) EnqueueLeaseRenewal(namespace TNamespace, key tag.Key, signedValue tag.SignedValue) {
	now := br.clock.Now()
	tagKey := backgroundTagKey[TNamespace]{
		namespace: namespace,
		key:       key,
	}

	br.lock.Lock()
	defer br.lock.Unlock()

	// Forget about tags that may be processed once again.
	for e := br.processedTags.Front(); e != nil && !now.Before(e.Value.(*backgroundTag[TNamespace]).retryAfter); e = br.processedTags.Front() {
		br.removeOldestProcessedTagLocked()
	}

	if t, ok := br.tags[tagKey]; ok {
		if supersedes(&signedValue, &t.signedValue) {
			// The tag was updated since it was enqueued.
			// There is no point in renewing the leases of
			// objects it no longer references. If the
			// previous value is currently being processed,
			// ProcessSingleTag() queues the tag once more.
			t.signedValue = signedValue
			if t.processedTagsElement != nil {
				br.processedTags.Remove(t.processedTagsElement)
				t.processedTagsElement = nil
				br.queueTagLocked(t, now)
			}
		}
		return
	}

	if len(br.tags) >= br.maximumTagsCount {
		if br.processedTags.Len() == 0 {
			backgroundRenewerDroppedTags.Inc()
			return
		}
		br.removeOldestProcessedTagLocked()
	}
	t := &backgroundTag[TNamespace]{
		backgroundTagKey: tagKey,
		signedValue:      signedValue,
	}
	br.tags[tagKey] = t
	br.queueTagLocked(t, now)
}

// supersedes returns whether a value of a tag that was observed is
// likely to have replaced one that was observed previously. Storage keeps
// the newest value of a tag. For claims this depends on whether the
// lease of the previous one expired, so assume that any other claim that
// is observed has replaced it.
func supersedes(observed, previous *tag.SignedValue) bool {
	if observed.Value.KeepFirst {
		return !observed.Equal(*previous)
	}
	return observed.Value.Timestamp.After(previous.Value.Timestamp)
}

func (br *BackgroundRenewer[TNamespace, TReference, TLease]) queueTagLocked(t *backgroundTag[TNamespace], now time.Time) {
	t.queuedAt = now
	br.queuedTags.PushBack(t)
	br.updateQueueMetricsLocked()
	br.queuedTagsWakeup.Broadcast()
}

func (br *BackgroundRenewer[TNamespace, TReference, TLease]) removeOldestProcessedTagLocked() {
	t := br.processedTags.Remove(br.processedTags.Front()).(*backgroundTag[TNamespace])
	delete(br.tags, t.backgroundTagKey)
}

func (br *BackgroundRenewer[TNamespace, TReference, TLease]) updateQueueMetricsLocked() {
	backgroundRenewerQueuedTags.Set(float64(br.queuedTags.Len()))
	oldestQueuedTimestamp := 0.0
	if e := br.queuedTags.Front(); e != nil {
		oldestQueuedTimestamp = float64(e.Value.(*backgroundTag[TNamespace]).queuedAt.UnixNano()) / 1e9
	}
	backgroundRenewerOldestQueuedTimestampSeconds.Set(oldestQueuedTimestamp)
}

// ProcessSingleTag waits for a tag to be enqueued, and renews its
// lease. It may be called concurrently to process multiple tags at the
// same time. It returns false once the provided context is canceled.
func (br *BackgroundRenewer[TNamespace, TReference, TLease]) ProcessSingleTag(ctx context.Context) bool {
	br.lock.Lock()
	for br.queuedTags.Len() == 0 {
		// Upon failure, Wait() returns with the lock released.
		if err := br.queuedTagsWakeup.Wait(ctx, &br.lock); err != nil {
			return false
		}
	}
	t := br.queuedTags.Remove(br.queuedTags.Front()).(*backgroundTag[TNamespace])
	signedValue := t.signedValue
	br.updateQueueMetricsLocked()
	br.lock.Unlock()

	timeStart := br.clock.Now()
	_, result, err := renewLeaseOfTag(ctx, br.graphRenewer, br.tagUpdater, t.namespace, t.key, signedValue)
	if ctx.Err() != nil {
		return false
	}
	var outcome string
	switch {
	case err != nil:
		outcome = "Failed"
	case result == nil:
		outcome = "Incomplete"
	case result.RenewalDue:
		outcome = "RenewalDue"
	default:
		outcome = "Renewed"
	}
	now := br.clock.Now()
	backgroundRenewerDurationSeconds.WithLabelValues(outcome, status.Code(err).String()).Observe(now.Sub(timeStart).Seconds())
	if err != nil {
		br.errorLogger.Log(util.StatusWrap(err, "Failed to renew lease of tag in the background"))
	}

	br.lock.Lock()
	defer br.lock.Unlock()
	if !t.signedValue.Equal(signedValue) {
		br.queueTagLocked(t, now)
	} else {
		t.retryAfter = now.Add(br.retryInterval)
		t.processedTagsElement = br.processedTags.PushBack(t)
	}
	return true
}

type backgroundTagKey[TNamespace comparable] struct {
	namespace TNamespace
	key       tag.Key
}

// backgroundTag contains all state for a single tag that is tracked by
// BackgroundRenewer.
type backgroundTag[TNamespace comparable] struct {
	backgroundTagKey[TNamespace]
	signedValue tag.SignedValue

	// The time at which the tag was last added to queuedTags.
	queuedAt time.Time

	// If the tag is part of processedTags, its position in the
	// list, and the time at which it may be enqueued once again.
	processedTagsElement *list.Element
	retryAfter           time.Time
}
