package local_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newOrderTestStore(watermark, leaseRenewalCutoff time.Time) tag.Store[object.Namespace, object_flatbacked.Lease] {
	tagsMap := lossymap.NewHashMap(
		tag_local.TagRecordArrayFactory.NewInMemoryRecordArray(16),
		func(k *lossymap.RecordKey[tag.Key]) uint64 { return uint64(k.Key.Hash[0]) + uint64(k.Attempt) },
		16,
		tag_local.CompareValuesForEviction,
		4,
		4,
		"test",
		lossymap.WithSameKeyReplacer(tag_local.ReplaceExistingValue),
	)
	return tag_local.NewStore(
		tagsMap,
		clock.SystemClock,
		func() time.Time { return watermark },
		func() time.Time { return leaseRenewalCutoff },
		time.Minute,
	)
}

type orderTestValues struct {
	key        tag.Key
	mutableOld tag.SignedValue
	mutableNew tag.SignedValue
	resultOld  tag.SignedValue
	resultNew  tag.SignedValue
	resultNewB tag.SignedValue
	replaced   tag.SignedValue
}

func newOrderTestValues(t *testing.T, now time.Time) orderTestValues {
	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey)),
		Hash:               sha256.Sum256([]byte("key")),
	}
	referenceA := object.MustNewSHA256V1LocalReference("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", 100, 0, 0, 0)
	referenceB := object.MustNewSHA256V1LocalReference("8b1a9953c4611296a827abf8c47804d7e6c49c6b0b9d0a6a6e7d5b6c4fbe1a2b", 100, 0, 0, 0)
	zero := time.Unix(0, 0)
	replacementEpoch := now.Add(-time.Second)
	sign := func(value tag.Value) tag.SignedValue {
		signedValue, err := value.Sign(privateKey, key.Hash)
		require.NoError(t, err)
		return signedValue
	}
	return orderTestValues{
		key:        key,
		mutableOld: sign(tag.Value{Reference: referenceA, Timestamp: now.Add(-3 * time.Hour)}),
		mutableNew: sign(tag.Value{Reference: referenceB, Timestamp: now.Add(-2 * time.Hour)}),
		resultOld:  sign(tag.Value{Reference: referenceA, Timestamp: now.Add(-3 * time.Hour), Epoch: &zero}),
		resultNew:  sign(tag.Value{Reference: referenceB, Timestamp: now.Add(-2 * time.Hour), Epoch: &zero}),
		resultNewB: sign(tag.Value{Reference: referenceA, Timestamp: now.Add(-time.Hour), Epoch: &zero}),
		replaced:   sign(tag.Value{Reference: referenceB, Timestamp: replacementEpoch, Epoch: &replacementEpoch}),
	}
}

func (v *orderTestValues) all() []tag.SignedValue {
	return []tag.SignedValue{v.mutableOld, v.mutableNew, v.resultOld, v.resultNew, v.resultNewB, v.replaced}
}

func permutations(n int, yield func([]int)) {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	var generate func(k int)
	generate = func(k int) {
		if k == n {
			yield(p)
			return
		}
		for i := k; i < n; i++ {
			p[k], p[i] = p[i], p[k]
			generate(k + 1)
			p[k], p[i] = p[i], p[k]
		}
	}
	generate(0)
}

func TestStoreOrderIndependence(t *testing.T) {
	// If all values are live, the value that is kept must not
	// depend on the order in which values are written, nor on
	// values being written more than once.
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	values := newOrderTestValues(t, now)
	lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	subsets := [][]tag.SignedValue{
		values.all(),
		{values.mutableOld, values.mutableNew, values.mutableNew},
		{values.resultOld, values.resultNew, values.resultNewB, values.resultOld},
		{values.resultNew, values.mutableOld, values.resultOld},
	}
	for _, subset := range subsets {
		var expected *tag.SignedValue
		permutations(len(subset), func(order []int) {
			store := newOrderTestStore(now.Add(-time.Hour), now.Add(-time.Hour))
			for _, i := range order {
				_, _, err := store.UpdateTag(ctx, namespace, values.key, subset[i], lease)
				require.NoError(t, err)
			}
			kept, complete, err := store.ResolveTag(ctx, namespace, values.key, nil)
			require.NoError(t, err)
			require.True(t, complete)
			if expected == nil {
				expected = &kept
			} else {
				require.True(t, kept.Equal(*expected), "Order %v yielded a different value", order)
			}
		})
	}

	// For the full set, the replacement must win.
	store := newOrderTestStore(now.Add(-time.Hour), now.Add(-time.Hour))
	for _, signedValue := range values.all() {
		_, _, err := store.UpdateTag(ctx, namespace, values.key, signedValue, lease)
		require.NoError(t, err)
	}
	kept, _, err := store.ResolveTag(ctx, namespace, values.key, nil)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.replaced))
}

func TestStoreFirstValueWins(t *testing.T) {
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	values := newOrderTestValues(t, now)
	lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	store := newOrderTestStore(now.Add(-time.Hour), now.Add(-time.Hour))

	// The first result that is written is kept, and returned to
	// subsequent writers.
	kept, _, err := store.UpdateTag(ctx, namespace, values.key, values.resultNew, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.resultNew))
	kept, complete, err := store.UpdateTag(ctx, namespace, values.key, values.resultNewB, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.resultNew))
	require.True(t, complete)

	// A result having an older timestamp replaces it.
	kept, _, err = store.UpdateTag(ctx, namespace, values.key, values.resultOld, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.resultOld))

	// Mutable values replace results, as their epoch is higher.
	kept, _, err = store.UpdateTag(ctx, namespace, values.key, values.mutableNew, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.mutableNew))

	// Results don't replace mutable values that are live.
	kept, _, err = store.UpdateTag(ctx, namespace, values.key, values.resultOld, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.mutableNew))

	// A replacement wins.
	kept, _, err = store.UpdateTag(ctx, namespace, values.key, values.replaced, lease)
	require.NoError(t, err)
	require.True(t, kept.Equal(values.replaced))
}

func TestStoreLiveness(t *testing.T) {
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	values := newOrderTestValues(t, now)
	watermark := now.Add(-time.Hour)
	leaseRenewalCutoff := now.Add(-30 * time.Minute)
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	notLiveLease := object_flatbacked.NewLeaseFromTime(now.Add(-2 * time.Hour))
	// Between the watermark and the lease renewal cutoff: live,
	// but not complete.
	renewableLease := object_flatbacked.NewLeaseFromTime(now.Add(-45 * time.Minute))

	all := values.all()
	t.Run("NotLiveLosesToLive", func(t *testing.T) {
		// A value that isn't live loses to one that is,
		// regardless of epochs and timestamps.
		for _, notLive := range all {
			for _, live := range all {
				if notLive.Equal(live) {
					continue
				}
				for _, liveFirst := range []bool{false, true} {
					store := newOrderTestStore(watermark, leaseRenewalCutoff)
					writes := []struct {
						signedValue tag.SignedValue
						lease       object_flatbacked.Lease
					}{{notLive, notLiveLease}, {live, liveLease}}
					if liveFirst {
						writes[0], writes[1] = writes[1], writes[0]
					}
					for _, w := range writes {
						_, _, err := store.UpdateTag(ctx, namespace, values.key, w.signedValue, w.lease)
						require.NoError(t, err)
					}
					kept, complete, err := store.ResolveTag(ctx, namespace, values.key, nil)
					require.NoError(t, err)
					require.True(t, kept.Equal(live))
					require.True(t, complete)
				}
			}
		}
	})

	t.Run("BothNotLive", func(t *testing.T) {
		// Values that aren't live follow the order of
		// tag.CompareValues().
		for _, a := range all {
			for _, b := range all {
				store := newOrderTestStore(watermark, leaseRenewalCutoff)
				for _, signedValue := range []tag.SignedValue{a, b} {
					_, _, err := store.UpdateTag(ctx, namespace, values.key, signedValue, notLiveLease)
					require.NoError(t, err)
				}
				expected := a
				if tag.CompareValues(&b, &a) > 0 {
					expected = b
				}
				kept, complete, err := store.ResolveTag(ctx, namespace, values.key, nil)
				require.NoError(t, err)
				require.True(t, kept.Equal(expected))
				require.False(t, complete)
			}
		}
	})

	t.Run("BetweenWatermarkAndCutoff", func(t *testing.T) {
		// A value whose lease lies between the watermark and
		// the lease renewal cutoff is due for renewal, but
		// still live. It must not lose its place to a value
		// that is preferred by tag.CompareValues().
		store := newOrderTestStore(watermark, leaseRenewalCutoff)
		_, _, err := store.UpdateTag(ctx, namespace, values.key, values.resultNew, renewableLease)
		require.NoError(t, err)
		kept, complete, err := store.UpdateTag(ctx, namespace, values.key, values.resultOld, notLiveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(values.resultNew))
		require.False(t, complete)

		// A value that is live and preferred by
		// tag.CompareValues() does replace it.
		kept, complete, err = store.UpdateTag(ctx, namespace, values.key, values.resultOld, liveLease)
		require.NoError(t, err)
		require.True(t, kept.Equal(values.resultOld))
		require.True(t, complete)
	})
}

func TestStoreFutureEpoch(t *testing.T) {
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	values := newOrderTestValues(t, now)
	store := newOrderTestStore(now.Add(-time.Hour), now.Add(-time.Hour))
	lease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))

	futureEpoch := now.Add(time.Hour)
	signedValue := values.resultNew
	signedValue.Value.Epoch = &futureEpoch
	_, _, err := store.UpdateTag(ctx, namespace, values.key, signedValue, lease)
	testutil.RequirePrefixedStatus(t, status.Error(codes.OutOfRange, "Timestamp or epoch of value lies in the future"), err)

	nearFutureEpoch := now.Add(30 * time.Second)
	signedValue.Value.Epoch = &nearFutureEpoch
	_, _, err = store.UpdateTag(ctx, namespace, values.key, signedValue, lease)
	require.NoError(t, err)
}

func TestStoreOrderOutcomes(t *testing.T) {
	// The reason for replacing a value is reported, distinguishing
	// replacements that change the reference from ones that don't.
	ctx := context.Background()
	var namespace object.Namespace
	now := time.Now()
	values := newOrderTestValues(t, now)
	liveLease := object_flatbacked.NewLeaseFromTime(now.Add(-time.Minute))
	zero := time.Unix(0, 0)
	_, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	values.key.SignaturePublicKey = *(*[ed25519.PublicKeySize]byte)(privateKey.Public().(ed25519.PublicKey))
	sign := func(value tag.Value) tag.SignedValue {
		signedValue, err := value.Sign(privateKey, values.key.Hash)
		require.NoError(t, err)
		return signedValue
	}
	referenceA := values.resultOld.Value.Reference
	referenceB := values.resultNew.Value.Reference
	older := now.Add(-3 * time.Hour)
	newer := now.Add(-2 * time.Hour)
	resultOlderA := sign(tag.Value{Reference: referenceA, Timestamp: older, Epoch: &zero})
	resultOlderB := sign(tag.Value{Reference: referenceB, Timestamp: older, Epoch: &zero})
	resultNewerA := sign(tag.Value{Reference: referenceA, Timestamp: newer, Epoch: &zero})
	resultNewerB := sign(tag.Value{Reference: referenceB, Timestamp: newer, Epoch: &zero})
	mutableNewerB := sign(tag.Value{Reference: referenceB, Timestamp: newer})

	for _, testCase := range []struct {
		name               string
		existing, provided tag.SignedValue
		existingLease      object_flatbacked.Lease
		providedLease      object_flatbacked.Lease
		outcome            string
		expected           tag.SignedValue
		// If set, the replacement of a value having epoch
		// zero by another object, and why.
		firstValueReplacement string
	}{
		{"Newer", resultOlderA, mutableNewerB, liveLease, liveLease, "replaced_newer", mutableNewerB, ""},
		{"SameTimestamp", resultOlderB, resultOlderA, liveLease, liveLease, "replaced_same_timestamp", resultOlderA, ""},
		{"OlderSameReference", resultNewerA, resultOlderA, liveLease, liveLease, "replaced_older_same_reference", resultOlderA, ""},
		{"OlderDifferentReference", resultNewerB, resultOlderA, liveLease, liveLease, "replaced_older_different_reference", resultOlderA, "created_earlier"},
		{"NotLiveSameReference", resultOlderA, resultNewerA, 0, liveLease, "replaced_not_live_same_reference", resultNewerA, ""},
		{"NotLiveDifferentReference", resultOlderA, resultNewerB, 0, liveLease, "replaced_not_live_different_reference", resultNewerB, "not_live"},
		{"KeptLiveSameReference", resultNewerA, resultOlderA, liveLease, 0, "kept_same_reference", resultNewerA, ""},
		{"KeptLiveDifferentReference", resultNewerB, resultOlderA, liveLease, 0, "kept_different_reference", resultNewerB, ""},
		{"KeptOlderDifferentReference", resultOlderA, resultNewerB, liveLease, liveLease, "kept_different_reference", resultOlderA, ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			store := newOrderTestStore(now.Add(-time.Hour), now.Add(-time.Hour))
			_, _, err := store.UpdateTag(ctx, namespace, values.key, testCase.existing, testCase.existingLease)
			require.NoError(t, err)
			before := getUpdatesTotal(t, testCase.outcome)
			replacementsBefore := getFirstValueReplacementsTotal(t)
			kept, _, err := store.UpdateTag(ctx, namespace, values.key, testCase.provided, testCase.providedLease)
			require.NoError(t, err)
			require.Equal(t, before+1, getUpdatesTotal(t, testCase.outcome))
			replacements := getFirstValueReplacementsTotal(t)
			for reason := range replacementsBefore {
				if reason != testCase.firstValueReplacement {
					require.Equal(t, replacementsBefore[reason], replacements[reason], reason)
				}
			}
			if testCase.firstValueReplacement != "" {
				require.Equal(t, replacementsBefore[testCase.firstValueReplacement]+1, replacements[testCase.firstValueReplacement])
			}
			require.True(t, kept.Equal(testCase.expected))
		})
	}
}

// getFirstValueReplacementsTotal returns the values of
// bonanza_tag_local_store_first_value_replacements_total, indexed by
// reason.
func getFirstValueReplacementsTotal(t *testing.T) map[string]float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	totals := map[string]float64{"created_earlier": 0, "not_live": 0}
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() != "bonanza_tag_local_store_first_value_replacements_total" {
			continue
		}
		for _, metric := range metricFamily.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" {
					totals[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
	}
	return totals
}
