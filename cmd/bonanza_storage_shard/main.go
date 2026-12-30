package main

import (
	"cmp"
	"context"
	"os"
	"time"

	"bonanza.build/pkg/proto/configuration/bonanza_storage_shard"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	object_leasemarshaling "bonanza.build/pkg/storage/object/leasemarshaling"
	object_local "bonanza.build/pkg/storage/object/local"
	object_metrics "bonanza.build/pkg/storage/object/metrics"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"
	"bonanza.build/pkg/storage/tag"
	tag_leasemarshaling "bonanza.build/pkg/storage/tag/leasemarshaling"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/global"
	bb_grpc "github.com/buildbarn/bb-storage/pkg/grpc"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: bonanza_storage_shard bonanza_storage_shard.jsonnet")
		}
		var configuration bonanza_storage_shard.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &configuration); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}
		lifecycleState, grpcClientFactory, err := global.ApplyConfiguration(configuration.GetGlobal(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		// Leases of objects are checked against the watermark
		// of the cluster. Leases close to the watermark are
		// renewed proactively.
		leaseRenewalFraction := configuration.GetLeaseRenewalFraction()
		if leaseRenewalFraction <= 0 || leaseRenewalFraction >= 1 {
			return status.Error(codes.InvalidArgument, "Lease renewal fraction must be positive and less than 1")
		}
		leaseReadMarginFraction := configuration.GetLeaseReadMarginFraction()
		if leaseReadMarginFraction <= 0 || leaseReadMarginFraction > leaseRenewalFraction {
			return status.Error(codes.InvalidArgument, "Lease read margin fraction must be positive and at most the lease renewal fraction")
		}

		// Objects may reference objects stored on other shards.
		// Leases are therefore checked against the highest
		// watermark of the cluster, which storage frontends
		// provide as part of their requests.
		//
		// The watermark of the local object store accounts for
		// data that is overwritten within the lookahead.
		// Watermarks provided by storage frontends that are
		// older than that are rejected, as other shards may
		// have lost data in the meantime.
		watermarkLookahead := configuration.GetWatermarkLookahead()
		if err := watermarkLookahead.CheckValid(); err != nil {
			return util.StatusWrap(err, "Invalid watermark lookahead")
		}

		leaseRenewalBytesPerSecond := configuration.GetLeaseRenewalBytesPerSecond()
		if leaseRenewalBytesPerSecond <= 0 {
			return status.Error(codes.InvalidArgument, "Lease renewal bytes per second must be positive")
		}

		// Operations of all gRPC servers share the semaphore,
		// so that the object store concurrency applies to the
		// process as a whole.
		objectStoreConcurrency := configuration.GetObjectStoreConcurrency()
		if objectStoreConcurrency <= 0 {
			return status.Error(codes.InvalidArgument, "Object store concurrency must be positive")
		}
		objectStoreSemaphore := semaphore.NewWeighted(objectStoreConcurrency)

		var localObjectStore object_local.Store
		var clusterWatermark *object.Watermark

		// Leases are only renewed proactively for objects that
		// are at risk of being overwritten in the near future,
		// as determined by the local object store. Objects in
		// other shards are assumed to be at a similar risk, as
		// objects are spread evenly across shards.
		getLeaseCutoffs := func() object.LeaseCutoffs {
			return localObjectStore.GetLeaseCutoffs().RaiseTo(clusterWatermark.Get())
		}

		// Create a map for leases of objects, so that
		// UploadDag() can reliably enforce that clients upload
		// complete DAGs.
		leasesMap, syncLeasesMap, err := lossymap.NewHashMapFromConfiguration(
			configuration.GetLeasesMap(),
			"LeasesMap",
			object_flatbacked.LeaseRecordArrayFactory,
			/* recordKeyHasher = */ func(k *lossymap.RecordKey[object.LocalReference]) uint64 {
				h := uint64(14695981039346656037)
				for _, c := range k.Key.GetRawReference() {
					h = (h ^ uint64(c)) * 1099511628211
				}
				return (h ^ uint64(k.Attempt)) * 1099511628211
			},
			/* valueComparator = */ func(a, b *object_flatbacked.Lease) int {
				return cmp.Compare(*a, *b)
			},
			/* persistent = */ true,
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to create leases map")
		}

		// Create storage for tags. Tags can be used to assign
		// arbitrary identifiers to objects.
		tagsMap, syncTagsMap, err := lossymap.NewHashMapFromConfiguration(
			configuration.GetTagsMap(),
			"TagsMap",
			tag_local.TagRecordArrayFactory,
			/* recordKeyHasher = */ func(k *lossymap.RecordKey[tag.Key]) uint64 {
				h := uint64(14695981039346656037)
				for _, c := range k.Key.SignaturePublicKey {
					h = (h ^ uint64(c)) * 1099511628211
				}
				for _, c := range k.Key.Hash {
					h = (h ^ uint64(c)) * 1099511628211
				}
				return (h ^ uint64(k.Attempt)) * 1099511628211
			},
			/* valueComparator = */ tag_local.CompareValuesWithLease,
			/* persistent = */ true,
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to create tags map")
		}

		// Construct a flat storage backend for objects. Objects
		// whose leases need to be renewed are rewritten, so
		// that they get a new lease.
		localObjectStore, err = object_local.NewStoreFromConfiguration(
			dependenciesGroup,
			configuration.GetLocalObjectStore(),
			&object_local.LeaseTrackingConfiguration{
				Clock:              clock.SystemClock,
				WatermarkLookahead: watermarkLookahead.AsDuration(),
				GetLeaseCutoffs:    getLeaseCutoffs,
				LeaseRefreshBudget: object_local.NewTokenBucketLeaseRefreshBudget(
					clock.SystemClock,
					leaseRenewalBytesPerSecond,
					objectStoreSemaphore,
				),
				LeaseRenewalFraction:    leaseRenewalFraction,
				LeaseReadMarginFraction: leaseReadMarginFraction,
				GetLastIncarnationsHash: func() []byte {
					return clusterWatermark.GetLastIncarnationsHash()
				},
				// The leases map and tags map contain
				// leases, which are trusted after a
				// clean restart. Ensure they are
				// persisted before the lease tracking
				// state is written.
				SyncOnCleanShutdown: func() error {
					if syncLeasesMap != nil {
						if err := syncLeasesMap(); err != nil {
							return util.StatusWrap(err, "Failed to synchronize leases map")
						}
					}
					if syncTagsMap != nil {
						if err := syncTagsMap(); err != nil {
							return util.StatusWrap(err, "Failed to synchronize tags map")
						}
					}
					return nil
				},
			},
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to create local object store")
		}

		// Storage frontends provide the incarnations of all
		// shards in the cluster as part of their requests. If
		// these change, leases are invalidated by raising the
		// watermark of the local object store. This causes the
		// raise to be reported to storage frontends, which
		// propagate it to all other shards. Preserve the last
		// value received across clean restarts.
		incarnation, lastIncarnationsHash := localObjectStore.GetIncarnation()
		clusterWatermark = object.NewWatermark(
			clock.SystemClock,
			watermarkLookahead.AsDuration(),
			incarnation,
			lastIncarnationsHash,
			localObjectStore.InvalidateLeases,
		)

		// Expose the values from which the cutoffs of leases are
		// computed, so that it can be determined why the local
		// object store refreshes objects.
		timestampSeconds := func(get func() time.Time) func() float64 {
			return func() float64 {
				t := get()
				if t.IsZero() {
					return 0
				}
				return float64(t.UnixNano()) / 1e9
			}
		}
		leaseTrackingStatistic := func(get func(*object_local.LeaseTrackingStatistics) float64) func() float64 {
			return func() float64 {
				statistics := localObjectStore.GetLeaseTrackingStatistics()
				return get(&statistics)
			}
		}
		prometheus.MustRegister(
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "cluster_watermark_timestamp_seconds",
					Help:      "Highest watermark of the cluster provided by storage frontends, as a Unix timestamp in seconds, or zero if none has been provided.",
				},
				timestampSeconds(clusterWatermark.Get),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_watermark_timestamp_seconds",
					Help:      "Watermark of the local object store, as a Unix timestamp in seconds. Data written before this time may be overwritten within the watermark lookahead. It rises as data gets overwritten or discarded, and is raised to the current time when leases are invalidated.",
				},
				timestampSeconds(func() time.Time { return localObjectStore.GetLeaseCutoffs().Watermark }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_lease_renewal_cutoff_timestamp_seconds",
					Help:      "Lease renewal cutoff of the local object store, as a Unix timestamp in seconds. Objects are refreshed if their lease is below the highest of this value, the cluster watermark and the watermark of the local object store.",
				},
				timestampSeconds(func() time.Time { return localObjectStore.GetLeaseCutoffs().Renewal }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_expired_bytes",
					Help:      "Amount of data in the ring buffer of the local object store whose lease is below the highest of the watermark of the cluster and that of the local object store, in bytes. This includes data that has since been rewritten, meaning that this remains above zero once the ring buffer has been filled.",
				},
				leaseTrackingStatistic(func(s *object_local.LeaseTrackingStatistics) float64 { return float64(s.ExpiredBytes) }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_renewal_due_bytes",
					Help:      "Amount of data in the ring buffer of the local object store whose lease is below the lease renewal cutoff, in bytes, including data whose lease is expired. As this also includes data that has since been rewritten, it is an upper bound on the amount of data that needs to be rewritten to renew leases.",
				},
				leaseTrackingStatistic(func(s *object_local.LeaseTrackingStatistics) float64 { return float64(s.RenewalDueBytes) }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_write_cursor_bytes",
					Help:      "Total amount of data written to the ring buffer of the local object store, in bytes. The position of the write cursor is this value modulo the size of the ring buffer.",
				},
				leaseTrackingStatistic(func(s *object_local.LeaseTrackingStatistics) float64 { return float64(s.MaximumLocation) }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_timeline_entries",
					Help:      "Number of points in time at which writes against the local object store are tracked for the purpose of computing leases.",
				},
				leaseTrackingStatistic(func(s *object_local.LeaseTrackingStatistics) float64 { return float64(s.TimelineEntries) }),
			),
			prometheus.NewGaugeFunc(
				prometheus.GaugeOpts{
					Namespace: "bonanza",
					Subsystem: "object",
					Name:      "local_store_timeline_largest_bucket_bytes",
					Help:      "Largest amount of consecutive data in the ring buffer of the local object store having the same lease, in bytes. This is the amount of data that becomes due for renewal when the lease renewal cutoff advances by one entry of the timeline.",
				},
				leaseTrackingStatistic(func(s *object_local.LeaseTrackingStatistics) float64 { return float64(s.TimelineLargestBucketBytes) }),
			),
		)

		flatBackedObjectStore := object_flatbacked.NewStore(
			localObjectStore,
			clock.SystemClock,
			getLeaseCutoffs,
			leasesMap,
		)

		tagStore := tag_local.NewStore(
			tagsMap,
			clock.SystemClock,
			getLeaseCutoffs,
		)

		// Expose metrics on the operations performed against
		// the object store of this shard.
		objectDownloader := object_metrics.NewDownloader[object.LocalReference](
			flatBackedObjectStore,
			clock.SystemClock,
			"local",
		)
		objectUploader := object_metrics.NewUploader[object.LocalReference, object_flatbacked.Lease](
			flatBackedObjectStore,
			clock.SystemClock,
			"local",
		)

		// Expose all storage backends via gRPC.
		leaseMarshaler := object_flatbacked.LeaseMarshaler
		if err := bb_grpc.NewServersFromConfigurationAndServe(
			configuration.GetGrpcServers(),
			func(s grpc.ServiceRegistrar) {
				object_pb.RegisterDownloaderServer(
					s,
					object.NewDownloaderServer(
						object_namespacemapping.NewNamespaceRemovingDownloader[object.GlobalReference](
							objectDownloader,
						),
					),
				)
				object_pb.RegisterUploaderServer(
					s,
					object.NewUploaderServer(
						object_leasemarshaling.NewUploader(
							object_namespacemapping.NewNamespaceRemovingUploader[object.GlobalReference](
								objectUploader,
							),
							leaseMarshaler,
						),
						clusterWatermark,
						/* getWatermark = */ func() (time.Time, time.Time) {
							return localObjectStore.GetLeaseCutoffs().Watermark, clock.SystemClock.Now()
						},
						objectStoreSemaphore,
					),
				)
				tag_pb.RegisterResolverServer(
					s,
					tag.NewResolverServer(
						tagStore,
						clusterWatermark,
					),
				)
				tag_pb.RegisterUpdaterServer(
					s,
					tag.NewUpdaterServer(
						tag_leasemarshaling.NewUpdater(
							tagStore,
							leaseMarshaler,
						),
						clusterWatermark,
					),
				)
			},
			siblingsGroup,
			grpcClientFactory,
		); err != nil {
			return util.StatusWrap(err, "gRPC server failure")
		}

		lifecycleState.MarkReadyAndWait(siblingsGroup)
		return nil
	})
}
