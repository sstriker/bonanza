package evaluation_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"iter"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/program"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type (
	executorTestReference = buffered.Reference
	executorTestMetadata  = *model_core.LeakCheckingReferenceMetadata[buffered.ReferenceMetadata]
	executorTestAction    = model_executewithstorage.NamespacedAction
	executorTestResult    = *model_core.Decodable[object.LocalReference]
)

// executorTestStorage is the storage shared by the builders of an
// executorTestCluster. Objects are stored in cacheTestStorage.
type executorTestStorage struct {
	*cacheTestStorage

	tagsLock   sync.Mutex
	signedTags map[tag.Key]tag.SignedValue
}

func (s *executorTestStorage) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	contents, ok := s.objects[reference.LocalReference]
	if !ok {
		return nil, status.Error(codes.NotFound, "Object not found")
	}
	return contents, nil
}

func (s *executorTestStorage) UploadObject(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases []any, wantContentsIfIncomplete bool) (object.UploadObjectResult[any], error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if contents != nil {
		s.objects[reference.LocalReference] = contents
	} else if _, ok := s.objects[reference.LocalReference]; !ok {
		return object.UploadObjectMissing[any]{}, nil
	}
	return object.UploadObjectComplete[any]{}, nil
}

func (s *executorTestStorage) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	s.tagsLock.Lock()
	defer s.tagsLock.Unlock()
	value, ok := s.signedTags[key]
	if !ok {
		return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
	}
	return value, true, nil
}

// evictSignedTags removes all tags, as if their leases expired.
func (s *executorTestStorage) evictSignedTags() {
	s.tagsLock.Lock()
	defer s.tagsLock.Unlock()
	clear(s.signedTags)
}

// executorTestClock is a clock whose time can be adjusted. Timers that
// would cause tasks to be abandoned or sessions to be dropped never fire.
type executorTestClock struct {
	clock.Clock
	offset atomic.Int64
}

const executorTestSessionIdleTimeout = 42 * time.Minute

func (c *executorTestClock) Now() time.Time {
	return time.Unix(1700000000, 0).Add(time.Duration(c.offset.Load()))
}

func (c *executorTestClock) NewTimer(d time.Duration) (clock.Timer, <-chan time.Time) {
	if d == model_evaluation.FanOutProbeTimeForTesting || d == executorTestSessionIdleTimeout {
		return time.NewTimer(time.Hour), nil
	}
	return c.Clock.NewTimer(d)
}

// executorTestBuilder is a builder of an executorTestCluster.
type executorTestBuilder struct {
	remoteworker.Executor[*executorTestAction, executorTestResult, executorTestResult]

	storage   *executorTestStorage
	clock     *executorTestClock
	functions fanOutTestFunctions

	// The number of times a Computer was created. This happens every
	// time keys are evaluated without reusing the ones that are in
	// memory.
	computersCount atomic.Int32
	// The number of values of keys of functions that are not pure for
	// which this builder requested storage to keep them.
	impureResultsCount atomic.Int32

	// Held while executing an action, as builders only execute a single
	// one at a time.
	executing sync.Mutex

	// The number of times keys were evaluated, not counting attempts
	// that did not complete due to missing dependencies.
	lock        sync.Mutex
	evaluations map[uint32]int
}

func (b *executorTestBuilder) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease any) (tag.SignedValue, bool, error) {
	s := b.storage
	s.tagsLock.Lock()
	defer s.tagsLock.Unlock()
	if existing, ok := s.signedTags[key]; !ok || tag.CompareValues(&value, &existing) > 0 {
		s.signedTags[key] = value
	}
	if value.Value.Epoch != nil {
		b.impureResultsCount.Add(1)
	}
	return s.signedTags[key], true, nil
}

func (b *executorTestBuilder) NewComputer(
	namespace object.Namespace,
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[executorTestReference],
	objectExporter model_core.ObjectExporter[executorTestReference, object.LocalReference],
	chunkingParameters chunking.Parameters,
) model_evaluation.Computer[executorTestReference, executorTestMetadata] {
	b.computersCount.Add(1)
	return b
}

func (b *executorTestBuilder) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, executorTestReference], e model_evaluation.Environment[executorTestReference, executorTestMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], executorTestMetadata], error) {
	var n uint32
	switch keyMessage := decodeTestKey(key).(type) {
	case *wrapperspb.UInt32Value:
		n = keyMessage.Value
	case *wrapperspb.UInt64Value:
		n = uint32(keyMessage.Value)
	case *wrapperspb.Int32Value:
		n = uint32(keyMessage.Value)
	}
	v, ok := b.functions[n](func(dependency uint32) (uint32, bool) {
		value := e.GetValue(
			model_core.NewSimplePatchedMessage[executorTestMetadata](newTestKey(cacheTestKeyMessage(dependency))),
			uint32ValueUnmarshaler,
		)
		if !value.IsSet() {
			return 0, false
		}
		return value.Message.(wellknown.UInt32ValueView).GetValue(), true
	})
	if !ok {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], executorTestMetadata]{}, model_evaluation.ErrMissingDependency
	}
	b.lock.Lock()
	b.evaluations[n]++
	b.lock.Unlock()
	return model_core.NewSimplePatchedMessage[executorTestMetadata](
		protorecord.BuildPayload[protorecord.Message](toTestBuilder(&wrapperspb.UInt32Value{Value: v})),
	), nil
}

func (*executorTestBuilder) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, executorTestReference]) (any, error) {
	panic("values do not have objects")
}

func (*executorTestBuilder) CompareOutcomes(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, executorTestReference], own, kept model_core.TopLevelMessage[[]byte, executorTestReference], e model_evaluation.Environment[executorTestReference, executorTestMetadata]) (model_evaluation.OutcomeComparison, error) {
	return model_evaluation.OutcomeDifferent, nil
}

func (*executorTestBuilder) IsPotentialFanOutCutPoint(keyTypeName string) bool {
	return keyTypeName == "google.protobuf.Int32Value"
}

func (b *executorTestBuilder) getEvaluationsCount() int {
	b.lock.Lock()
	defer b.lock.Unlock()
	count := 0
	for _, n := range b.evaluations {
		count += n
	}
	return count
}

func (b *executorTestBuilder) getCutPointEvaluationsCount() int {
	b.lock.Lock()
	defer b.lock.Unlock()
	count := 0
	for key, n := range b.evaluations {
		if key >= cacheTestCutPointKeyBase {
			count += n
		}
	}
	return count
}

// execute an action, discarding its events.
func (b *executorTestBuilder) execute(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
	b.executing.Lock()
	defer b.executing.Unlock()

	events := make(chan executorTestResult)
	defer close(events)
	go func() {
		for range events {
		}
	}()
	result, _, resultCode, err := b.Execute(ctx, action, time.Hour, events)
	return result, resultCode, err
}

// executorTestQueues performs cache lookups separately from other work,
// in the same way as bonanza_builder.
type executorTestQueues struct {
	model_evaluation.RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]
	cacheLookups model_evaluation.RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata]
}

type executorTestQueuesFactory struct{}

func (executorTestQueuesFactory) NewQueues() model_evaluation.RecursiveComputerEvaluationQueues[buffered.Reference, buffered.ReferenceMetadata] {
	factory := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[buffered.Reference, buffered.ReferenceMetadata](1)
	return &executorTestQueues{
		RecursiveComputerEvaluationQueues: factory.NewQueues(),
		cacheLookups:                      factory.NewQueues(),
	}
}

func (q *executorTestQueues) PickQueue(keyTypeName string, isCacheLookup bool) *model_evaluation.RecursiveComputerEvaluationQueue[buffered.Reference, buffered.ReferenceMetadata] {
	if isCacheLookup {
		return q.cacheLookups.PickQueue(keyTypeName, isCacheLookup)
	}
	return q.RecursiveComputerEvaluationQueues.PickQueue(keyTypeName, isCacheLookup)
}

func (q *executorTestQueues) ProcessAllEvaluatableKeys(group program.Group, computer *model_evaluation.RecursiveComputer[buffered.Reference, buffered.ReferenceMetadata]) {
	q.RecursiveComputerEvaluationQueues.ProcessAllEvaluatableKeys(group, computer)
	q.cacheLookups.ProcessAllEvaluatableKeys(group, computer)
}

// executorTestCluster consists of a builder that evaluates builds, and
// one that evaluates cut points on its behalf. In contrast to
// fanOutTestHarness, tasks are encoded, stored and executed in the same
// way as in production. The only component that is missing is the
// scheduler.
type executorTestCluster struct {
	storage     *executorTestStorage
	coordinator *executorTestBuilder
	other       *executorTestBuilder

	// If set, called to execute tasks, instead of letting the other
	// builder do so directly.
	runTask func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error)

	lock  sync.Mutex
	tasks []*executorTestAction
}

func newExecutorTestCluster(t *testing.T) *executorTestCluster {
	c := &executorTestCluster{
		storage: &executorTestStorage{
			cacheTestStorage: newCacheTestStorage(),
			signedTags:       map[tag.Key]tag.SignedValue{},
		},
	}
	c.coordinator = c.newBuilder(t, &model_evaluation.FanOutOptions{
		Client:                 c,
		MaximumConcurrentTasks: 1,
		MaximumTaskSize:        1,
		SessionIdleTimeout:     executorTestSessionIdleTimeout,
	})
	c.other = c.newBuilder(t, &model_evaluation.FanOutOptions{
		Client:                 executorTestUnusedClient{},
		MaximumConcurrentTasks: 1,
		MaximumTaskSize:        1,
		SessionIdleTimeout:     executorTestSessionIdleTimeout,
	})
	return c
}

func (c *executorTestCluster) newBuilder(t *testing.T, fanOutOptions *model_evaluation.FanOutOptions) *executorTestBuilder {
	b := &executorTestBuilder{
		storage:     c.storage,
		clock:       &executorTestClock{Clock: clock.SystemClock},
		evaluations: map[uint32]int{},
	}

	limit := object.NewLimit(object_pb.Limit_builder{Count: 1000, SizeBytes: 1 << 24}.Build())
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	dag_pb.RegisterUploaderServer(server, dag.NewUploaderServer[any](
		c.storage,
		semaphore.NewWeighted(10),
		b,
		/* maximumUnfinalizedDAGsCount = */ 100,
		limit,
	))
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	connection, err := grpc.NewClient(
		"passthrough:///storage",
		grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { connection.Close() })

	b.Executor = model_evaluation.NewExecutor(
		c.storage,
		b,
		executorTestQueuesFactory{},
		model_parser.NewParsedObjectPool(
			eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](),
			/* maximumCount = */ 1000,
			/* maximumSizeBytes = */ 1<<20,
		),
		dag_pb.NewUploaderClient(connection),
		limit,
		eviction_pb.CacheReplacementPolicy_LEAST_RECENTLY_USED,
		c.storage,
		ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize)),
		/* uploadConcurrency = */ 2,
		cacheTestIndirectionMaximumAge,
		cacheTestImpureKeyTypes,
		/* maximumSupersededEvaluationRestarts = */ 3,
		model_encoding.NewBinaryEncoderFactory( /* permitUnencryptedBinaryEncoders = */ true),
		b.clock,
		util.Must(reflection.NewRegistry()),
		fanOutOptions,
	)
	return b
}

// RunAction lets the other builder execute a task.
func (c *executorTestCluster) RunAction(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *executorTestAction, actionAdditionalData *encryptedaction_pb.Action_AdditionalData, result *executorTestResult, errOut *error) iter.Seq[remoteexecution.ExecutionUpdate[executorTestResult]] {
	return func(yield func(remoteexecution.ExecutionUpdate[executorTestResult]) bool) {
		c.lock.Lock()
		c.tasks = append(c.tasks, action)
		c.lock.Unlock()
		if !yield(remoteexecution.ExecutionUpdate[executorTestResult]{Stage: remoteexecution.ExecutionStageExecuting}) {
			return
		}
		runTask := c.runTask
		if runTask == nil {
			runTask = c.other.execute
		}
		*result, _, *errOut = runTask(ctx, action)
	}
}

func (c *executorTestCluster) getTasks() []*executorTestAction {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.tasks
}

// executorTestUnusedClient is used by builders that should not submit
// tasks.
type executorTestUnusedClient struct{}

func (executorTestUnusedClient) RunAction(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *executorTestAction, actionAdditionalData *encryptedaction_pb.Action_AdditionalData, result *executorTestResult, errOut *error) iter.Seq[remoteexecution.ExecutionUpdate[executorTestResult]] {
	panic("this builder should not submit tasks")
}

// newBuild creates the action of a build, having an override for I in
// place. If a set of hoisted keys is provided, it contains all
// potential cut points.
func (c *executorTestCluster) newBuild(t *testing.T, root uint32, provideHoistedKeys bool) *executorTestAction {
	ctx := context.Background()
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	overrides := util.Must(model_core.MarshalAndEncodeDeterministic(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder {
			value := model_core.MarshalOpaque(protoValue(&wrapperspb.UInt32Value{Value: 5}))
			return (&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
				SetElements(protorecord.BuildRepeatedMessage(
					(&model_evaluation_pb.EvaluationsBuilder{}).
						SetLeaf((&model_evaluation_pb.EvaluatedKeyBuilder{}).
							SetKeyReference(cacheTestKeyReference(fanOutTestKeyI).GetRawReference()).
							SetGraphlet((&model_evaluation_pb.GraphletBuilder{}).
								SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
									SetInline((&model_evaluation_pb.EvaluationBuilder{}).
										SetValue(value.Merge(patcher).Build()).Build()).
									Build()).
								Build()).
							Build()).
						Build(),
				))
		}),
		object.SHA256V1ReferenceFormat,
		encoder,
	))
	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) (protorecord.PayloadBuilder, error) {
		overridesReference, err := patcher.CaptureAndAddDecodableReference(ctx, overrides, c.storage)
		if err != nil {
			return nil, err
		}
		action := (&model_evaluation_pb.ActionBuilder{}).
			SetOverridesReference(overridesReference.Build()).
			SetRequestedKeys(protorecord.BuildRepeatedMessage(
				(&model_evaluation_pb.KeysBuilder{}).
					SetLeaf(model_core.EmbedTopLevelAny(patcher, c.storage, cacheTestKey(root)).Build()).
					Build(),
			)).
			SetChunkingParameters(testChunkingParameters.ToProto())
		if provideHoistedKeys {
			cutPointKeyType := protorecord.ToView(protoMessageType((*wrapperspb.Int32Value)(nil).ProtoReflect().Descriptor()))
			hoistedKeys, err := model_core.MarshalAndEncodeDeterministic(
				model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata, protorecord.PayloadBuilder](
					model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
						model_evaluation_pb.KeyReferenceType_KEY_TYPE: {
							uint64(util.Must(model_evaluation.NewKeyTypeReference(cutPointKeyType, object.SHA256V1ReferenceFormat))),
						},
					}).ToBuilder(),
				),
				object.SHA256V1ReferenceFormat,
				encoder,
			)
			if err != nil {
				return nil, err
			}
			hoistedKeysReference, err := patcher.CaptureAndAddDecodableReference(ctx, hoistedKeys, c.storage)
			if err != nil {
				return nil, err
			}
			action.SetHoistedKeysReference(hoistedKeysReference.Build())
		}
		return action, nil
	})
	require.NoError(t, err)
	createdAction, err := model_core.MarshalAndEncodeDeterministic(action, object.SHA256V1ReferenceFormat, encoder)
	require.NoError(t, err)
	_, err = createdAction.Value.Capture(ctx, c.storage)
	require.NoError(t, err)
	actionReference := model_core.CopyDecodable(createdAction, createdAction.Value.GetLocalReference())
	return &executorTestAction{
		Namespace: object.Namespace{
			InstanceName:    util.Must(object.NewInstanceName("example")),
			ReferenceFormat: object.SHA256V1ReferenceFormat,
		},
		Action: model_executewithstorage.Action[object.LocalReference]{
			Reference: &actionReference,
			Type:      util.Must(protorecord.NewKey(model_evaluation_pb.ActionView{}.Type())),
		},
	}
}

// getFailure returns the error with which an action failed.
func (c *executorTestCluster) getFailure(t *testing.T, resultReference executorTestResult) error {
	require.NotNil(t, resultReference)
	result, err := model_parser.NewParsedObjectReader(
		c.storage,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
			model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.ResultView](),
		),
	).ReadObject(context.Background(), *resultReference)
	require.NoError(t, err)
	require.False(t, result.Message.GetOutcomesReference().IsSet())
	return status.ErrorProto(result.Message.GetFailure().GetStatus().ToProto())
}

// waitUntil blocks until a condition holds. If it takes too long, it
// returns, so that assertions of the test fail.
func (*executorTestCluster) waitUntil(condition func() bool) {
	for i := 0; i < 20000 && !condition(); i++ {
		time.Sleep(time.Millisecond)
	}
}

// executorTestFunctions returns functions for a build whose root key
// depends on four cut points, each of which depends on P. As the
// builder that evaluates the build only does so using a single
// goroutine, the other builder should be used if evaluateCutPoint does
// not return right away.
func executorTestFunctions(evaluateCutPoint func(get func(uint32) (uint32, bool)) (uint32, bool)) fanOutTestFunctions {
	functions := fanOutTestFunctions{
		fanOutTestKeyP: fanOutTestSum(fanOutTestKeyI),
	}
	var cutPoints []uint32
	for i := range uint32(4) {
		cutPoint := cacheTestCutPointKeyBase + 100 + i
		cutPoints = append(cutPoints, cutPoint)
		functions[cutPoint] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			p, ok := get(fanOutTestKeyP)
			if !ok {
				return 0, false
			}
			v, ok := evaluateCutPoint(get)
			return p + v + i, ok
		}
	}
	functions[fanOutTestKeyRoot] = fanOutTestSum(cutPoints...)
	return functions
}

func executorTestEvaluateCutPointImmediately(get func(uint32) (uint32, bool)) (uint32, bool) {
	return 0, true
}

// getSingleBuilderResult returns the result of a build that is performed
// by a single builder.
func getSingleBuilderResult(ctx context.Context, t *testing.T, functions fanOutTestFunctions, provideHoistedKeys bool) model_core.Decodable[object.LocalReference] {
	c := newExecutorTestCluster(t)
	b := c.newBuilder(t /* fanOutOptions = */, nil)
	b.functions = functions
	result, resultCode, err := b.execute(ctx, c.newBuild(t, fanOutTestKeyRoot, provideHoistedKeys))
	require.NoError(t, err)
	require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
	require.NotNil(t, result)
	return *result
}

func TestExecutorFanOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("HoistedKeys", func(t *testing.T) {
		// Let the build only continue after the other builder
		// evaluated some of the cut points. The result should
		// be identical to that of a single builder.
		c := newExecutorTestCluster(t)
		c.other.functions = executorTestFunctions(executorTestEvaluateCutPointImmediately)
		var tasksCompleted atomic.Int32
		c.runTask = func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
			defer tasksCompleted.Add(1)
			return c.other.execute(ctx, action)
		}
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c.waitUntil(func() bool { return tasksCompleted.Load() >= 2 })
			return 0, true
		})
		result, resultCode, err := c.coordinator.execute(ctx, c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, true))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.GreaterOrEqual(t, len(c.getTasks()), 2)
		require.LessOrEqual(t, c.coordinator.getCutPointEvaluationsCount(), 3)
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, c.other.functions, true), *result)
	})

	t.Run("NoHoistedKeys", func(t *testing.T) {
		// Without a set of hoisted keys, no tasks should be
		// created, even if cut points can't be evaluated right
		// away.
		c := newExecutorTestCluster(t)
		c.other.functions = executorTestFunctions(executorTestEvaluateCutPointImmediately)
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			time.Sleep(20 * time.Millisecond)
			return 0, true
		})
		result, resultCode, err := c.coordinator.execute(ctx, c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, false))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.Empty(t, c.getTasks())
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, c.other.functions, false), *result)
	})

	t.Run("StartedAfterDeadline", func(t *testing.T) {
		// Tasks that are started after their deadline should fail
		// without evaluating any keys. As the build still waits
		// for it, it should create another one.
		c := newExecutorTestCluster(t)
		c.other.functions = executorTestFunctions(executorTestEvaluateCutPointImmediately)
		var tasksStarted atomic.Int32
		var lateTaskResult executorTestResult
		var lateTaskResultCode remoteworker_pb.CurrentState_Completed_Result
		var lateTaskErr error
		var lateTaskComputersCount int32
		c.runTask = func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
			if tasksStarted.Add(1) > 1 {
				return c.other.execute(ctx, action)
			}
			c.other.clock.offset.Store(int64(model_evaluation.FanOutProbeTimeForTesting + 1))
			lateTaskResult, lateTaskResultCode, lateTaskErr = c.other.execute(ctx, action)
			c.other.clock.offset.Store(0)
			lateTaskComputersCount = c.other.computersCount.Load()
			return lateTaskResult, lateTaskResultCode, lateTaskErr
		}
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c.waitUntil(func() bool { return c.other.getEvaluationsCount() > 0 })
			return 0, true
		})
		result, resultCode, err := c.coordinator.execute(ctx, c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, true))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, c.other.functions, true), *result)

		require.NoError(t, lateTaskErr)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_FAILED, lateTaskResultCode)
		require.Equal(t, codes.DeadlineExceeded, status.Code(c.getFailure(t, lateTaskResult)))
		require.Zero(t, lateTaskComputersCount)
		require.LessOrEqual(t, c.coordinator.getCutPointEvaluationsCount(), 3)
	})

	t.Run("ValueNotKept", func(t *testing.T) {
		// While a task evaluates K, another build writes a
		// different value that is kept by storage. The task should
		// not report its own value, as the build would then use
		// it as well.
		const keyK = cacheTestImpureKeyBase + 1
		getK := func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyK) }
		newComputeK := func(value uint32, during func()) func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(fanOutTestKeyI)
				if ok {
					during()
				}
				return value, ok
			}
		}
		singleBuilderFunctions := executorTestFunctions(getK)
		singleBuilderFunctions[keyK] = newComputeK(1000, func() {})

		c := newExecutorTestCluster(t)
		otherBuilder := c.newBuilder(t /* fanOutOptions = */, nil)
		otherBuilder.functions = singleBuilderFunctions
		otherBuild := c.newBuild(t, keyK /* provideHoistedKeys = */, true)
		// Storage prefers values having the lowest timestamp.
		c.other.clock.offset.Store(int64(time.Second))
		c.other.functions = executorTestFunctions(getK)
		c.other.functions[keyK] = newComputeK(2000, func() {
			if _, _, err := otherBuilder.execute(ctx, otherBuild); err != nil {
				t.Errorf("Other build failed: %s", err)
			}
		})
		var tasksCompleted atomic.Int32
		c.runTask = func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
			defer tasksCompleted.Add(1)
			return c.other.execute(ctx, action)
		}
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c.waitUntil(func() bool { return tasksCompleted.Load() > 0 })
			return get(keyK)
		})
		result, resultCode, err := c.coordinator.execute(ctx, c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, true))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.Equal(t, 1, c.other.evaluations[keyK])
		require.Equal(t, int32(1), c.coordinator.computersCount.Load())
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, singleBuilderFunctions, true), *result)
	})
}

func TestExecutorSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("RootAction", func(t *testing.T) {
		// Tasks of the same build should reuse keys. If the
		// builder evaluates a build itself, these should be
		// dropped. This should not affect any results.
		c := newExecutorTestCluster(t)
		c.other.functions = executorTestFunctions(executorTestEvaluateCutPointImmediately)
		var tasksCompleted atomic.Int32
		c.runTask = func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
			defer tasksCompleted.Add(1)
			return c.other.execute(ctx, action)
		}
		tasksToWaitFor := int32(2)
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c.waitUntil(func() bool { return tasksCompleted.Load() >= tasksToWaitFor })
			return 0, true
		})
		build := c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, true)
		result, _, err := c.coordinator.execute(ctx, build)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, c.other.functions, true), *result)
		require.LessOrEqual(t, c.coordinator.getCutPointEvaluationsCount(), 3)

		// If the last task of the build got interrupted, its keys
		// are not retained. Therefore execute one of them once
		// more, before checking that keys are reused.
		task := c.getTasks()[0]
		_, _, err = c.other.execute(ctx, task)
		require.NoError(t, err)
		computersCount := c.other.computersCount.Load()
		_, taskResultCode, err := c.other.execute(ctx, task)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, taskResultCode)
		require.Equal(t, computersCount, c.other.computersCount.Load())

		rootResult, _, err := c.other.execute(ctx, build)
		require.NoError(t, err)
		require.Equal(t, result, rootResult)
		require.Equal(t, computersCount+1, c.other.computersCount.Load())

		// Remove all tags, so that keys need to be evaluated
		// once more.
		c.storage.evictSignedTags()
		evaluationsCount := c.other.getEvaluationsCount()
		_, taskResultCode, err = c.other.execute(ctx, task)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, taskResultCode)
		require.Equal(t, computersCount+2, c.other.computersCount.Load())
		require.Greater(t, c.other.getEvaluationsCount(), evaluationsCount)

		// The cut point evaluated by that task is not part of
		// any tasks of the next build.
		tasksToWaitFor = tasksCompleted.Load() + 1
		resultAfterDropping, _, err := c.coordinator.execute(ctx, build)
		require.NoError(t, err)
		require.Equal(t, result, resultAfterDropping)
	})

	t.Run("NewAttempt", func(t *testing.T) {
		// Let both builders evaluate K at the same time, yielding
		// different values. As storage keeps the one of the other
		// builder, the build should be restarted. Tasks that are
		// created afterwards should not reuse keys of the previous
		// attempt.
		const keyK = cacheTestImpureKeyBase + 1
		getK := func(get func(uint32) (uint32, bool)) (uint32, bool) { return get(keyK) }
		c := newExecutorTestCluster(t)
		var secondAttemptTasksCompleted atomic.Int32
		c.runTask = func(ctx context.Context, action *executorTestAction) (executorTestResult, remoteworker_pb.CurrentState_Completed_Result, error) {
			isSecondAttempt := c.coordinator.computersCount.Load() == 2
			if !isSecondAttempt && len(c.getTasks()) > 1 {
				// Leave cut points for the second
				// attempt.
				<-ctx.Done()
				return nil, remoteworker_pb.CurrentState_Completed_FAILED, util.StatusFromContext(ctx)
			}
			// Let the task of the first attempt complete, even
			// if restarting the build interrupts it. Otherwise
			// its keys would not be retained.
			result, resultCode, err := c.other.execute(context.WithoutCancel(ctx), action)
			if isSecondAttempt {
				secondAttemptTasksCompleted.Add(1)
			}
			return result, resultCode, err
		}

		// Storage prefers values having the lowest timestamp.
		c.coordinator.clock.offset.Store(int64(time.Second))

		var coordinatorEvaluatingK atomic.Bool
		c.other.functions = executorTestFunctions(getK)
		c.other.functions[keyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			if _, ok := get(fanOutTestKeyI); !ok {
				return 0, false
			}
			c.waitUntil(coordinatorEvaluatingK.Load)
			return 2000, true
		}

		// The conflict may either be reported by storage, or be
		// observed when the task completes.
		getConflictsCount := func() float64 {
			return getFanOutMetric(t, "impure_results_total", "different_outcome") + getImpureResultsCount(t, "different_outcome")
		}
		conflictsBefore := getConflictsCount()
		c.coordinator.functions = executorTestFunctions(func(get func(uint32) (uint32, bool)) (uint32, bool) {
			// Prevent all cut points from waiting for K
			// before the other builder is asked to evaluate
			// one.
			c.waitUntil(func() bool { return len(c.getTasks()) > 0 })
			k, ok := get(keyK)
			if !ok {
				return 0, false
			}
			if c.coordinator.computersCount.Load() == 1 {
				c.waitUntil(func() bool { return getConflictsCount() > conflictsBefore })
			} else {
				c.waitUntil(func() bool { return secondAttemptTasksCompleted.Load() > 0 })
			}
			return k, true
		})
		c.coordinator.functions[keyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			if _, ok := get(fanOutTestKeyI); !ok {
				return 0, false
			}
			coordinatorEvaluatingK.Store(true)
			c.waitUntil(func() bool { return c.other.impureResultsCount.Load() > 0 })
			return 1000, true
		}

		droppedBefore := getFanOutMetric(t, "sessions_dropped_total", "new_attempt")
		result, resultCode, err := c.coordinator.execute(ctx, c.newBuild(t, fanOutTestKeyRoot /* provideHoistedKeys = */, true))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.Equal(t, int32(2), c.coordinator.computersCount.Load())
		require.NotZero(t, secondAttemptTasksCompleted.Load())
		require.Equal(t, droppedBefore+1, getFanOutMetric(t, "sessions_dropped_total", "new_attempt"))
		c.other.lock.Lock()
		require.Equal(t, 1, c.other.evaluations[keyK])
		c.other.lock.Unlock()

		singleBuilderFunctions := executorTestFunctions(getK)
		singleBuilderFunctions[keyK] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(fanOutTestKeyI)
			return 2000, ok
		}
		require.NotNil(t, result)
		require.Equal(t, getSingleBuilderResult(ctx, t, singleBuilderFunctions, true), *result)
	})
}
