package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// cacheTestStorage is a simple in-memory implementation of an object
// store and tag store. It is used to test that results uploaded into
// the cache by one build can be used by subsequent builds.
type cacheTestStorage struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
	tags    map[[sha256.Size]byte]object.LocalReference
	// The timestamps of the values of tags that were written
	// through UpdateResultTag().
	resultTimestamps map[[sha256.Size]byte]time.Time

	// The number of tags that were resolved, and the number of
	// those that were resolved successfully.
	tagResolves      int
	tagResolvesFound int
	// The keys of the tags that were written, in order.
	writes []([sha256.Size]byte)
	// Tags that were resolved successfully, and the length of
	// writes, at the last call to collectGarbage().
	resolvedTags     map[[sha256.Size]byte]struct{}
	garbageCollected int
	// The decoding parameters with which objects were encoded by
	// the keyed encoder, indexed by the SHA-256 hash of their
	// encoded payload (see recordingKeyedEncoder).
	keyedDecodingParameters map[[sha256.Size]byte][]byte
}

func newCacheTestStorage() *cacheTestStorage {
	return &cacheTestStorage{
		objects:                 map[object.LocalReference]*object.Contents{},
		tags:                    map[[sha256.Size]byte]object.LocalReference{},
		resultTimestamps:        map[[sha256.Size]byte]time.Time{},
		resolvedTags:            map[[sha256.Size]byte]struct{}{},
		keyedDecodingParameters: map[[sha256.Size]byte][]byte{},
	}
}

type cacheTestMetadata struct{}

func (cacheTestMetadata) Discard() {}

func (s *cacheTestStorage) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	s.lock.Lock()
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	s.lock.Unlock()
	return cacheTestMetadata{}, nil
}

func (*cacheTestStorage) CaptureExistingObject(reference object.LocalReference) model_core.ReferenceMetadata {
	return cacheTestMetadata{}
}

func (*cacheTestStorage) ReferenceObject(capturedObject model_core.MetadataEntry[model_core.ReferenceMetadata]) object.LocalReference {
	return capturedObject.LocalReference
}

func (s *cacheTestStorage) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	s.lock.Lock()
	contents, ok := s.objects[reference]
	s.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (s *cacheTestStorage) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (object.LocalReference, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.tagResolves++
	reference, ok := s.tags[keyHash]
	if !ok {
		return object.LocalReference{}, status.Error(codes.NotFound, "Tag not found")
	}
	s.tagResolvesFound++
	s.resolvedTags[keyHash] = struct{}{}
	return reference, nil
}

func (s *cacheTestStorage) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) error {
	s.lock.Lock()
	s.tags[keyHash] = reference
	delete(s.resultTimestamps, keyHash)
	s.writes = append(s.writes, keyHash)
	s.lock.Unlock()
	return nil
}

func (s *cacheTestStorage) UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference, receiver model_tag.ResultTagReceiver[object.LocalReference]) error {
	receiver(s.updateResultTag(keyHash, reference, time.Unix(0, 0)))
	return nil
}

// updateResultTag writes a value with epoch zero, like storage does:
// a value written without an epoch is kept, and among values with
// epoch zero, the one having the lowest timestamp is kept. The
// reference of the value that is kept is returned, and whether it was
// written as a result.
func (s *cacheTestStorage) updateResultTag(keyHash [sha256.Size]byte, reference object.LocalReference, timestamp time.Time) (object.LocalReference, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.writes = append(s.writes, keyHash)
	if existing, ok := s.tags[keyHash]; ok {
		existingTimestamp, isResult := s.resultTimestamps[keyHash]
		if !isResult || !timestamp.Before(existingTimestamp) {
			return existing, isResult
		}
	}
	s.tags[keyHash] = reference
	s.resultTimestamps[keyHash] = timestamp
	return reference, true
}

// evictResultTags removes all tags whose values were written through
// UpdateResultTag().
func (s *cacheTestStorage) evictResultTags() {
	s.lock.Lock()
	defer s.lock.Unlock()
	for keyHash := range s.resultTimestamps {
		delete(s.tags, keyHash)
	}
	clear(s.resultTimestamps)
}

// cacheTestTagStore is the tag store of a cacheTestHarness. It writes
// values through UpdateResultTag() with the time of the harness's
// clock as their timestamp. It can hold these writes back, so that
// tests can let them arrive after writes of other builds.
type cacheTestTagStore struct {
	*cacheTestStorage
	harness *cacheTestHarness
}

func (s cacheTestTagStore) UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference, receiver model_tag.ResultTagReceiver[object.LocalReference]) error {
	h := s.harness
	timestamp := h.clock.now
	write := func() {
		kept, keptIsResult := s.updateResultTag(keyHash, reference, timestamp)
		if h.reportResultTagsSuperseded {
			kept = cacheTestKeyReference(0)
		}
		receiver(kept, keptIsResult)
	}
	h.heldResultTagsLock.Lock()
	defer h.heldResultTagsLock.Unlock()
	if h.holdResultTags {
		h.heldResultTags = append(h.heldResultTags, write)
	} else {
		write()
	}
	return nil
}

// getWrites returns the keys of the tags that were written, in order.
func (s *cacheTestStorage) getWrites() [][sha256.Size]byte {
	s.lock.Lock()
	defer s.lock.Unlock()
	return slices.Clone(s.writes)
}

// cacheTestClock is a clock whose time can be adjusted by tests.
type cacheTestClock struct {
	clock.Clock
	now time.Time
}

func (c *cacheTestClock) Now() time.Time {
	return c.now
}

// cacheTestComputer is a Computer whose keys are UInt32Values, and
// whose values are UInt32Values as well. The value of each key is
// computed by calling into a function provided by the test. It keeps
// track of the number of times each key is evaluated.
//
// In addition to that, it supports StringValue keys that return the
// value of the key that is requested by the test. Tests should use a
// different StringValue key during every build, so that it is always
// evaluated. This allows tests to observe the value of the requested
// key, regardless of whether it was obtained from the cache.
type cacheTestComputer struct {
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool)
	root      uint32

	lock        sync.Mutex
	evaluations map[uint32]int
	rootValue   uint32
}

func (*cacheTestComputer) getValue(e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata], key uint32) (uint32, bool) {
	value := e.GetValue(
		model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newTestKey(
			cacheTestKeyMessage(key),
		)),
		uint32ValueUnmarshaler,
	)
	if !value.IsSet() {
		return 0, false
	}
	return value.Message.(wellknown.UInt32ValueView).GetValue(), true
}

func (c *cacheTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	if _, ok := decodeTestKey(key).(*wrapperspb.StringValue); ok {
		v, ok := c.getValue(e, c.root)
		if !ok {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
		}
		c.lock.Lock()
		c.rootValue = v
		c.lock.Unlock()
		return protoValue(
			&wrapperspb.UInt32Value{Value: v},
		), nil
	}

	var n uint32
	switch k := decodeTestKey(key).(type) {
	case *wrapperspb.UInt32Value:
		n = k.Value
	case *wrapperspb.Int64Value:
		n = uint32(k.Value)
	case *wrapperspb.UInt64Value:
		n = uint32(k.Value)
	case *wrapperspb.Int32Value:
		n = uint32(k.Value)
	case *wrapperspb.DoubleValue:
		n = uint32(k.Value)
	case *wrapperspb.BytesValue:
		n = binary.BigEndian.Uint32(k.Value)
	default:
		panic("unexpected key type")
	}
	c.lock.Lock()
	c.evaluations[n]++
	c.lock.Unlock()

	v, ok := c.functions[n](func(dependency uint32) (uint32, bool) {
		return c.getValue(e, dependency)
	})
	if !ok {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	return protoValue(
		&wrapperspb.UInt32Value{Value: v},
	), nil
}

func (*cacheTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	panic("values do not have objects")
}

// cacheTestHarness can be used to perform successive builds that
// share the same cache.
type cacheTestHarness struct {
	storage                   *cacheTestStorage
	clock                     *cacheTestClock
	graphletReader            model_parser.MessageObjectReader[object.LocalReference, model_evaluation_pb.GraphletView]
	lookupResultReader        model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResultView]
	lookupResultInitialReader model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView]
	keysReader                model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]]
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder
	cacheKeyedEncoder         model_encoding.KeyedBinaryEncoder
	builds                    int

	// Queues to use for the next build. If unset, build() creates
	// its own.
	queues model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]

	// The number of hoisted dependencies up to which dependencies
	// are nested into graphlets during the next build.
	maximumHoistedDependenciesCount int

	// The frontier to use during the next build, if any.
	frontier *model_evaluation.Frontier
	// The key types that are never cached during the next build,
	// if any.
	neverCached *model_evaluation.NeverCachedKeyTypes
	// The key types of functions that are not pure during the next
	// build, if any.
	impureKeyTypes []string
	// The number of times the last build was restarted, because
	// it was superseded.
	restarts uint32
	// If set, called by build() before every attempt to perform
	// the build, starting at one.
	beforeAttempt func(attempt int)
	// If set, writes through UpdateResultTag() report that storage
	// kept another value, regardless of the value that it kept.
	reportResultTagsSuperseded bool
	// If set, writes through UpdateResultTag() are held back until
	// releaseResultTags() is called.
	holdResultTags     bool
	heldResultTagsLock sync.Mutex
	heldResultTags     []func()

	// If set, called by build() after evaluation completes and
	// before results are uploaded.
	inspect func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])
	// If set, called by build() after results are uploaded.
	afterUpload func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])
	// If set, the name of the probe key of the next build, as
	// opposed to one that is unique to every build.
	probeName string
	// If set, the number of goroutines that upload keys while
	// evaluation is still in progress, as builders do. Otherwise,
	// keys are uploaded one at a time after evaluation completes.
	concurrentUploaders int
}

const cacheTestIndirectionMaximumAge = time.Hour

func newCacheTestHarness(t *testing.T) *cacheTestHarness {
	return newCacheTestHarnessWithStorage(newCacheTestStorage())
}

// newCacheTestHarnessWithStorage creates a harness that uses existing
// storage, so that builds of multiple harnesses can share a cache.
func newCacheTestHarnessWithStorage(storage *cacheTestStorage) *cacheTestHarness {
	cacheDeterministicEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(
		bytes.Repeat([]byte{0x42}, 32),
		nil,
	))
	var cacheKeyedEncoder model_encoding.KeyedBinaryEncoder = recordingKeyedEncoder{
		KeyedBinaryEncoder: util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(
			bytes.Repeat([]byte{0x43}, 32),
			nil,
		)),
		storage: storage,
	}
	return &cacheTestHarness{
		maximumHoistedDependenciesCount: math.MaxInt,

		storage: storage,
		clock: &cacheTestClock{
			Clock: clock.SystemClock,
			now:   time.Unix(1700000000, 0),
		},
		graphletReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.GraphletView](),
			),
		),
		lookupResultReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheKeyedEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResultView](),
			),
		),
		lookupResultInitialReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView](),
			),
		),
		keysReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]](),
			),
		),
		cacheDeterministicEncoder: cacheDeterministicEncoder,
		cacheKeyedEncoder:         cacheKeyedEncoder,
	}
}

// Keys whose numbers are at least these bases are encoded as other
// message types than google.protobuf.UInt32Value. This permits tests
// to declare keys as being part of tiers of a frontier, which is done
// by key type.
const (
	// google.protobuf.Int64Value.
	cacheTestFrontierKeyBase = 1 << 24
	// google.protobuf.UInt64Value.
	cacheTestDeepFrontierKeyBase = 2 << 24
	// google.protobuf.Int32Value.
	cacheTestTopKeyBase = 3 << 24
	// google.protobuf.DoubleValue.
	cacheTestSourceKeyBase = 4 << 24
	// google.protobuf.BytesValue, containing the key number in big
	// endian byte order.
	cacheTestNeverCachedKeyBase = 5 << 24
)

// cacheTestFrontier is a frontier consisting of a single tier, which
// contains keys starting at cacheTestFrontierKeyBase.
var cacheTestFrontier = util.Must(model_evaluation.NewFrontier([]model_evaluation.FrontierTier{{
	Name:     "test",
	KeyTypes: []string{"google.protobuf.Int64Value"},
}}))

func cacheTestKeyMessage(n uint32) proto.Message {
	switch {
	case n >= cacheTestNeverCachedKeyBase:
		return &wrapperspb.BytesValue{Value: binary.BigEndian.AppendUint32(nil, n)}
	case n >= cacheTestSourceKeyBase:
		return &wrapperspb.DoubleValue{Value: float64(n)}
	case n >= cacheTestTopKeyBase:
		return &wrapperspb.Int32Value{Value: int32(n)}
	case n >= cacheTestDeepFrontierKeyBase:
		return &wrapperspb.UInt64Value{Value: uint64(n)}
	case n >= cacheTestFrontierKeyBase:
		return &wrapperspb.Int64Value{Value: int64(n)}
	default:
		return &wrapperspb.UInt32Value{Value: n}
	}
}

func cacheTestKey(n uint32) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference] {
	return util.Must(
		marshalTestTopLevelAny(
			model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
				cacheTestKeyMessage(n),
			),
		),
	)
}

func cacheTestValue(n uint32) model_core.TopLevelMessage[[]byte, object.LocalReference] {
	return model_core.NewSimpleTopLevelMessage[object.LocalReference](
		marshalTestMessage(&wrapperspb.UInt32Value{Value: n}),
	)
}

func cacheTestKeyReference(n uint32) object.LocalReference {
	return util.Must(model_core.ComputeTopLevelMessageReference(cacheTestKey(n), object.SHA256V1ReferenceFormat))
}

// build performs a single build, using the provided values for keys
// for which overrides are present. It returns the value of the root
// key, and the number of times each key was evaluated.
func (h *cacheTestHarness) build(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int) {
	rootValue, evaluations, err := h.tryBuild(ctx, functions, overrides, root)
	require.NoError(t, err)
	return rootValue, evaluations
}

// tryBuild is identical to build(), except that it returns the error
// with which the build failed.
func (h *cacheTestHarness) tryBuild(
	ctx context.Context,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int, error) {
	computer := &cacheTestComputer{
		functions:   functions,
		root:        root,
		evaluations: map[uint32]int{},
	}
	h.builds++
	probeKey := util.Must(
		marshalTestTopLevelAny(
			model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
				&wrapperspb.StringValue{Value: h.getProbeName()},
			),
		),
	)

	// Builds are restarted if they are superseded, and restarting
	// is enabled. Every attempt uses a new RecursiveComputer.
	var queues model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]
	var probeKeyState *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]
	attempt := 0
	newRecursiveComputer := func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], error) {
		attempt++
		if h.beforeAttempt != nil {
			h.beforeAttempt(attempt)
		}
		queues = h.queues
		if queues == nil {
			queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
		}
		recursiveComputer := model_evaluation.NewRecursiveComputer(
			computer,
			queues,
			object.SHA256V1ReferenceFormat,
			testChunkingParameters,
			h.storage,
			cacheTestTagStore{cacheTestStorage: h.storage, harness: h},
			/* actionTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
			h.graphletReader,
			h.lookupResultReader,
			h.lookupResultInitialReader,
			h.keysReader,
			h.cacheDeterministicEncoder,
			h.cacheKeyedEncoder,
			h.clock,
			cacheTestIndirectionMaximumAge,
			h.maximumHoistedDependenciesCount,
			h.frontier,
			h.neverCached,
			h.impureKeyTypes,
		)
		for key, value := range overrides {
			if err := recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(value)); err != nil {
				return nil, err
			}
		}
		var err error
		probeKeyState, err = recursiveComputer.GetOrCreateKeyState(probeKey)
		return recursiveComputer, err
	}

	run := func(ctx context.Context, recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) error {
		var uploaders sync.WaitGroup
		uploadErrors := make(chan error, h.concurrentUploaders)
		for range h.concurrentUploaders {
			uploaders.Go(func() {
				for {
					shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
					if err != nil || !shouldContinue {
						uploadErrors <- err
						return
					}
				}
			})
		}

		superseded, errSuperseded := model_evaluation.SupersededForTesting(recursiveComputer)
		errEvaluation := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				select {
				case <-ctx.Done():
					return nil
				case <-superseded:
					return errSuperseded
				}
			})
			return recursiveComputer.WaitForEvaluation(ctx, probeKeyState)
		})
		if errors.Is(errEvaluation, errSuperseded) {
			// Upload the keys that were evaluated, and let
			// the evaluation be restarted.
			recursiveComputer.GracefullyStopUploading()
			uploaders.Wait()
			for {
				shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
				if err != nil {
					return err
				}
				if !shouldContinue {
					return errEvaluation
				}
			}
		}
		if errEvaluation == nil && h.inspect != nil {
			h.inspect(recursiveComputer)
		}

		// Upload all results into the cache.
		recursiveComputer.GracefullyStopUploading()
		uploaders.Wait()
		for range h.concurrentUploaders {
			if err := <-uploadErrors; err != nil {
				return err
			}
		}
		if errEvaluation != nil {
			return errEvaluation
		}
		for {
			shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
			if err != nil {
				return err
			}
			if !shouldContinue {
				break
			}
		}
		if h.afterUpload != nil {
			h.afterUpload(recursiveComputer)
		}
		return nil
	}

	_, restarts, err := model_evaluation.EvaluateRestartingIfSupersededForTesting(
		ctx,
		newRecursiveComputer,
		run,
		/* flushTags = */ func(ctx context.Context) error { return nil },
	)
	h.restarts = restarts
	return computer.rootValue, computer.evaluations, err
}

// releaseResultTags applies the writes through UpdateResultTag() that
// were held back, and stops holding back writes.
func (h *cacheTestHarness) releaseResultTags() {
	h.heldResultTagsLock.Lock()
	defer h.heldResultTagsLock.Unlock()
	for _, write := range h.heldResultTags {
		write()
	}
	h.heldResultTags = nil
	h.holdResultTags = false
}

// getProbeName returns the name of the probe key of the next build.
func (h *cacheTestHarness) getProbeName() string {
	if h.probeName != "" {
		return h.probeName
	}
	return fmt.Sprintf("probe-%d", h.builds)
}

func TestRecursiveComputerCache(t *testing.T) {
	ctx := context.Background()

	// Keys for which overrides are provided.
	const keyA, keyB, keyC = 1, 2, 3
	// Key that is requested.
	const keyRoot = 100

	t.Run("StableDependencies", func(t *testing.T) {
		// The root key always depends on the same set of keys.
		// Results for different values of these keys may be
		// stored in the cache simultaneously.
		h := newCacheTestHarness(t)
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, okA := get(keyA)
				b, okB := get(keyB)
				return a + b, okA && okB
			},
		}

		for _, step := range []struct {
			a, b, value uint32
			expectHit   bool
		}{
			{a: 1, b: 2, value: 3, expectHit: false},
			{a: 1, b: 2, value: 3, expectHit: true},
			{a: 5, b: 2, value: 7, expectHit: false},
			{a: 1, b: 2, value: 3, expectHit: true},
			{a: 5, b: 2, value: 7, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: step.a, keyB: step.b}, keyRoot)
			require.Equal(t, step.value, value)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "a=%d b=%d", step.a, step.b)
			} else {
				require.NotZero(t, evaluations[keyRoot], "a=%d b=%d", step.a, step.b)
			}
		}
	})

	t.Run("ManyDependencies", func(t *testing.T) {
		// The root key depends on so many keys that the lists
		// of keys stored in the initial lookup result don't fit
		// inline, causing them to be spilled. Subsequent builds
		// should still be able to obtain cache hits.
		h := newCacheTestHarness(t)
		const firstDependency, dependenciesCount = 1000, 1000
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				sum, ok := uint32(0), true
				for key := uint32(firstDependency); key < firstDependency+dependenciesCount; key++ {
					value, okValue := get(key)
					sum += value
					ok = ok && okValue
				}
				return sum, ok
			},
		}
		overrides := map[uint32]uint32{}
		for key := uint32(firstDependency); key < firstDependency+dependenciesCount; key++ {
			overrides[key] = 1
		}

		for _, expectHit := range []bool{false, true} {
			value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
			require.Equal(t, uint32(dependenciesCount), value)
			if expectHit {
				require.Zero(t, evaluations[keyRoot])
			} else {
				require.NotZero(t, evaluations[keyRoot])
			}
		}
	})

	// Key whose set of dependencies depends on the value of A.
	varyingFunctions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			if !ok {
				return 0, false
			}
			if a == 0 {
				return get(keyB)
			}
			return get(keyC)
		},
	}

	t.Run("VaryingDependencies", func(t *testing.T) {
		// Cache entries need to be merged, so that keys whose
		// dependencies vary between evaluations can still be
		// obtained from the cache.
		h := newCacheTestHarness(t)
		for i, step := range []struct {
			a, b, c, value uint32
			expectHit      bool
		}{
			// Initial evaluation depends on {A, B}.
			{a: 0, b: 5, c: 7, value: 5, expectHit: false},
			// Evaluation depending on {A, C}. This reduces
			// the initial lookup result to {A}, causing
			// the previous evaluation to be unreachable.
			{a: 1, b: 5, c: 7, value: 7, expectHit: false},
			{a: 0, b: 5, c: 7, value: 5, expectHit: false},
			// Both variants are now present in the cache.
			{a: 1, b: 5, c: 7, value: 7, expectHit: true},
			{a: 0, b: 5, c: 7, value: 5, expectHit: true},
			// Changing the value of B only affects the
			// variant that depends on it.
			{a: 0, b: 6, c: 7, value: 6, expectHit: false},
			{a: 1, b: 6, c: 7, value: 7, expectHit: true},
			{a: 0, b: 6, c: 7, value: 6, expectHit: true},
			{a: 0, b: 5, c: 7, value: 5, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: step.a, keyB: step.b, keyC: step.c}, keyRoot)
			require.Equal(t, step.value, value, "step %d", i)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "step %d", i)
			} else {
				require.NotZero(t, evaluations[keyRoot], "step %d", i)
			}
		}
	})

	t.Run("NestedVaryingDependencies", func(t *testing.T) {
		// Variants that only start to differ after multiple
		// lookups. Lookup results returning missing
		// dependencies need to be reduced to the dependencies
		// that are shared by all variants passing through them.
		const keyD = 4
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(keyA)
				if !ok {
					return 0, false
				}
				if a != 0 {
					return 100, true
				}
				b, ok := get(keyB)
				if !ok {
					return 0, false
				}
				if b == 0 {
					return get(keyC)
				}
				return get(keyD)
			},
		}

		h := newCacheTestHarness(t)
		for i, step := range []struct {
			a, b, value uint32
			expectHit   bool
		}{
			// Depends on {A}.
			{a: 1, b: 0, value: 100, expectHit: false},
			// Depends on {A, B, C}.
			{a: 0, b: 0, value: 30, expectHit: false},
			// Depends on {A, B, D}. The lookup result
			// returning {B, C} is reduced to {B}.
			{a: 0, b: 1, value: 40, expectHit: false},
			// The variant depending on {A, B, C} needs
			// to be re-evaluated, as the lookup result
			// returning {C} is not present yet.
			{a: 0, b: 0, value: 30, expectHit: false},
			// All variants are now present.
			{a: 0, b: 1, value: 40, expectHit: true},
			{a: 0, b: 0, value: 30, expectHit: true},
			{a: 1, b: 0, value: 100, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: step.a, keyB: step.b, keyC: 30, keyD: 40}, keyRoot)
			require.Equal(t, step.value, value, "step %d", i)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "step %d", i)
			} else {
				require.NotZero(t, evaluations[keyRoot], "step %d", i)
			}
		}
	})

	t.Run("IndirectionCollapse", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			elapsed        time.Duration
			expectFinalHit bool
		}{
			// Lookup results containing indirection that
			// were created recently are merged.
			{name: "Recent", elapsed: cacheTestIndirectionMaximumAge / 2, expectFinalHit: true},
			// Lookup results containing indirection that
			// were created a long time ago are overwritten,
			// causing other variants to be discarded.
			{name: "Expired", elapsed: cacheTestIndirectionMaximumAge * 2, expectFinalHit: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newCacheTestHarness(t)
				_, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 0, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.Zero(t, evaluations[keyRoot])

				h.clock.now = h.clock.now.Add(tc.elapsed)
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 0, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])

				value, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.Equal(t, uint32(7), value)
				if tc.expectFinalHit {
					require.Zero(t, evaluations[keyRoot])
				} else {
					require.NotZero(t, evaluations[keyRoot])
				}
			})
		}
	})

	t.Run("ValueFallback", func(t *testing.T) {
		// Let the root key depend on a key M and an override
		// Y. M in turn depends on an override X. If M's key
		// reference is lower than the root's, M is stored
		// inside the root's graphlet. This means that the
		// graphlet depends on {X, Y}, while the value depends
		// on {M, Y}.
		const keyX, keyY = 1, 2
		keyM, keyR := uint32(10), uint32(11)
		if bytes.Compare(cacheTestKeyReference(keyM).GetRawReference(), cacheTestKeyReference(keyR).GetRawReference()) > 0 {
			keyM, keyR = keyR, keyM
		}

		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyM: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, ok := get(keyX)
				return x / 10, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				m, okM := get(keyM)
				y, okY := get(keyY)
				return m + y, okM && okY
			},
		}

		h := newCacheTestHarness(t)
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyX: 1, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.NotZero(t, evaluations[keyM])
		require.NotZero(t, evaluations[keyR])

		// Changing X causes the graphlet lookup to fail.
		// However, M yields the same value as before, meaning
		// that the value of the root can be obtained from the
		// cache.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.NotZero(t, evaluations[keyM])
		require.Zero(t, evaluations[keyR])

		// The previous build should have uploaded the graphlet
		// corresponding to the new value of X, so that M no
		// longer needs to be evaluated.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.Zero(t, evaluations[keyM])
		require.Zero(t, evaluations[keyR])

		// Changing Y invalidates both the graphlet and value.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 5}, keyR)
		require.Equal(t, uint32(5), value)
		require.NotZero(t, evaluations[keyR])
	})
}

// cacheLookupTestQueues places keys whose value is being looked up in
// the cache in a separate queue. The probe keys that are used by
// cacheTestHarness have their own queue, as they are never cached.
// Workers for the queue of the remaining keys are only launched if
// requested, so that tests can assert that cache hits are obtained
// without evaluating any keys.
type cacheLookupTestQueues struct {
	probeQueue       *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	cacheLookupQueue *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	evaluationQueue  *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	evaluate         bool
}

func newCacheLookupTestQueues(evaluate bool) *cacheLookupTestQueues {
	return &cacheLookupTestQueues{
		probeQueue:       model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		cacheLookupQueue: model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		evaluationQueue:  model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		evaluate:         evaluate,
	}
}

func (q *cacheLookupTestQueues) PickQueue(keyTypeName string, isCacheLookup bool) *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata] {
	if isCacheLookup {
		return q.cacheLookupQueue
	}
	if keyTypeName == "google.protobuf.StringValue" {
		return q.probeQueue
	}
	return q.evaluationQueue
}

func (q *cacheLookupTestQueues) ProcessAllEvaluatableKeys(group program.Group, computer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	queues := []*model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]{q.probeQueue, q.cacheLookupQueue}
	if q.evaluate {
		queues = append(queues, q.evaluationQueue)
	}
	for _, queue := range queues {
		group.Go(func(ctx context.Context, siblingsGroup, group program.Group) error {
			for computer.ProcessNextEvaluatableKey(ctx, queue) {
			}
			return nil
		})
	}
}

func TestRecursiveComputerCacheLookupQueue(t *testing.T) {
	// Cache lookups should be processed by the cache lookup queue,
	// so that they don't occupy the queue that is used to evaluate
	// keys. Only keys for which the lookup yields a miss should be
	// moved to the evaluation queue.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const keyA, keyB, keyRoot = 1, 2, 100
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a * 2, ok
		},
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			b, ok := get(keyB)
			return b + 1, ok
		},
	}
	h := newCacheTestHarness(t)

	// Populate the cache.
	h.queues = newCacheLookupTestQueues(true)
	value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 5}, keyRoot)
	require.Equal(t, uint32(11), value)
	require.NotZero(t, evaluations[keyB])
	require.NotZero(t, evaluations[keyRoot])

	// Rebuilding should yield cache hits for all keys. As nothing
	// needs to be evaluated, the build must complete without any
	// workers for the evaluation queue.
	h.queues = newCacheLookupTestQueues(false)
	value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 5}, keyRoot)
	require.Equal(t, uint32(11), value)
	require.Zero(t, evaluations[keyB])
	require.Zero(t, evaluations[keyRoot])

	// Changing the value of A causes misses, meaning that keys
	// are moved to the evaluation queue.
	h.queues = newCacheLookupTestQueues(true)
	value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 6}, keyRoot)
	require.Equal(t, uint32(13), value)
	require.NotZero(t, evaluations[keyB])
	require.NotZero(t, evaluations[keyRoot])
}

func TestRecursiveComputerCacheHoistingOrder(t *testing.T) {
	// Key D depends on key X, which returns either zero or a large
	// value, depending on whether overridden key I is zero.
	// Whether D hoists or nests X depends on how the values of D
	// and X compare.
	ctx := context.Background()
	const keyI, keyX, keyD = 1, 1000, 1001
	const large = 4000000000

	// newBuild returns a function that performs a build using a
	// given function for D. The resulting function returns whether
	// X is hoisted by D, meaning that it is part of the evaluations
	// of D at the top level, as opposed to being nested into the
	// graphlet of D. It also returns the number of times each key
	// was evaluated. Successive builds share the same cache.
	newBuild := func(t *testing.T, functionD func(x uint32) uint32) func(valueX uint32) (bool, map[uint32]int) {
		h := newCacheTestHarness(t)
		return func(valueX uint32) (bool, map[uint32]int) {
			valueI := uint32(0)
			if valueX != 0 {
				valueI = 1
			}
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					i, ok := get(keyI)
					return i * large, ok
				},
				keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					x, ok := get(keyX)
					return functionD(x), ok
				},
			}
			isHoisted := false
			h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
				require.NoError(t, err)
				evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
				require.NoError(t, err)
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(keyX).GetRawReference()) {
						isHoisted = true
					}
				}
				evaluations.Discard()
			}
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: valueI}, keyD)
			require.Equal(t, functionD(valueX), value)
			return isHoisted, evaluations
		}
	}
	negate := func(x uint32) uint32 { return large - x }

	t.Run("SmallerValue", func(t *testing.T) {
		// The value of X is zero, which is smaller than the
		// value of D. X should be hoisted.
		isHoisted, evaluations := newBuild(t, negate)(0)
		require.True(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)
	})

	t.Run("LargerValue", func(t *testing.T) {
		// The value of D is zero, which is smaller than the
		// value of X. X should be nested.
		isHoisted, evaluations := newBuild(t, negate)(large)
		require.False(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)
	})

	t.Run("Alternating", func(t *testing.T) {
		// Even though the keys remain the same, X alternates
		// between being hoisted and nested as the values
		// change.
		build := newBuild(t, negate)
		isHoisted, evaluations := build(0)
		require.True(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)

		isHoisted, evaluations = build(large)
		require.False(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 1}, evaluations)

		for i := 0; i < 2; i++ {
			// TODO: D is recomputed, even though it was
			// computed for this value of X before. While X
			// was hoisted, the graphlet of D had the same
			// dependencies as its value, meaning that no
			// separate lookup result for the value was
			// stored. The lookup results for the graphlet
			// were subsequently replaced by ones that
			// depend on I instead of X.
			isHoisted, evaluations = build(0)
			require.True(t, isHoisted)
			require.Equal(t, map[uint32]int{keyD: 1}, evaluations)

			isHoisted, evaluations = build(large)
			require.False(t, isHoisted)
			require.Empty(t, evaluations)
		}
	})
}

func TestRecursiveComputerCacheMaximumHoistedDependenciesCount(t *testing.T) {
	// Key D depends on keys T1 to Tm. Each Tj adds up n keys Fji,
	// each of which returns a large value to which the value of an
	// overridden key is added. As
	// overridden keys are always hoisted, every Tj has n hoisted
	// dependencies, regardless of whether it nests its Fji.
	//
	// Key D always returns zero, while all other keys return
	// non-zero values. This means that D is permitted to nest all
	// of them. The value of each Tj is one byte smaller than that
	// of its predecessor, meaning that they are considered for
	// nesting in order.
	ctx := context.Background()
	rawReference := func(n uint32) []byte {
		return cacheTestKeyReference(n).GetRawReference()
	}
	const keyD = 3000
	const large = 1000000000

	// getHoistedKeys returns which of T1 to Tm are hoisted by D,
	// meaning that they are part of the evaluations of D at the top
	// level, as opposed to being nested into the graphlet of D. It
	// also checks that a subsequent
	// build picks up a change to one of the inputs.
	getHoistedKeys := func(t *testing.T, maximumHoistedDependenciesCount int, m, n uint32) []uint32 {
		keysT := make([]uint32, 0, m)
		for j := uint32(0); j < m; j++ {
			keysT = append(keysT, 1000+j)
		}
		keyF := func(j, i uint32) uint32 { return 2000 + j*n + i }
		keyInput := func(j, i uint32) uint32 { return 1 + j*n + i }

		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				allOK := true
				for _, keyT := range keysT {
					_, ok := get(keyT)
					allOK = allOK && ok
				}
				return 0, allOK
			},
		}
		overrides := map[uint32]uint32{}
		for j, keyT := range keysT {
			functions[keyT] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				total, allOK := uint32(0), true
				for i := uint32(0); i < n; i++ {
					v, ok := get(keyF(uint32(j), i))
					total += v
					allOK = allOK && ok
				}
				return total >> (8 * j), allOK
			}
			for i := uint32(0); i < n; i++ {
				functions[keyF(uint32(j), i)] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(keyInput(uint32(j), i))
					return large + v, ok
				}
				overrides[keyInput(uint32(j), i)] = 1
			}
		}

		h := newCacheTestHarness(t)
		h.maximumHoistedDependenciesCount = maximumHoistedDependenciesCount
		var topLevelKeys [][]byte
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, node := range evaluations.Message {
				topLevelKeys = append(topLevelKeys, node.Summary)
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Contains(t, topLevelKeys, rawReference(keyD))

		// Incrementing the first input changes the values of
		// the Fji and Tj depending on it. Only the keys
		// depending on that input should be recomputed. A third
		// build should not recompute anything.
		h.inspect = nil
		overrides[keyInput(0, 0)]++
		value, evaluations := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Equal(t, map[uint32]int{keyF(0, 0): 1, keysT[0]: 1, keyD: 1}, evaluations)
		value, evaluations = h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Empty(t, evaluations)

		var hoistedKeys []uint32
		for j, keyT := range keysT {
			if slices.ContainsFunc(topLevelKeys, func(k []byte) bool {
				return bytes.Equal(k, rawReference(keyT))
			}) {
				hoistedKeys = append(hoistedKeys, uint32(j)+1)
			}
		}
		return hoistedKeys
	}

	t.Run("Fits", func(t *testing.T) {
		// Nesting T1 causes D to have three hoisted
		// dependencies, which is permitted.
		require.Empty(t, getHoistedKeys(t, 3, 1, 3))
	})

	t.Run("Exceeds", func(t *testing.T) {
		// Nesting T1 would cause D to have four hoisted
		// dependencies. T1 is hoisted instead.
		require.Equal(t, []uint32{1}, getHoistedKeys(t, 3, 1, 4))
	})

	t.Run("NoGrowth", func(t *testing.T) {
		// Nesting T1 replaces it by a single hoisted
		// dependency. As that does not cause the number of
		// hoisted dependencies to grow, this is always
		// permitted.
		require.Empty(t, getHoistedKeys(t, 0, 1, 1))
		require.Equal(t, []uint32{1}, getHoistedKeys(t, 0, 1, 2))
	})

	t.Run("Order", func(t *testing.T) {
		// Each of T1 to T3 has two hoisted dependencies. With a
		// maximum of five, T1 and T2 are nested, causing D to
		// have five hoisted dependencies. Nesting T3 as well
		// would cause it to have six.
		require.Equal(t, []uint32{3}, getHoistedKeys(t, 5, 3, 2))
		require.Equal(t, []uint32{2, 3}, getHoistedKeys(t, 4, 3, 2))
		require.Equal(t, []uint32{1, 2, 3}, getHoistedKeys(t, 3, 3, 2))
		require.Empty(t, getHoistedKeys(t, 6, 3, 2))
	})
}

func TestRecursiveComputerCacheSettledDependencies(t *testing.T) {
	// Nesting a dependency may cause dependencies to be hoisted
	// that have a larger value than the one that was nested. This
	// is only acceptable if those can be nested as well.
	ctx := context.Background()
	const keyI, keyJ = 1, 10
	const keyA, keyB, keyZ, keyY, keyX, keyD = 1000, 1100, 1200, 2000, 2001, 2002

	// getHoistedKeys performs a build of D, and returns which of
	// the provided keys are part of the evaluations of D at the
	// top level, as opposed to being nested into the graphlet of
	// D. These are the keys that are hoisted by D, and the ones
	// that are hoisted by those keys.
	var frontier *model_evaluation.Frontier
	getHoistedKeys := func(t *testing.T, maximumHoistedDependenciesCount int, functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), overrides map[uint32]uint32, keys ...uint32) []uint32 {
		h := newCacheTestHarness(t)
		h.maximumHoistedDependenciesCount = maximumHoistedDependenciesCount
		h.frontier = frontier
		hoistedKeys := []uint32{}
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, key := range keys {
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(key).GetRawReference()) {
						hoistedKeys = append(hoistedKeys, key)
					}
				}
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)

		// A subsequent build should not recompute anything.
		h.inspect = nil
		value, evaluations := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Empty(t, evaluations)
		return hoistedKeys
	}
	constant := func(value uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			allOK := true
			for _, dependency := range dependencies {
				_, ok := get(dependency)
				allOK = allOK && ok
			}
			return value, allOK
		}
	}

	t.Run("OverriddenKey", func(t *testing.T) {
		// D returns zero and depends on X, which returns a
		// larger value. This means that D may nest X. However,
		// X depends on overridden key I, which has a value that
		// is larger still. As overridden keys can never be
		// nested, X cannot be settled and should remain
		// hoisted.
		require.Equal(
			t,
			[]uint32{keyX},
			getHoistedKeys(
				t,
				math.MaxInt,
				map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
					keyD: constant(0, keyX),
					keyX: constant(1000, keyI),
				},
				map[uint32]uint32{keyI: 1000000000},
				keyX,
			),
		)
	})

	t.Run("FrontierKeyNeverNested", func(t *testing.T) {
		// D returns zero and depends on F, which returns a
		// larger value and depends on A. Without a frontier, D
		// nests F, and subsequently A. If F is part of the
		// frontier, D must hoist it. A remains hoisted by F.
		const keyF = cacheTestFrontierKeyBase + 1
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: constant(0, keyF),
			keyF: constant(1000, keyA),
			keyA: constant(1, keyI),
		}
		overrides := map[uint32]uint32{keyI: 0}
		require.Empty(t, getHoistedKeys(t, math.MaxInt, functions, overrides, keyF, keyA))
		frontier = cacheTestFrontier
		defer func() { frontier = nil }()
		require.Equal(t, []uint32{keyF, keyA}, getHoistedKeys(t, math.MaxInt, functions, overrides, keyF, keyA))
	})

	t.Run("FrontierKeyNeverSettledThrough", func(t *testing.T) {
		// D returns zero and depends on X, which depends on F.
		// F returns an even larger value. Without a frontier,
		// X can be settled by replacing F by its settled
		// dependencies, meaning D nests both X and F. If F is
		// part of the frontier, X cannot be settled, so D must
		// hoist X, while X hoists F.
		const keyF = cacheTestFrontierKeyBase + 2
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: constant(0, keyX),
			keyX: constant(1000, keyF),
			keyF: constant(1000000000, keyI),
		}
		overrides := map[uint32]uint32{keyI: 0}
		require.Empty(t, getHoistedKeys(t, math.MaxInt, functions, overrides, keyX, keyF))
		frontier = cacheTestFrontier
		defer func() { frontier = nil }()
		require.Equal(t, []uint32{keyX, keyF}, getHoistedKeys(t, math.MaxInt, functions, overrides, keyX, keyF))
	})

	// D returns zero and depends on X. X depends on Y and Z1 to Z3.
	// Y depends on A1 and A2, while Z1 to Z3 all depend on B. A1,
	// A2 and B each depend on an overridden key of their own that
	// is zero. The values are ordered as follows:
	//
	//     D < A1 < A2 < B < X < Z1 < Z2 < Z3 < Y
	//
	// X considers Y first. Nesting it would cause X to have five
	// hoisted dependencies (Z1 to Z3, A1 and A2), which exceeds
	// the maximum. Nesting Z1 to Z3 subsequently causes X to only
	// have Y and B as hoisted dependencies. This means that X has
	// a hoisted dependency that has a larger value than X itself.
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyD:     constant(0, keyX),
		keyX:     constant(1000, keyY, keyZ+1, keyZ+2, keyZ+3),
		keyY:     constant(1000000000, keyA+1, keyA+2),
		keyZ + 1: constant(100001, keyB),
		keyZ + 2: constant(100002, keyB),
		keyZ + 3: constant(100003, keyB),
		keyA + 1: constant(1, keyJ+1),
		keyA + 2: constant(2, keyJ+2),
		keyB:     constant(3, keyJ+3),
	}
	overrides := map[uint32]uint32{keyJ + 1: 0, keyJ + 2: 0, keyJ + 3: 0}
	keys := []uint32{keyX, keyY, keyZ + 1, keyZ + 2, keyZ + 3, keyA + 1, keyA + 2, keyB}

	t.Run("Settled", func(t *testing.T) {
		// With a maximum of three hoisted dependencies, X can
		// be settled by replacing Y by A1 and A2. D can
		// therefore nest X, causing Y to be nested as well. As
		// A1, A2 and B can be nested as well, D only ends up
		// depending on the overridden keys.
		require.Empty(t, getHoistedKeys(t, 3, functions, overrides, keys...))
	})

	t.Run("TooManyDependencies", func(t *testing.T) {
		// With a maximum of two hoisted dependencies, X cannot
		// be settled, as that would yield three dependencies.
		// D should hoist X. X in its turn hoists Y and B, and
		// Y hoists A1 and A2.
		require.Equal(
			t,
			[]uint32{keyX, keyY, keyA + 1, keyA + 2, keyB},
			getHoistedKeys(t, 2, functions, overrides, keys...),
		)
	})
}

func TestRecursiveComputerConcurrentUploadAndGetEvaluations(t *testing.T) {
	// Uploading keys having variable dependencies and requesting
	// their evaluations both cause graphlets to be computed, which
	// replaces the value states of the keys and their dependencies.
	// Run these concurrently, so that the race detector can catch
	// any unsynchronized access to value states. As the exact
	// interleaving is not deterministic, this test is not
	// guaranteed to catch all races.
	ctx := context.Background()
	h := newCacheTestHarness(t)

	// Keys 1 to 10 are overridden, making them variable
	// dependencies. Keys 100 to 199 form a chain, where each key
	// also depends on one of the overridden keys. This causes
	// dependencies to be nested into graphlets.
	const overriddenKeys, firstChainKey, chainLength = 10, 100, 100
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < chainLength; i++ {
		key := firstChainKey + i
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(key%overriddenKeys + 1)
			if key > firstChainKey {
				previous, okPrevious := get(key - 1)
				v += previous
				ok = ok && okPrevious
			}
			return v, ok
		}
	}
	lastKey := uint32(firstChainKey + chainLength - 1)
	computer := &cacheTestComputer{
		functions:   functions,
		root:        lastKey,
		evaluations: map[uint32]int{},
	}
	queues := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	recursiveComputer := model_evaluation.NewRecursiveComputer(
		computer,
		queues,
		object.SHA256V1ReferenceFormat,
		testChunkingParameters,
		h.storage,
		h.storage,
		/* actionTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		/* maximumHoistedDependenciesCount = */ math.MaxInt,
		/* frontier = */ nil,
		/* neverCached = */ nil,
		/* impureKeyTypes = */ nil,
	)
	for key := uint32(1); key <= overriddenKeys; key++ {
		require.NoError(t, recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(key)))
	}

	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: "probe"},
				),
			),
		),
	)
	require.NoError(t, err)
	require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
		return recursiveComputer.WaitForEvaluation(ctx, probeKeyState)
	}))

	var chainKeyStates []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]
	for i := uint32(0); i < chainLength; i++ {
		ks, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(firstChainKey + i))
		require.NoError(t, err)
		chainKeyStates = append(chainKeyStates, ks)
	}

	// Upload all keys, while concurrently requesting evaluations
	// until uploading completes.
	recursiveComputer.GracefullyStopUploading()
	var wg sync.WaitGroup
	var uploadingDone atomic.Bool
	errs := make(chan error, 9)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer uploadingDone.Store(true)
		for {
			shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
			if err != nil {
				errs <- err
				return
			}
			if !shouldContinue {
				return
			}
		}
	}()
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := i; !uploadingDone.Load(); j = (j + 8) % len(chainKeyStates) {
				evaluations, err := recursiveComputer.GetEvaluations(ctx, chainKeyStates[j:j+1])
				if err != nil {
					errs <- err
					return
				}
				evaluations.Discard()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	// Requesting evaluations after uploading should still work.
	evaluations, err := recursiveComputer.GetEvaluations(ctx, chainKeyStates)
	require.NoError(t, err)
	require.NotEmpty(t, evaluations.Message)
	evaluations.Discard()
}
