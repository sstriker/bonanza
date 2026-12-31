package main

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	"bonanza.build/pkg/storage/tag"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// replay resolves the tags that were written by an earlier run, and
// downloads the root objects they reference. This mimics a build whose
// results are all cached.
func replay(ctx context.Context, conn grpc.ClientConnInterface, namespace object.Namespace, tagResolver tag.Resolver[object.Namespace], publicKey [ed25519.PublicKeySize]byte) error {
	downloader := object_grpc.NewDownloader(object_pb.NewDownloaderClient(conn))

	var (
		started, resolved, downloaded         atomic.Int64
		incomplete, missingTags, missingRoots atomic.Int64
		latLock                               sync.Mutex
		resolveLatencies, downloadLatencies   []time.Duration
	)
	start := time.Now()

	// Tags created before the minimum timestamp are returned without
	// checking whether the graph they reference is complete. This
	// allows reads to be measured in isolation.
	var minimumTimestamp *time.Time
	if !*replayRenew {
		minimumTimestamp = &start
	}

	group, groupCtx := errgroup.WithContext(ctx)
	for range *workers {
		group.Go(func() error {
			for {
				i := started.Add(1) - 1
				if *replayDuration > 0 {
					if time.Since(start) >= *replayDuration {
						return nil
					}
				} else if i >= *replayUnits {
					return nil
				}

				t := time.Now()
				signedValue, complete, _, err := tagResolver.ResolveTag(
					groupCtx,
					namespace,
					tag.Key{
						SignaturePublicKey: publicKey,
						Hash:               unitKeyHash(i%*replayUnits + 1),
					},
					minimumTimestamp,
				)
				resolveLatency := time.Since(t)
				if status.Code(err) == codes.NotFound {
					missingTags.Add(1)
					continue
				} else if err != nil {
					return err
				}
				resolved.Add(1)
				latLock.Lock()
				resolveLatencies = append(resolveLatencies, resolveLatency)
				latLock.Unlock()
				if *replayRenew && !complete {
					incomplete.Add(1)
					continue
				}

				t = time.Now()
				if _, err := downloader.DownloadObject(groupCtx, namespace.WithLocalReference(signedValue.Value.Reference)); status.Code(err) == codes.NotFound && !*replayRenew {
					missingRoots.Add(1)
					continue
				} else if err != nil {
					// If the tag was reported as
					// being complete, the root must
					// be present.
					return fmt.Errorf("download root %s: %w", signedValue.Value.Reference, err)
				}
				d := time.Since(t)
				downloaded.Add(1)
				latLock.Lock()
				downloadLatencies = append(downloadLatencies, d)
				latLock.Unlock()
			}
		})
	}

	// Progress reporting.
	stopProgress := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopProgress:
				return
			case <-ticker.C:
				fmt.Fprintf(os.Stderr, "[%5.0fs] resolved %d tags, downloaded %d roots\n", time.Since(start).Seconds(), resolved.Load(), downloaded.Load())
			}
		}
	}()

	err := group.Wait()
	close(stopProgress)
	if err != nil {
		return err
	}

	var totalResolveLatency time.Duration
	for _, d := range resolveLatencies {
		totalResolveLatency += d
	}
	fmt.Printf("resolved=%d incomplete=%d missing_tags=%d missing_roots=%d downloaded=%d total_s=%.1f\n", resolved.Load(), incomplete.Load(), missingTags.Load(), missingRoots.Load(), downloaded.Load(), time.Since(start).Seconds())
	fmt.Printf("resolve_latency p50=%v p90=%v p99=%v max=%v total=%v\n", percentile(resolveLatencies, 0.5), percentile(resolveLatencies, 0.9), percentile(resolveLatencies, 0.99), percentile(resolveLatencies, 1), totalResolveLatency)
	fmt.Printf("download_latency p50=%v p90=%v p99=%v max=%v\n", percentile(downloadLatencies, 0.5), percentile(downloadLatencies, 0.9), percentile(downloadLatencies, 0.99), percentile(downloadLatencies, 1))
	return nil
}
