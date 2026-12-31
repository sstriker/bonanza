package flatbacked_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/prometheus/client_golang/prometheus"
)

// getHashMapOperationCounts returns the number of Get() and Put()
// calls performed against a lossymap.HashMap with a given name, as
// reported through its Prometheus metrics. Calls that exceed the
// maximum number of attempts are not included.
func getHashMapOperationCounts(b *testing.B, name string) (gets, puts uint64) {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		b.Fatal(err)
	}
	for _, metricFamily := range metricFamilies {
		var count *uint64
		switch metricFamily.GetName() {
		case "buildbarn_lossymap_hash_map_get_attempts":
			count = &gets
		case "buildbarn_lossymap_hash_map_put_iterations":
			count = &puts
		default:
			continue
		}
		for _, metric := range metricFamily.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "name" && label.GetValue() == name {
					*count += metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return gets, puts
}

// BenchmarkStoreUploadObject measures UploadObject() against a leases
// map that is shared by concurrent callers. Callers either check for
// the existence of an object (no leases), write an object after a
// client uploaded it (leases of all children), or attach leases to
// children whose leases need to be renewed (leases of some children).
//
// As children are shared by many parents, most of the leases provided
// are already stored. Calls that attach leases either provide leases
// that are already stored, as happens when the shard holding the
// child did not renew it or when a mirrored replica did not request
// them, or renew leases by providing ones that are newer. The leases
// map is shared by all workloads, so that they don't need to fill it.
func BenchmarkStoreUploadObject(b *testing.B) {
	const (
		recordCount   = 1<<20 - 3 // Prime.
		childrenCount = 1 << 19
		parentsCount  = 1 << 12
		degree        = 64
		// Fraction of leases provided by writes that are newer
		// than the one stored, in percent.
		newerLeasesPercentage = 14
		// Number of children for which leases are attached.
		attachedLeasesCount = 4
	)

	childReferences := make([]object.LocalReference, childrenCount)
	for i := range childReferences {
		var rawIndex [8]byte
		binary.LittleEndian.PutUint64(rawIndex[:], uint64(i))
		hash := sha256.Sum256(rawIndex[:])
		childReferences[i] = object.MustNewSHA256V1LocalReference(hex.EncodeToString(hash[:]), 1000, 0, 0, 0)
	}
	slices.SortFunc(childReferences, object.LocalReference.CompareByHeight)
	random := rand.New(rand.NewPCG(1, 2))
	parents := make([]*object.Contents, parentsCount)
	flatParents := make(map[object.FlatReference]*object.Contents, parentsCount)
	for i := range parents {
		childIndices := map[int]struct{}{}
		for len(childIndices) < degree {
			childIndices[random.IntN(childrenCount)] = struct{}{}
		}
		outgoingReferences := make([]object.LocalReference, 0, degree)
		for _, childIndex := range slices.Sorted(maps.Keys(childIndices)) {
			outgoingReferences = append(outgoingReferences, childReferences[childIndex])
		}
		parents[i] = object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, outgoingReferences, []byte("Hello"))
		flatParents[parents[i].Flatten()] = parents[i].FlattenContents()
	}

	now := time.Now()
	initialLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Hour))
	getLeaseCutoffs := func() object.LeaseCutoffs {
		cutoff := now.Add(-2 * time.Hour)
		return object.LeaseCutoffs{Watermark: cutoff, Completeness: cutoff, Renewal: cutoff}
	}

	// Operations return the contents and children leases to
	// provide to UploadObject(). Only writes provide contents.
	type operation func(random *rand.Rand, parent *object.Contents, childrenLeases []object_flatbacked.Lease) (*object.Contents, []object_flatbacked.Lease)
	check := func(random *rand.Rand, parent *object.Contents, childrenLeases []object_flatbacked.Lease) (*object.Contents, []object_flatbacked.Lease) {
		return nil, nil
	}
	write := func(random *rand.Rand, parent *object.Contents, childrenLeases []object_flatbacked.Lease) (*object.Contents, []object_flatbacked.Lease) {
		for i := range childrenLeases {
			if random.IntN(100) < newerLeasesPercentage {
				childrenLeases[i] = object_flatbacked.NewLeaseFromTime(time.Now())
			} else {
				childrenLeases[i] = initialLease
			}
		}
		return parent, childrenLeases
	}
	attachLeases := func(random *rand.Rand, parent *object.Contents, childrenLeases []object_flatbacked.Lease) (*object.Contents, []object_flatbacked.Lease) {
		clear(childrenLeases)
		for range attachedLeasesCount {
			childrenLeases[random.IntN(degree)] = initialLease
		}
		return nil, childrenLeases
	}
	renewLeases := func(random *rand.Rand, parent *object.Contents, childrenLeases []object_flatbacked.Lease) (*object.Contents, []object_flatbacked.Lease) {
		clear(childrenLeases)
		newerLease := object_flatbacked.NewLeaseFromTime(time.Now())
		for range attachedLeasesCount {
			childrenLeases[random.IntN(degree)] = newerLease
		}
		return nil, childrenLeases
	}

	for _, backend := range []struct {
		name           string
		newRecordArray func(b *testing.B) lossymap.RecordArray[object.LocalReference, object_flatbacked.Lease, object_flatbacked.Lease]
	}{
		{
			name: "InMemory",
			newRecordArray: func(b *testing.B) lossymap.RecordArray[object.LocalReference, object_flatbacked.Lease, object_flatbacked.Lease] {
				return object_flatbacked.LeaseRecordArrayFactory.NewInMemoryRecordArray(recordCount)
			},
		},
		{
			name: "BlockDevice",
			newRecordArray: func(b *testing.B) lossymap.RecordArray[object.LocalReference, object_flatbacked.Lease, object_flatbacked.Lease] {
				blockDevice, _, _, err := blockdevice.NewBlockDeviceFromFile(
					filepath.Join(b.TempDir(), "leases"),
					recordCount*object_flatbacked.LeaseRecordArrayFactory.GetBlockDeviceBackedRecordSize(),
					/* zeroInitialize = */ true,
				)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { blockDevice.Close() })
				return object_flatbacked.LeaseRecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice)
			},
		},
	} {
		b.Run(backend.name, func(b *testing.B) {
			mapName := "BenchmarkStoreUploadObject" + backend.name
			leasesMap := newLeasesHashMap(backend.newRecordArray(b), recordCount, mapName)
			for _, childReference := range childReferences {
				if err := leasesMap.Put(childReference, initialLease, 0); err != nil {
					b.Fatal(err)
				}
			}
			store := object_flatbacked.NewStore(
				completeFlatStore{lease: now, contents: flatParents},
				clock.SystemClock,
				getLeaseCutoffs,
				leasesMap,
			)

			for _, workload := range []struct {
				name       string
				operations []operation
			}{
				{"Check", []operation{check}},
				{"Write", []operation{write}},
				{"AttachLeases", []operation{attachLeases}},
				{"RenewLeases", []operation{renewLeases}},
				// Half of the calls are checks.
				{"Mixed", []operation{check, check, write, attachLeases}},
			} {
				uploadObjects := func(random *rand.Rand, next func() bool) {
					childrenLeases := make([]object_flatbacked.Lease, degree)
					for next() {
						operation := workload.operations[random.IntN(len(workload.operations))]
						parent := parents[random.IntN(parentsCount)]
						contents, leases := operation(random, parent, childrenLeases)
						if _, err := store.UploadObject(b.Context(), parent.GetLocalReference(), contents, leases /* wantContentsIfIncomplete = */, false /* renewLeases = */, false); err != nil {
							b.Fatal(err)
						}
					}
				}
				for _, parallel := range []bool{false, true} {
					name := workload.name + "/Serial"
					if parallel {
						name = workload.name + "/Parallel"
					}
					b.Run(name, func(b *testing.B) {
						getsBefore, putsBefore := getHashMapOperationCounts(b, mapName)
						if parallel {
							var seed atomic.Uint64
							b.RunParallel(func(pb *testing.PB) {
								uploadObjects(rand.New(rand.NewPCG(seed.Add(1), 0)), pb.Next)
							})
						} else {
							uploadObjects(random, b.Loop)
						}
						b.StopTimer()
						getsAfter, putsAfter := getHashMapOperationCounts(b, mapName)
						b.ReportMetric(float64(getsAfter-getsBefore)/float64(b.N), "gets/op")
						b.ReportMetric(float64(putsAfter-putsBefore)/float64(b.N), "puts/op")
					})
				}
			}
		})
	}
}
