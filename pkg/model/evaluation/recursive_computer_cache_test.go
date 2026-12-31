package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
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
	// Timestamps of the claims in tags, and the timestamp with
	// which the last claim was signed.
	claimTimestamps    map[[sha256.Size]byte]time.Time
	nextClaimTimestamp time.Time

	// The number of times ResolveTag() was called.
	resolvedTagsCount int
	// The number of times ReadObject() was called, by reference.
	readObjectsCounts map[object.LocalReference]int
	// The number of times CaptureCreatedObject() was called, by
	// reference.
	capturedObjectsCounts map[object.LocalReference]int

	// If set, called by UpdateTag() before the tag is written.
	onUpdateTag func()

	// If set, called by ClaimTag() before the claim is written.
	onClaimTag func(keyHash [sha256.Size]byte, reference object.LocalReference)
	// If set, claims are signed before onClaimTag is called, as
	// opposed to when they arrive.
	signBeforeOnClaimTag bool
	// If set, called by ResolveTag() before the tag is resolved.
	onResolveTag func(keyHash [sha256.Size]byte) error

	// Number of calls to UpdateTag(), which allows tests to check
	// which results are written to the cache.
	updatedTagsCount int
}

// takeUpdatedTagsCount returns the number of tags updated since the
// previous call, and resets it.
func (s *cacheTestStorage) takeUpdatedTagsCount() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	count := s.updatedTagsCount
	s.updatedTagsCount = 0
	return count
}

func newCacheTestStorage() *cacheTestStorage {
	return &cacheTestStorage{
		objects:               map[object.LocalReference]*object.Contents{},
		readObjectsCounts:     map[object.LocalReference]int{},
		capturedObjectsCounts: map[object.LocalReference]int{},
		tags:                  map[[sha256.Size]byte]object.LocalReference{},
		claimTimestamps:       map[[sha256.Size]byte]time.Time{},
		nextClaimTimestamp:    time.Unix(1000, 0),
	}
}

type cacheTestMetadata struct{}

func (cacheTestMetadata) Discard() {}

func (s *cacheTestStorage) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	s.lock.Lock()
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	s.capturedObjectsCounts[createdObject.Contents.GetLocalReference()]++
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
	s.readObjectsCounts[reference]++
	s.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (s *cacheTestStorage) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (object.LocalReference, error) {
	if s.onResolveTag != nil {
		if err := s.onResolveTag(keyHash); err != nil {
			return object.LocalReference{}, err
		}
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.resolvedTagsCount++
	reference, ok := s.tags[keyHash]
	if !ok {
		return object.LocalReference{}, status.Error(codes.NotFound, "Tag not found")
	}
	return reference, nil
}

func (s *cacheTestStorage) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) error {
	if s.onUpdateTag != nil {
		s.onUpdateTag()
	}
	s.lock.Lock()
	s.tags[keyHash] = reference
	s.updatedTagsCount++
	s.lock.Unlock()
	return nil
}

// ClaimTag keeps the claim that was signed first. Claims are signed in
// the order in which they arrive. If claims were signed at the same
// time, the stored claim stays.
func (s *cacheTestStorage) ClaimTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) (object.LocalReference, error) {
	var timestamp time.Time
	sign := func() {
		if timestamp.IsZero() {
			s.nextClaimTimestamp = s.nextClaimTimestamp.Add(time.Second)
			timestamp = s.nextClaimTimestamp
		}
	}
	s.lock.Lock()
	if s.signBeforeOnClaimTag {
		sign()
	}
	s.lock.Unlock()
	if s.onClaimTag != nil {
		s.onClaimTag(keyHash, reference)
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	sign()
	if kept, ok := s.tags[keyHash]; ok && !timestamp.Before(s.claimTimestamps[keyHash]) {
		return kept, nil
	}
	s.tags[keyHash] = reference
	s.claimTimestamps[keyHash] = timestamp
	return reference, nil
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
	isLookup  func(key uint32) bool
	// Keys whose evaluation function calls TaintValue().
	taintedKeys map[uint32]bool
	// Keys whose evaluation function calls TaintValue() if, and
	// only if, any of its dependencies are missing.
	taintedWhileMissingDependenciesKeys map[uint32]bool
	isImpure                            func(key uint32) bool
	identity                            func(key, value uint32) uint32
	// Keys that are the identifying keys of impure keys.
	identifiesImpure func(key uint32) bool
	// Keys whose evaluation fails once their dependencies are
	// available.
	fails func(key uint32) bool
	// Whether a key is a tree key, and if so, the key from which it
	// is narrowed, if any.
	narrowedFrom    func(key uint32) (parent uint32, isNarrowed, isTree bool)
	isFootprintLeaf func(key uint32) bool

	lock        sync.Mutex
	evaluations map[uint32]int
	rootValue   uint32
}

func (*cacheTestComputer) getValue(e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata], key uint32) (uint32, bool) {
	value := e.GetValue(
		model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newTestKey(
			&wrapperspb.UInt32Value{Value: key},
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

	n := decodeTestKey(key).(*wrapperspb.UInt32Value).Value
	c.lock.Lock()
	c.evaluations[n]++
	c.lock.Unlock()

	v, ok := c.functions[n](func(dependency uint32) (uint32, bool) {
		return c.getValue(e, dependency)
	})
	if !ok {
		if c.taintedWhileMissingDependenciesKeys[n] {
			e.TaintValue()
		}
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	if c.taintedKeys[n] {
		e.TaintValue()
	}
	if c.fails != nil && c.fails(n) {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, status.Errorf(codes.Internal, "Evaluation of key %d failed", n)
	}
	return protoValue(
		&wrapperspb.UInt32Value{Value: v},
	), nil
}

func (*cacheTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	panic("values do not have objects")
}

func (c *cacheTestComputer) GetKeyProperties(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) model_evaluation.KeyProperties {
	n, ok := decodeTestKey(key).(*wrapperspb.UInt32Value)
	isTree := false
	if ok && c.narrowedFrom != nil {
		_, _, isTree = c.narrowedFrom(n.Value)
	}
	return model_evaluation.KeyProperties{
		IsLookup:         ok && c.isLookup != nil && c.isLookup(n.Value),
		IsImpure:         ok && c.isImpure != nil && c.isImpure(n.Value),
		IdentifiesImpure: ok && c.identifiesImpure != nil && c.identifiesImpure(n.Value),
		IsTree:           isTree,
		IsFootprintLeaf:  ok && c.isFootprintLeaf != nil && c.isFootprintLeaf(n.Value),
	}
}

func (c *cacheTestComputer) NarrowedFrom(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], bool) {
	n, ok := decodeTestKey(key).(*wrapperspb.UInt32Value)
	if !ok || c.narrowedFrom == nil {
		return model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{}, false
	}
	parent, isNarrowed, _ := c.narrowedFrom(n.Value)
	if !isNarrowed {
		return model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{}, false
	}
	return cacheTestKey(parent), true
}

// GetIdentity returns that values of impure keys identify themselves,
// unless a function is provided that computes their identity.
func (c *cacheTestComputer) GetIdentity(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], value model_core.TopLevelMessage[[]byte, object.LocalReference], e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_evaluation.IdentityKind, model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	if c.identity == nil {
		return model_evaluation.IdentityIsValue, model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, nil
	}
	var v wrapperspb.UInt32Value
	if err := unmarshalTestMessage(value.Message, &v); err != nil {
		return model_evaluation.IdentityIsUnknown, model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, err
	}
	return model_evaluation.IdentityIsIdentifyingValue, protoValue(&wrapperspb.UInt32Value{
		Value: c.identity(decodeTestKey(key).(*wrapperspb.UInt32Value).Value, v.Value),
	}), nil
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
	impureEvaluationsReader   model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]]
	evaluationReader          model_parser.MessageObjectReader[object.LocalReference, model_evaluation_pb.EvaluationView]
	footprintHitReader        model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResult_FootprintHitView]
	hoistedDependenciesReader model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]]
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder
	cacheKeyedEncoder         model_encoding.KeyedBinaryEncoder
	builds                    int

	// The evaluations returned by the last build.
	evaluations model_core.TopLevelMessage[list_pb.ListView[model_evaluation_pb.EvaluationsView], object.LocalReference]

	// Queues to use for the next build. If unset, build() creates
	// its own.
	queues model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]

	// The keys that should be hoisted during the next build. All
	// other keys are nested.
	hoistedKeys []uint32

	// If set, called to determine whether computing the value of a
	// key is trivial. This is never the case for the key that is used
	// to obtain the value of the root key.
	isLookup func(key uint32) bool

	// If set, called to determine whether a key is impure.
	isImpure func(key uint32) bool

	// If set, called to compute the identity of a value of an
	// impure key. Otherwise, values identify themselves.
	identity func(key, value uint32) uint32

	// If set, called to determine whether a key is the identifying
	// key of an impure key.
	identifiesImpure func(key uint32) bool

	// If set, called to determine whether the evaluation of a key
	// fails once its dependencies are available.
	fails func(key uint32) bool

	// If set, builds performed by build() bind impure keys to the
	// claims that storage keeps.
	verifyListedClaims bool

	// Keys to request during the next build, in addition to the one
	// that is used to obtain the value of the root key.
	requestedKeys []uint32
	// Keys to request during the next build in the same way as a
	// build that uses footprints requests the source keys of a
	// footprint.
	narrowedKeys []uint32

	// The maximum number of keys that may await upload during the
	// next build before evaluation is paused.
	maximumAwaitingUploadKeys uint64

	// The maximum number of keys whose state is kept in memory
	// during the next build, and whether that build evaluates keys
	// newest requests first right away.
	maximumResidentKeys         uint64
	evaluateNewestRequestsFirst bool

	// The limits on footprints of the next build. Footprints are
	// computed if the maximum number of source keys is not zero.
	footprintLimits model_evaluation.FootprintLimits
	// If set, called to determine whether a key is a tree key, and
	// if so, from which key it is narrowed.
	narrowedFrom func(key uint32) (parent uint32, isNarrowed, isTree bool)
	// If set, called to determine whether a key is a footprint leaf.
	isFootprintLeaf func(key uint32) bool

	// The RecursiveComputer of the current build. This allows
	// functions to upload results while evaluation is in progress.
	recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]

	// If set, called by build() after evaluation completes and
	// before results are uploaded.
	inspect func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])

	// Keys whose evaluation function calls TaintValue() during
	// the next build.
	taintedKeys map[uint32]bool
	// Keys whose evaluation function calls TaintValue() during the
	// next build if, and only if, any of its dependencies are
	// missing.
	taintedWhileMissingDependenciesKeys map[uint32]bool
}

const (
	cacheTestIndirectionMaximumAge       = time.Hour
	cacheTestMinimumCachedGraphletHeight = 3
)

func newCacheTestHarness(t *testing.T) *cacheTestHarness {
	return newCacheTestHarnessWithStorage(newCacheTestStorage())
}

// cacheTestResidentKeys is the bound on resident keys with which the
// harnesses of a suite of tests perform builds, so that suites can be
// run with and without a bound.
type cacheTestResidentKeys struct {
	maximumResidentKeys         uint64
	evaluateNewestRequestsFirst bool
}

func (rk cacheTestResidentKeys) newHarness(t *testing.T) *cacheTestHarness {
	return rk.newHarnessWithStorage(newCacheTestStorage())
}

func (rk cacheTestResidentKeys) newHarnessWithStorage(storage *cacheTestStorage) *cacheTestHarness {
	h := newCacheTestHarnessWithStorage(storage)
	h.maximumResidentKeys = rk.maximumResidentKeys
	h.evaluateNewestRequestsFirst = rk.evaluateNewestRequestsFirst
	return h
}

// newCacheTestHarnessWithStorage creates a harness for performing
// builds against existing storage. Harnesses sharing storage behave
// like builders sharing a cluster.
func newCacheTestHarnessWithStorage(storage *cacheTestStorage) *cacheTestHarness {
	cacheDeterministicEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(
		bytes.Repeat([]byte{0x42}, 32),
		nil,
	))
	cacheKeyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(
		bytes.Repeat([]byte{0x43}, 32),
		nil,
	))
	return &cacheTestHarness{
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
		evaluationReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.EvaluationView](),
			),
		),
		impureEvaluationsReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]](),
			),
		),
		footprintHitReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResult_FootprintHitView](),
			),
		),
		hoistedDependenciesReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_HoistedDependenciesView]](),
			),
		),
		cacheDeterministicEncoder: cacheDeterministicEncoder,
		cacheKeyedEncoder:         cacheKeyedEncoder,
	}
}

// poolImpureEvaluations makes the harness read lists of claims through
// a parsed object pool, as builders do, so that it keeps the objects of
// lists that it reads or writes across builds.
func (h *cacheTestHarness) poolImpureEvaluations() {
	h.impureEvaluationsReader = model_parser.LookupParsedObjectReader(
		model_parser.NewParsedObjectPoolIngester[object.LocalReference](
			model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1000, 1<<20),
			h.storage,
		),
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](h.cacheDeterministicEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]](),
		),
	)
}

// failingImpureEvaluationsReader is a reader of lists of claims of
// which every read fails.
type failingImpureEvaluationsReader struct {
	model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]]
}

func (failingImpureEvaluationsReader) ReadObject(ctx context.Context, reference model_core.Decodable[object.LocalReference]) (model_core.Message[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView], object.LocalReference], error) {
	return model_core.Message[list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView], object.LocalReference]{}, status.Error(codes.Unavailable, "Storage is unavailable")
}

// failImpureEvaluationsReads makes every read of a list of claims by
// the harness fail.
func (h *cacheTestHarness) failImpureEvaluationsReads() {
	h.impureEvaluationsReader = failingImpureEvaluationsReader{
		MessageObjectReader: h.impureEvaluationsReader,
	}
}

func cacheTestKey(n uint32) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference] {
	return util.Must(
		marshalTestTopLevelAny(
			model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
				&wrapperspb.UInt32Value{Value: n},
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

// newRecursiveComputer creates a RecursiveComputer for a build, and
// registers the keys of the build. It returns the queues of the
// RecursiveComputer, and the key state of the key that is used to
// obtain the value of the root key.
func (h *cacheTestHarness) newRecursiveComputer(t *testing.T, computer *cacheTestComputer, overrides map[uint32]uint32, verifyListedClaims bool) (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
	queues := h.queues
	if queues == nil {
		queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	}
	var erasedKeyReferences []uint64
	for _, n := range h.hoistedKeys {
		erasedKeyReference, err := model_evaluation.GetErasedKeyReference(cacheTestKey(n), object.SHA256V1ReferenceFormat)
		require.NoError(t, err)
		erasedKeyReferences = append(erasedKeyReferences, uint64(erasedKeyReference))
	}
	hoistedKeys := model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
		model_evaluation_pb.KeyReferenceType_ERASED_KEY: erasedKeyReferences,
	})
	// Derive the tag key reference of graphlets from the
	// contents of the set, so that builds using different
	// sets don't share graphlets. As an empty set marshals
	// to an empty message and objects can't be empty,
	// prepend a byte.
	graphletGranularityTagKeyReference, err := object.NewLocalReferenceFromData(
		object.SHA256V1ReferenceFormat,
		object.OutgoingReferencesList[object.LocalReference]{},
		append([]byte{0}, util.Must(protorecord.Marshal(hoistedKeys.ToBuilder().Build()))...),
	)
	require.NoError(t, err)
	recursiveComputer := model_evaluation.NewRecursiveComputer(
		computer,
		queues,
		object.SHA256V1ReferenceFormat,
		testChunkingParameters,
		h.storage,
		h.storage,
		/* valueGranularityTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
		graphletGranularityTagKeyReference,
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.impureEvaluationsReader,
		h.evaluationReader,
		h.footprintHitReader,
		h.hoistedDependenciesReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		cacheTestMinimumCachedGraphletHeight,
		h.maximumAwaitingUploadKeys,
		h.maximumResidentKeys,
		h.footprintLimits,
		hoistedKeys,
		verifyListedClaims,
	)
	if h.evaluateNewestRequestsFirst {
		recursiveComputer.EvaluateNewestRequestsFirstForTesting()
	}

	for key, value := range overrides {
		require.NoError(t, recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(value)))
	}

	for _, key := range h.requestedKeys {
		_, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
		require.NoError(t, err)
	}
	for _, key := range h.narrowedKeys {
		_, err := recursiveComputer.GetOrCreateNarrowedKeyStateForTesting(cacheTestKey(key))
		require.NoError(t, err)
	}

	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: fmt.Sprintf("probe-%d", h.builds)},
				),
			),
		),
	)
	require.NoError(t, err)

	return recursiveComputer, queues, probeKeyState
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
	value, evaluations, err := h.tryBuild(ctx, t, functions, overrides, root)
	require.NoError(t, err)
	return value, evaluations
}

// tryBuild performs a build in the same way as build(). If evaluation
// of the root key fails, the error is returned, and no results are
// uploaded.
func (h *cacheTestHarness) tryBuild(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int, error) {
	computer := &cacheTestComputer{
		functions:                           functions,
		root:                                root,
		isLookup:                            h.isLookup,
		isImpure:                            h.isImpure,
		identity:                            h.identity,
		identifiesImpure:                    h.identifiesImpure,
		fails:                               h.fails,
		taintedKeys:                         h.taintedKeys,
		taintedWhileMissingDependenciesKeys: h.taintedWhileMissingDependenciesKeys,
		narrowedFrom:                        h.narrowedFrom,
		isFootprintLeaf:                     h.isFootprintLeaf,
		evaluations:                         map[uint32]int{},
	}
	h.builds++
	recursiveComputer, queues, probeKeyState := h.newRecursiveComputer(t, computer, overrides, h.verifyListedClaims)
	h.recursiveComputer = recursiveComputer

	if err := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
		return recursiveComputer.WaitForEvaluation(ctx, probeKeyState)
	}); err != nil {
		return 0, computer.evaluations, err
	}

	if h.inspect != nil {
		h.inspect(recursiveComputer)
	}

	// Upload all results into the cache.
	requestedKeyStates := []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{probeKeyState}
	recursiveComputer.GracefullyStopUploading(requestedKeyStates)
	for {
		shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
		require.NoError(t, err)
		if !shouldContinue {
			break
		}
	}
	evaluations, err := recursiveComputer.GetEvaluations(ctx, requestedKeyStates)
	require.NoError(t, err)
	h.evaluations = model_core.Unpatch(
		h.storage,
		model_core.NewPatchedMessage(
			(&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
				SetElements(btree.BuildAll(evaluations.Message)).
				Build(),
			evaluations.Patcher,
		),
	)
	return computer.rootValue, computer.evaluations, nil
}

// buildRestarting performs a build in the same way as the executor
// does: evaluation and uploading happen concurrently, and the build is
// performed once more if it is superseded. It returns the value of the
// root key, the number of times each key was evaluated, and the number
// of attempts.
func (h *cacheTestHarness) buildRestarting(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int, int, error) {
	computer := &cacheTestComputer{
		functions:                           functions,
		root:                                root,
		isLookup:                            h.isLookup,
		isImpure:                            h.isImpure,
		identity:                            h.identity,
		identifiesImpure:                    h.identifiesImpure,
		fails:                               h.fails,
		taintedKeys:                         h.taintedKeys,
		taintedWhileMissingDependenciesKeys: h.taintedWhileMissingDependenciesKeys,
		narrowedFrom:                        h.narrowedFrom,
		isFootprintLeaf:                     h.isFootprintLeaf,
		evaluations:                         map[uint32]int{},
	}
	h.builds++
	attempts, err := model_evaluation.EvaluateRestartingIfSupersededForTesting(
		ctx,
		func(verifyListedClaims bool) (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
			recursiveComputer, queues, probeKeyState := h.newRecursiveComputer(t, computer, overrides, verifyListedClaims)
			h.recursiveComputer = recursiveComputer
			return recursiveComputer, queues, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{probeKeyState}
		},
	)
	return computer.rootValue, computer.evaluations, attempts, err
}

func TestRecursiveComputerCache(t *testing.T) {
	testRecursiveComputerCache(t, cacheTestResidentKeys{})
}

func testRecursiveComputerCache(t *testing.T, residentKeys cacheTestResidentKeys) {
	ctx := context.Background()

	// Keys for which overrides are provided.
	const keyA, keyB, keyC = 1, 2, 3
	// Key that is requested.
	const keyRoot = 100

	t.Run("StableDependencies", func(t *testing.T) {
		// The root key always depends on the same set of keys.
		// Results for different values of these keys may be
		// stored in the cache simultaneously.
		h := residentKeys.newHarness(t)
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
		h := residentKeys.newHarness(t)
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
		h := residentKeys.newHarness(t)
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

		h := residentKeys.newHarness(t)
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
				h := residentKeys.newHarness(t)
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

		h := residentKeys.newHarness(t)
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
	testRecursiveComputerCacheLookupQueue(t, cacheTestResidentKeys{})
}

func testRecursiveComputerCacheLookupQueue(t *testing.T, residentKeys cacheTestResidentKeys) {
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
	h := residentKeys.newHarness(t)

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

// cacheTestGetTopLevelKeys returns a function that can be assigned to
// cacheTestHarness.inspect, which records which of the provided keys
// are part of the evaluations of the root key at the top level, as
// opposed to being nested into graphlets. These are the keys that are
// hoisted by the root key, and the ones that are hoisted by those.
func cacheTestGetTopLevelKeys(ctx context.Context, t *testing.T, root uint32, keys []uint32, out *[]uint32) func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	return func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		ksRoot, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(root))
		require.NoError(t, err)
		evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksRoot})
		require.NoError(t, err)
		*out = []uint32{}
		for _, key := range keys {
			for _, node := range evaluations.Message {
				if bytes.Equal(node.Summary, cacheTestKeyReference(key).GetRawReference()) {
					*out = append(*out, key)
				}
			}
		}
		evaluations.Discard()
	}
}

func TestRecursiveComputerCacheHoistedKeys(t *testing.T) {
	testRecursiveComputerCacheHoistedKeys(t, cacheTestResidentKeys{})
}

func testRecursiveComputerCacheHoistedKeys(t *testing.T, residentKeys cacheTestResidentKeys) {
	// Key D depends on key X, which returns the value of overridden
	// key I. Whether D hoists or nests X depends on whether X is
	// part of the set of hoisted keys. D also depends on Y and Z,
	// whose graphlets have the same height as the one of X. This
	// ensures that X is not hoisted merely because it is the tallest.
	ctx := context.Background()
	const keyI, keyJ, keyX, keyD, keyY, keyZ = 1, 2, 1000, 1001, 1002, 1003
	getJ := func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(keyJ)
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return get(keyI)
		},
		keyY: getJ,
		keyZ: getJ,
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			x, okX := get(keyX)
			_, okY := get(keyY)
			_, okZ := get(keyZ)
			return x, okX && okY && okZ
		},
	}

	// getTopLevelKeys performs a build and returns which of X and D
	// are stored at the top level.
	getTopLevelKeys := func(t *testing.T, h *cacheTestHarness) []uint32 {
		var topLevelKeys []uint32
		h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyD, []uint32{keyX, keyD}, &topLevelKeys)
		overrides := map[uint32]uint32{keyI: 42, keyJ: 1}
		value, evaluations := h.build(ctx, t, functions, overrides, keyD)
		require.Equal(t, uint32(42), value)
		require.Equal(t, map[uint32]int{keyX: 1, keyY: 1, keyZ: 1, keyD: 2}, evaluations)

		// A subsequent build should not recompute anything,
		// and should yield the same graphlets.
		var cachedTopLevelKeys []uint32
		h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyD, []uint32{keyX, keyD}, &cachedTopLevelKeys)
		value, evaluations = h.build(ctx, t, functions, overrides, keyD)
		require.Equal(t, uint32(42), value)
		require.Empty(t, evaluations)
		require.Equal(t, topLevelKeys, cachedTopLevelKeys)

		// Changing the input should cause both keys to be
		// recomputed.
		h.inspect = nil
		overrides[keyI] = 43
		value, evaluations = h.build(ctx, t, functions, overrides, keyD)
		require.Equal(t, uint32(43), value)
		require.Contains(t, evaluations, uint32(keyX))
		require.Contains(t, evaluations, uint32(keyD))
		return topLevelKeys
	}

	t.Run("Empty", func(t *testing.T) {
		// If the set is empty, all keys are nested, as their
		// graphlets all have the same height.
		h := residentKeys.newHarness(t)
		require.Equal(t, []uint32{keyD}, getTopLevelKeys(t, h))
	})

	t.Run("Hoisted", func(t *testing.T) {
		// Keys that are part of the set are hoisted.
		h := residentKeys.newHarness(t)
		h.hoistedKeys = []uint32{keyX}
		require.Equal(t, []uint32{keyX, keyD}, getTopLevelKeys(t, h))

		h = residentKeys.newHarness(t)
		h.hoistedKeys = []uint32{keyD, keyX}
		require.Equal(t, []uint32{keyX, keyD}, getTopLevelKeys(t, h))
	})

	t.Run("OnlyRootHoisted", func(t *testing.T) {
		// Hoisting a key does not affect whether its own
		// dependencies are nested.
		h := residentKeys.newHarness(t)
		h.hoistedKeys = []uint32{keyD}
		require.Equal(t, []uint32{keyD}, getTopLevelKeys(t, h))
	})

	t.Run("SetChanges", func(t *testing.T) {
		// Graphlets are only shared between builds that use the
		// same set, so that their shape only depends on the
		// inputs used to look them up. Builds using a different
		// set should still be able to reuse existing values,
		// laying out graphlets according to their own set.
		h := residentKeys.newHarness(t)
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				i, ok := get(keyI)
				return i / 10, ok
			},
			keyY: getJ,
			keyZ: getJ,
			keyD: functions[keyD],
		}
		for i, tc := range []struct {
			input         uint32
			hoistedKeys   []uint32
			topLevelKeys  []uint32
			evaluatedKeys []uint32
		}{
			{input: 40, topLevelKeys: []uint32{keyD}, evaluatedKeys: []uint32{keyX, keyY, keyZ, keyD}},
			{input: 40, hoistedKeys: []uint32{keyX}, topLevelKeys: []uint32{keyX, keyD}},

			// Graphlets created using the same set should
			// be reused if X is evaluated once more, but
			// yields the same value.
			{input: 41, hoistedKeys: []uint32{keyX}, topLevelKeys: []uint32{keyX, keyD}, evaluatedKeys: []uint32{keyX}},
			{input: 42, hoistedKeys: []uint32{keyX}, topLevelKeys: []uint32{keyX, keyD}, evaluatedKeys: []uint32{keyX}},

			// The same should happen if a key is removed
			// from the set.
			{input: 42, topLevelKeys: []uint32{keyD}},
			{input: 50, topLevelKeys: []uint32{keyD}, evaluatedKeys: []uint32{keyX, keyD}},
			{input: 50, hoistedKeys: []uint32{keyX}, topLevelKeys: []uint32{keyX, keyD}},
		} {
			h.hoistedKeys = tc.hoistedKeys
			var topLevelKeys []uint32
			h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyD, []uint32{keyX, keyD}, &topLevelKeys)
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: tc.input, keyJ: 1}, keyD)
			require.Equal(t, tc.input/10, value, "Build %d", i)
			require.ElementsMatch(t, tc.evaluatedKeys, slices.Collect(maps.Keys(evaluations)), "Build %d", i)
			require.Equal(t, tc.topLevelKeys, topLevelKeys, "Build %d", i)
		}
	})

	t.Run("Requested", func(t *testing.T) {
		// Keys that are requested should use the same layout as
		// when they are a dependency of another key, so that
		// their graphlets can be shared between both roles.
		h := residentKeys.newHarness(t)
		h.hoistedKeys = []uint32{keyX}
		require.Equal(t, []uint32{keyX, keyD}, getTopLevelKeys(t, h))
		h = residentKeys.newHarness(t)
		h.hoistedKeys = []uint32{keyX}
		h.requestedKeys = []uint32{keyD}
		require.Equal(t, []uint32{keyX, keyD}, getTopLevelKeys(t, h))
	})

	t.Run("Height", func(t *testing.T) {
		// Key P nests X and Y, causing its graphlet to be taller
		// than the one of Z. Key R should therefore hoist P, so
		// that its own graphlet does not become any taller. This
		// should also happen if the height of the graphlet of P
		// is obtained from the cache.
		const keyK, keyP, keyR = 3, 1004, 1005
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyX: functions[keyX],
			keyY: getJ,
			keyZ: getJ,
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, okX := get(keyX)
				y, okY := get(keyY)
				return x + y, okX && okY
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, okK := get(keyK)
				p, okP := get(keyP)
				z, okZ := get(keyZ)
				return k + p + z, okK && okP && okZ
			},
		}
		h := residentKeys.newHarness(t)
		for i, evaluatedKeys := range [][]uint32{
			{keyX, keyY, keyZ, keyP, keyR},
			{keyR},
		} {
			var topLevelKeys []uint32
			h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyR, []uint32{keyX, keyY, keyZ, keyP, keyR}, &topLevelKeys)
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 20, keyK: uint32(i)}, keyR)
			require.Equal(t, uint32(50+i), value)
			require.ElementsMatch(t, evaluatedKeys, slices.Collect(maps.Keys(evaluations)))
			require.Equal(t, []uint32{keyP, keyR}, topLevelKeys)
		}
	})

	t.Run("HeightChanges", func(t *testing.T) {
		// Key P always yields the same value, but only depends
		// on X and Y if K is zero. Nesting those makes its
		// graphlet taller than the ones of Q and W, causing R
		// to hoist P. Once P no longer depends on X and Y, R
		// should nest P, even though the graphlet of R that
		// hoists P could still be looked up using the values
		// of its hoisted dependencies. Otherwise the layout of
		// R would depend on the contents of the cache.
		const keyK, keyP, keyQ, keyW, keyR = 3, 1004, 1005, 1006, 1007
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyX: functions[keyX],
			keyY: getJ,
			keyQ: getJ,
			keyW: getJ,
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, okK := get(keyK)
				if !okK || k != 0 {
					return 7, okK
				}
				_, okX := get(keyX)
				_, okY := get(keyY)
				return 7, okX && okY
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				p, okP := get(keyP)
				q, okQ := get(keyQ)
				w, okW := get(keyW)
				return p + q + w, okP && okQ && okW
			},
		}
		getTopLevelKeys := func(h *cacheTestHarness, k uint32, expectedEvaluatedKeys []uint32) []uint32 {
			var topLevelKeys []uint32
			h.inspect = cacheTestGetTopLevelKeys(ctx, t, keyR, []uint32{keyP, keyR}, &topLevelKeys)
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 20, keyK: k}, keyR)
			require.Equal(t, uint32(47), value)
			require.ElementsMatch(t, expectedEvaluatedKeys, slices.Collect(maps.Keys(evaluations)))
			return topLevelKeys
		}

		h := residentKeys.newHarness(t)
		require.Equal(t, []uint32{keyP, keyR}, getTopLevelKeys(h, 0, []uint32{keyX, keyY, keyQ, keyW, keyP, keyR}))
		require.Equal(t, []uint32{keyR}, getTopLevelKeys(h, 1, []uint32{keyP}))
		// As the second build could not reuse the graphlet of P,
		// it created another one. P having fewer dependencies
		// caused the initial lookup result to be reduced, meaning
		// that the entries created by the first build can no
		// longer be found. P needs to be evaluated once more.
		require.Equal(t, []uint32{keyP, keyR}, getTopLevelKeys(h, 0, []uint32{keyP}))
		// From then on, entries for both should be usable.
		require.Equal(t, []uint32{keyR}, getTopLevelKeys(h, 1, nil))
		require.Equal(t, []uint32{keyP, keyR}, getTopLevelKeys(h, 0, nil))

		// The layouts should be identical to the ones obtained
		// when starting with an empty cache.
		require.Equal(t, []uint32{keyR}, getTopLevelKeys(residentKeys.newHarness(t), 1, []uint32{keyP, keyQ, keyW, keyR}))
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
		/* valueGranularityTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
		/* graphletGranularityTagKeyReference = */ object.MustNewSHA256V1LocalReference("6a3a2b8f9d0c4e5f1b2a3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7081", 100, 0, 0, 0),
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.impureEvaluationsReader,
		h.evaluationReader,
		h.footprintHitReader,
		h.hoistedDependenciesReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		cacheTestMinimumCachedGraphletHeight,
		/* maximumAwaitingUploadKeys = */ 0,
		/* maximumResidentKeys = */ 0,
		model_evaluation.FootprintLimits{},
		/* hoistedKeys = */ model_evaluation.NewHoistedKeys(nil),
		h.verifyListedClaims,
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
	recursiveComputer.GracefullyStopUploading(chainKeyStates)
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

func TestRecursiveComputerCacheEntries(t *testing.T) {
	testRecursiveComputerCacheEntries(t, cacheTestResidentKeys{})
}

func testRecursiveComputerCacheEntries(t *testing.T, residentKeys cacheTestResidentKeys) {
	ctx := context.Background()
	const keyI, keyJ, keyX, keyY, keyZ, keyD = 1, 2, 1000, 1001, 1002, 1003

	// Key D depends on X, Y and Z. As the graphlets of these keys
	// have the same height, D nests all of them. The only keys at the
	// top level are D, and the key that is used to obtain its value.
	getI := func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(keyI)
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyX: getI,
		keyY: getI,
		keyZ: getI,
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			x, okX := get(keyX)
			y, okY := get(keyY)
			z, okZ := get(keyZ)
			j, okJ := get(keyJ)
			return x + y + z + j, okX && okY && okZ && okJ
		},
	}

	// Entries consist of two tags: one for the initial lookup, and one
	// for the hit. The key that is used to obtain the value of D is
	// different for every build. It always has entries for both its
	// value and graphlet.
	const tagsPerEntry, probeTags = 2, 4

	allLookups := func(key uint32) bool { return true }

	for name, testCase := range map[string]struct {
		isLookup    func(key uint32) bool
		hoistedKeys []uint32
		tagsCount   int
		// Keys that are evaluated if only the value of J changes,
		// requiring D to be evaluated once more.
		evaluatedKeys []uint32
	}{
		// All values should have an entry, but only D should have
		// one for its graphlet.
		"Values": {
			tagsCount:     probeTags + 5*tagsPerEntry,
			evaluatedKeys: []uint32{keyD},
		},
		// Only D should have an entry, as it is at the top level.
		"Lookups": {
			isLookup:      allLookups,
			tagsCount:     probeTags + tagsPerEntry,
			evaluatedKeys: []uint32{keyX, keyY, keyZ, keyD},
		},
		// Whether a key is a lookup may differ between keys of the
		// same type. Only D and X should have an entry.
		"SomeLookups": {
			isLookup:      func(key uint32) bool { return key != keyX },
			tagsCount:     probeTags + 2*tagsPerEntry,
			evaluatedKeys: []uint32{keyY, keyZ, keyD},
		},
		// Hoisting X causes it to be at the top level as well.
		"HoistedLookup": {
			isLookup:      allLookups,
			hoistedKeys:   []uint32{keyX},
			tagsCount:     probeTags + 2*tagsPerEntry,
			evaluatedKeys: []uint32{keyY, keyZ, keyD},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := residentKeys.newHarness(t)
			h.isLookup = testCase.isLookup
			h.hoistedKeys = testCase.hoistedKeys
			value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 1}, keyD)
			require.Equal(t, uint32(31), value)
			require.Len(t, h.storage.tags, testCase.tagsCount)

			// Performing the same build once more should
			// not cause any keys to be evaluated.
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 1}, keyD)
			require.Equal(t, uint32(31), value)
			require.Empty(t, evaluations)
			require.Len(t, h.storage.tags, testCase.tagsCount+probeTags)

			value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 2}, keyD)
			require.Equal(t, uint32(32), value)
			require.ElementsMatch(t, testCase.evaluatedKeys, slices.Collect(maps.Keys(evaluations)))
		})
	}

	t.Run("TallGraphlets", func(t *testing.T) {
		// Keys X and Y are both at the root of a binary tree of
		// keys, giving their graphlets exactly the minimum height.
		// Even though they are nested by D and are cheap to
		// compute themselves, they should have entries. The
		// graphlets of the keys below them are not tall enough,
		// and should not have any.
		const height = cacheTestMinimumCachedGraphletHeight
		h := residentKeys.newHarness(t)
		h.isLookup = allLookups
		functions := maps.Clone(functions)
		nextKey := uint32(2000)
		var addTree func(key uint32, height int)
		addTree = func(key uint32, height int) {
			if height == 0 {
				functions[key] = getI
				return
			}
			left, right := nextKey, nextKey+1
			nextKey += 2
			addTree(left, height-1)
			addTree(right, height-1)
			functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				valueLeft, okLeft := get(left)
				valueRight, okRight := get(right)
				return valueLeft + valueRight, okLeft && okRight
			}
		}
		addTree(keyX, height)
		addTree(keyY, height)
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 1, keyJ: 1}, keyD)
		require.Equal(t, uint32(2<<height+2), value)
		require.Len(t, h.storage.tags, probeTags+3*tagsPerEntry)

		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 1, keyJ: 2}, keyD)
		require.Equal(t, uint32(2<<height+3), value)
		require.ElementsMatch(t, []uint32{keyZ, keyD}, slices.Collect(maps.Keys(evaluations)))
	})

	// If the cache contains graphlets of D that can't be reused,
	// graphlets of its dependencies should be written, even though
	// these don't have the minimum height. This allows subsequent
	// builds in which only J changes to reuse them.
	for name, testCase := range map[string]struct {
		isLookup      func(key uint32) bool
		tagsPerKey    int
		evaluatedKeys []uint32
	}{
		"FeedbackLookups": {
			isLookup:      allLookups,
			evaluatedKeys: []uint32{keyX, keyY, keyZ, keyD},
		},
		"FeedbackValues": {
			tagsPerKey:    tagsPerEntry,
			evaluatedKeys: []uint32{keyD},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := residentKeys.newHarness(t)
			h.isLookup = testCase.isLookup
			functions := maps.Clone(functions)
			getD := functions[keyD]
			isAwaitingUpload := func(key uint32) bool {
				ks, err := h.recursiveComputer.GetOrCreateKeyState(cacheTestKey(key))
				require.NoError(t, err)
				return h.recursiveComputer.IsAwaitingUploadForTesting(ks)
			}
			checkUploads := false
			functions[keyD] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				value, ok := getD(get)
				if ok && checkUploads {
					// X, Y and Z have been evaluated.
					// As they are lookups or their
					// values were obtained from the
					// cache, and their graphlets are
					// not tall enough, their uploads
					// write nothing. They are not
					// awaiting upload.
					for _, key := range []uint32{keyX, keyY, keyZ} {
						require.False(t, isAwaitingUpload(key))
					}
				}
				return value, ok
			}

			// A clean build should only write a graphlet of D.
			value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 1}, keyD)
			require.Equal(t, uint32(31), value)
			valueTags := 4 * testCase.tagsPerKey
			tagsCount := probeTags + tagsPerEntry + valueTags
			require.Len(t, h.storage.tags, tagsCount)

			// The graphlet of D can't be reused. Graphlets of
			// X, Y and Z should be written, which causes them
			// to await upload once D is evaluated. The initial
			// lookup results of D remain the same, meaning that
			// only tags for hits are added.
			checkUploads = true
			h.inspect = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				for _, key := range []uint32{keyX, keyY, keyZ} {
					require.True(t, isAwaitingUpload(key))
				}
			}
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 2}, keyD)
			checkUploads = false
			h.inspect = nil
			require.Equal(t, uint32(32), value)
			require.ElementsMatch(t, testCase.evaluatedKeys, slices.Collect(maps.Keys(evaluations)))
			hitTagsOfD := 1 + testCase.tagsPerKey/tagsPerEntry
			tagsCount += probeTags + 3*tagsPerEntry + hitTagsOfD
			require.Len(t, h.storage.tags, tagsCount)

			// X, Y and Z can now be reused, even if they are
			// trivial to compute.
			value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 3}, keyD)
			require.Equal(t, uint32(33), value)
			require.ElementsMatch(t, []uint32{keyD}, slices.Collect(maps.Keys(evaluations)))
			tagsCount += probeTags + hitTagsOfD
			require.Len(t, h.storage.tags, tagsCount)
		})
	}

	t.Run("FeedbackWhileUploading", func(t *testing.T) {
		// It may be discovered that the graphlet of a key is
		// needed while its value is being uploaded. The key should
		// be processed once more after that completes.
		h := residentKeys.newHarness(t)
		functions := maps.Clone(functions)
		getD := functions[keyD]
		var startUpload func()
		functions[keyD] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			value, ok := getD(get)
			if ok && startUpload != nil {
				startUpload()
			}
			return value, ok
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyI: 10, keyJ: 1}, keyD)
		require.Equal(t, uint32(31), value)
		tagsCount := probeTags + 5*tagsPerEntry
		require.Len(t, h.storage.tags, tagsCount)

		// Change the values of X, Y and Z, so that they need to be
		// uploaded. Start uploading one of them while evaluating
		// D, and only let it complete after evaluation of D has
		// finished.
		uploadBlocked := make(chan struct{})
		unblockUpload := make(chan struct{})
		uploadCompleted := make(chan error, 1)
		startUpload = func() {
			var once sync.Once
			h.storage.onUpdateTag = func() {
				once.Do(func() {
					close(uploadBlocked)
					<-unblockUpload
				})
			}
			go func() {
				_, err := h.recursiveComputer.ProcessNextUploadableKey(ctx)
				uploadCompleted <- err
			}()
			<-uploadBlocked
		}
		h.inspect = func(*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			close(unblockUpload)
			require.NoError(t, <-uploadCompleted)
		}
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: 11, keyJ: 2}, keyD)
		require.Equal(t, uint32(35), value)
		require.ElementsMatch(t, []uint32{keyX, keyY, keyZ, keyD}, slices.Collect(maps.Keys(evaluations)))

		// Only tags for hits should be added for entries that
		// already existed. Graphlets of X, Y and Z are new.
		tagsCount += probeTags + 5 + 3*tagsPerEntry
		require.Len(t, h.storage.tags, tagsCount)
	})
}

func TestRecursiveComputerCacheTaintedValues(t *testing.T) {
	// Evaluation functions may declare that their value must not
	// be written to the cache. Neither the value nor the values of
	// keys that depend on it should then be obtained from the
	// cache by subsequent builds. Other keys should be unaffected.
	ctx := context.Background()

	// O is overridden. S is a source, A depends on S and O, B only
	// depends on O. The root depends on A and B.
	const keyO, keyS, keyA, keyB, keyRoot = 1, 2, 3, 4, 100
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return 10, true
		},
		keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			s, okS := get(keyS)
			o, okO := get(keyO)
			return s + o, okS && okO
		},
		keyB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			o, okO := get(keyO)
			return 2 * o, okO
		},
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, okA := get(keyA)
			b, okB := get(keyB)
			return a + b, okA && okB
		},
	}
	overrides := map[uint32]uint32{keyO: 1}

	t.Run("Untainted", func(t *testing.T) {
		h := newCacheTestHarness(t)
		value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.NotZero(t, evaluations[keyS])
		value, evaluations = h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.Empty(t, evaluations)
	})

	t.Run("SourceTainted", func(t *testing.T) {
		h := newCacheTestHarness(t)
		h.taintedKeys = map[uint32]bool{keyS: true}
		for i := 0; i < 2; i++ {
			h.storage.takeUpdatedTagsCount()
			value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
			require.Equal(t, uint32(13), value)
			// The tainted key and the keys depending on it
			// are evaluated by every build. B is only
			// evaluated by the first build.
			require.NotZero(t, evaluations[keyS], "build %d", i)
			require.NotZero(t, evaluations[keyA], "build %d", i)
			require.NotZero(t, evaluations[keyRoot], "build %d", i)
			if i == 0 {
				require.NotZero(t, evaluations[keyB])
			} else {
				require.Zero(t, evaluations[keyB])
				// Nothing is written by the second build,
				// as B was already stored, and all other
				// keys are tainted.
				require.Zero(t, h.storage.takeUpdatedTagsCount())
			}
		}

		// Once the source no longer taints its value, the
		// value is stored once more.
		h.taintedKeys = nil
		value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.NotZero(t, evaluations[keyS])
		value, evaluations = h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.Empty(t, evaluations)
	})

	t.Run("TaintedWhileMissingDependencies", func(t *testing.T) {
		// TaintValue() only applies to the attempt to compute
		// the value in which it is called. A key that taints
		// its value while its dependencies are missing, but not
		// once they are available, should be written to the
		// cache.
		h := newCacheTestHarness(t)
		h.taintedWhileMissingDependenciesKeys = map[uint32]bool{keyA: true}
		value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.Greater(t, evaluations[keyA], 1)
		value, evaluations = h.build(ctx, t, functions, overrides, keyRoot)
		require.Equal(t, uint32(13), value)
		require.Empty(t, evaluations)
	})

	t.Run("TaintedAfterBeingCached", func(t *testing.T) {
		// Entries written by earlier builds may not be used if
		// a dependency is tainted, even if the dependency's
		// value is the same. S now reads P without its value
		// depending on it, so that changing P causes S to be
		// evaluated again and yield the same value.
		const keyP = 5
		functions := maps.Clone(functions)
		functions[keyS] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, okP := get(keyP)
			return 10, okP
		}
		h := newCacheTestHarness(t)
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyO: 1, keyP: 1}, keyRoot)
		require.Equal(t, uint32(13), value)

		// The first build wrote entries for A and the root,
		// which match the value of S. As S is now tainted, they
		// may not be used.
		h.taintedKeys = map[uint32]bool{keyS: true}
		h.storage.takeUpdatedTagsCount()
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyO: 1, keyP: 2}, keyRoot)
		require.Equal(t, uint32(13), value)
		require.NotZero(t, evaluations[keyS])
		require.NotZero(t, evaluations[keyA])
		require.NotZero(t, evaluations[keyRoot])
		require.Zero(t, evaluations[keyB])

		// Tainted keys hoist all of their dependencies, meaning
		// that B ends up at the top level of the results. Its
		// graphlet is therefore written, as B is not tainted:
		// one tag for its initial lookup result, and one for
		// the hit.
		require.Equal(t, 2, h.storage.takeUpdatedTagsCount())
	})

	t.Run("Evaluations", func(t *testing.T) {
		// Even though tainted keys are not written to the
		// cache, clients should still be able to obtain their
		// evaluations, including those of their dependencies.
		h := newCacheTestHarness(t)
		h.taintedKeys = map[uint32]bool{keyS: true}
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			rootKeyState, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyRoot))
			require.NoError(t, err)

			// All dependencies of tainted keys are hoisted,
			// so that the root, A, B, S and O are all
			// returned at the top level.
			evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{rootKeyState})
			require.NoError(t, err)
			require.Len(t, evaluations.Message, 5)
			evaluations.Discard()
		}
		h.build(ctx, t, functions, overrides, keyRoot)
	})
}
