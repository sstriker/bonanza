// storageload is a load generator for Bonanza's storage cluster.
//
// It mimics the write path of bonanza_builder during a cold build:
// objects are captured into a buffered.ObjectPool, which streams them
// to bonanza_storage_frontend through the dag.Uploader API, exactly
// like bonanza_builder does. In addition, every unit of work performs a
// (negative) tag lookup and writes a tag, mimicking the cache lookups
// and cache writes of an evaluation. A fraction of the units wait for
// their root object to be exported, mimicking actions that need their
// input root to be present in storage before they can be sent to a
// worker.
//
// Usage:
//
//	storageload -socket $STATE_PATH/bonanza_storage_frontend.sock -objects 300000
//
// It can also mimic a build that is fully cached, by resolving the tags
// that were written by an earlier run using the same seed, and
// downloading the root objects they reference. The number of units to
// replay is the one that was reported by the earlier run:
//
//	storageload -socket $STATE_PATH/bonanza_storage_frontend.sock -seed 1 -replay-units 13000
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var (
	socket       = flag.String("socket", "", "Path of the storage frontend's UNIX socket")
	totalObjects = flag.Int64("objects", 300000, "Number of new objects to create")
	workers      = flag.Int("workers", 16, "Number of concurrent units of work")
	exportFrac   = flag.Float64("export-fraction", 0.2, "Fraction of units that wait for their root to be exported (actions)")
	shareFrac    = flag.Float64("share-fraction", 0.2, "Probability that a parent also references an object created by an earlier unit")
	meanSize     = flag.Float64("mean-size", 1400, "Mean size of leaf objects in bytes")
	seed         = flag.Uint64("seed", uint64(time.Now().UnixNano()), "Random seed; objects differ between seeds")
	instance     = flag.String("instance", "storageload", "Instance name")
	noTags       = flag.Bool("no-tags", false, "Don't resolve and update tags")
	writeRate    = flag.Float64("write-rate", 0, "Maximum number of bytes of new objects to create per second, or zero if unlimited")

	replayUnits    = flag.Int64("replay-units", 0, "If set, don't create any objects, but resolve the tags and download the roots of this number of units created by an earlier run using the same seed")
	replayRenew    = flag.Bool("replay-renew", true, "Have leases of replayed units renewed. If disabled, tags are resolved without checking whether their graphs are complete")
	replayDuration = flag.Duration("replay-duration", 0, "If set, replay the units repeatedly for this amount of time, instead of once")
)

// createdObjectMonitor is the CreatedObjectMonitor of all objects
// created by the load generator. Nothing needs to be done when they are
// written to storage.
type createdObjectMonitor struct{}

func (createdObjectMonitor) ReportWritten(sizeBytes int) {}

type captured struct {
	ref  object.LocalReference
	meta buffered.ReferenceMetadata
}

func main() {
	flag.Parse()
	if *replayUnits < 0 || (*replayDuration > 0 && *replayUnits == 0) {
		log.Fatal("-replay-units must be positive")
	}
	ctx := context.Background()

	conn, err := grpc.NewClient("unix://"+*socket, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		log.Fatal(err)
	}
	namespace, err := object.NewNamespace(object_pb.Namespace_builder{
		InstanceName:    *instance,
		ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
	}.Build())
	if err != nil {
		log.Fatal(err)
	}

	// Derive the key from the seed, so that tags can be resolved by
	// later runs.
	keySeed := sha256.Sum256(fmt.Appendf(nil, "%d", *seed))
	privateKey := ed25519.NewKeyFromSeed(keySeed[:])
	publicKey := *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey))
	tagResolver := tag_grpc.NewResolver(tag_pb.NewResolverClient(conn), nil)

	if *replayUnits > 0 {
		if err := replay(ctx, conn, namespace, tagResolver, publicKey); err != nil {
			log.Fatal(err)
		}
		return
	}

	pool := buffered.NewObjectPool(
		object.NewLimit(object_pb.Limit_builder{Count: 1e6, SizeBytes: 2e9}.Build()),
		eviction.NewLRUSet[object.LocalReference](),
	)
	objectManager := buffered.NewObjectManager(pool)
	tagUpdater := buffered.NewTagBoundUpdater(pool, privateKey, clock.SystemClock)

	sendCtx, cancelSend := context.WithCancel(ctx)
	sendErr := make(chan error, 1)
	go func() { sendErr <- pool.SendQueuedObjects(sendCtx, dag_pb.NewUploaderClient(conn), namespace) }()

	var (
		created, createdBytes, units, tagLookups, exports atomic.Int64
		sharedLock                                        sync.Mutex
		shared                                            []captured
		latLock                                           sync.Mutex
		exportLatencies, lookupLatencies                  []time.Duration
		rootsLock                                         sync.Mutex
		roots                                             []buffered.Reference
		writeRateLock                                     sync.Mutex
		nextCreateAt                                      time.Time
	)

	start := time.Now()
	capture := func(ctx context.Context, rng *rand.Rand, children []captured, size int) (captured, error) {
		slices.SortFunc(children, func(a, b captured) int { return bytes.Compare(a.ref.GetRawReference(), b.ref.GetRawReference()) })
		children = slices.CompactFunc(children, func(a, b captured) bool { return a.ref == b.ref })
		refs := make([]object.LocalReference, 0, len(children))
		metas := make([]buffered.ReferenceMetadata, 0, len(children))
		for _, c := range children {
			refs = append(refs, c.ref)
			metas = append(metas, c.meta)
		}
		data := make([]byte, len(children)*object.SHA256V1ReferenceSizeBytes+size)
		for i := len(children) * object.SHA256V1ReferenceSizeBytes; i < len(data); i += 8 {
			v := rng.Uint64()
			for j := 0; j < 8 && i+j < len(data); j++ {
				data[i+j] = byte(v >> (8 * j))
			}
		}
		createdBytes.Add(int64(len(data)))
		if *writeRate > 0 {
			// Wait until the objects created before this one
			// fit within the rate. Don't compensate for
			// periods during which fewer objects were created.
			writeRateLock.Lock()
			createAt := time.Now()
			if createAt.Before(nextCreateAt) {
				createAt = nextCreateAt
			}
			nextCreateAt = createAt.Add(time.Duration(float64(len(data)) / *writeRate * float64(time.Second)))
			writeRateLock.Unlock()
			time.Sleep(time.Until(createAt))
		}
		contents, err := object.SHA256V1ReferenceFormat.NewContents(refs, data)
		if err != nil {
			return captured{}, err
		}
		meta, err := objectManager.CaptureCreatedObject(ctx, model_core.CreatedObject[buffered.ReferenceMetadata]{Contents: contents, Metadata: metas, Monitor: createdObjectMonitor{}})
		if err != nil {
			return captured{}, err
		}
		created.Add(1)
		return captured{ref: contents.GetLocalReference(), meta: meta}, nil
	}

	leafSize := func(rng *rand.Rand) int {
		// Log-normal with sigma 1, scaled to the requested mean.
		sigma := 1.0
		mu := math.Log(*meanSize) - sigma*sigma/2
		s := int(math.Exp(mu + sigma*rng.NormFloat64()))
		return min(max(s, 16), 1<<20)
	}

	startCPU := processCPU()
	group, groupCtx := errgroup.WithContext(ctx)
	for w := 0; w < *workers; w++ {
		rng := rand.New(rand.NewPCG(*seed, uint64(w)))
		group.Go(func() error {
			for created.Load() < *totalObjects {
				keyHash := unitKeyHash(units.Add(1))

				// Cache lookup, which misses on a cold cache.
				if !*noTags {
					t := time.Now()
					if _, _, _, err := tagResolver.ResolveTag(groupCtx, namespace, tag.Key{SignaturePublicKey: publicKey, Hash: keyHash}, nil); err == nil {
						return fmt.Errorf("tag unexpectedly found")
					}
					d := time.Since(t)
					tagLookups.Add(1)
					latLock.Lock()
					lookupLatencies = append(lookupLatencies, d)
					latLock.Unlock()
				}

				// Create a tree of objects: 4-40 leaves,
				// grouped into parents of degree <= 16.
				level := make([]captured, 0, 40)
				for range 4 + rng.IntN(37) {
					c, err := capture(groupCtx, rng, nil, leafSize(rng))
					if err != nil {
						return err
					}
					level = append(level, c)
				}
				for len(level) > 1 {
					var next []captured
					for i := 0; i < len(level); i += 16 {
						children := slices.Clone(level[i:min(i+16, len(level))])
						if rng.Float64() < *shareFrac {
							sharedLock.Lock()
							if len(shared) > 0 {
								children = append(children, shared[rng.IntN(len(shared))])
							}
							sharedLock.Unlock()
						}
						c, err := capture(groupCtx, rng, children, 64+rng.IntN(512))
						if err != nil {
							return err
						}
						next = append(next, c)
					}
					level = next
				}
				root := level[0]
				sharedLock.Lock()
				if len(shared) < 100000 {
					shared = append(shared, root)
				} else {
					shared[rng.IntN(len(shared))] = root
				}
				sharedLock.Unlock()

				rootRef := objectManager.ReferenceObject(model_core.MetadataEntry[buffered.ReferenceMetadata]{LocalReference: root.ref, Metadata: root.meta})
				if !*noTags {
					if err := tagUpdater.UpdateTag(groupCtx, keyHash, rootRef); err != nil {
						return err
					}
				}
				if rng.Float64() < *exportFrac {
					t := time.Now()
					if _, err := buffered.ObjectExporter.ExportReference(groupCtx, rootRef); err != nil {
						return err
					}
					d := time.Since(t)
					exports.Add(1)
					latLock.Lock()
					exportLatencies = append(exportLatencies, d)
					latLock.Unlock()
				} else {
					rootsLock.Lock()
					roots = append(roots, rootRef)
					rootsLock.Unlock()
				}
			}
			return nil
		})
	}

	// Progress reporting.
	stopProgress := make(chan struct{})
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopProgress:
				return
			case <-t.C:
				fmt.Fprintf(os.Stderr, "[%5.0fs] created %d objects\n", time.Since(start).Seconds(), created.Load())
			}
		}
	}()

	if err := group.Wait(); err != nil {
		log.Fatal(err)
	}
	generated := time.Since(start)
	// Wait for all objects and tags to be written.
	for _, r := range roots {
		if _, err := buffered.ObjectExporter.ExportReference(ctx, r); err != nil {
			log.Fatal(err)
		}
	}
	if err := pool.FlushTags(ctx); err != nil {
		log.Fatal(err)
	}
	total := time.Since(start)
	close(stopProgress)
	cancelSend()
	if err := <-sendErr; err != nil {
		log.Fatal(err)
	}

	n := created.Load()
	fmt.Printf("seed=%d objects=%d bytes=%d units=%d tag_lookups=%d exports=%d\n", *seed, n, createdBytes.Load(), units.Load(), tagLookups.Load(), exports.Load())
	fmt.Printf("generate_s=%.1f total_s=%.1f objects_per_s=%.0f loadgen_cpu_s=%.1f\n", generated.Seconds(), total.Seconds(), float64(n)/total.Seconds(), processCPU()-startCPU)
	fmt.Printf("export_latency p50=%v p90=%v p99=%v max=%v\n", percentile(exportLatencies, 0.5), percentile(exportLatencies, 0.9), percentile(exportLatencies, 0.99), percentile(exportLatencies, 1))
	fmt.Printf("lookup_latency p50=%v p90=%v p99=%v\n", percentile(lookupLatencies, 0.5), percentile(lookupLatencies, 0.9), percentile(lookupLatencies, 0.99))
}

// unitKeyHash returns the hash contained in the key of the tag that is
// written by a unit of work. It only depends on the seed and the number
// of the unit, so that tags can be resolved by later runs.
func unitKeyHash(unit int64) [sha256.Size]byte {
	return sha256.Sum256(fmt.Appendf(nil, "%d/%d", *seed, unit))
}

func percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	return d[min(len(d)-1, int(float64(len(d))*p))]
}
