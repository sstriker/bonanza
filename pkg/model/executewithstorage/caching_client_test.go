package executewithstorage_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"iter"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_executewithstorage_pb "bonanza.build/pkg/proto/model/executewithstorage"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// cachingClientTestStorage is an in-memory object and tag store.
type cachingClientTestStorage struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
	tags    map[[sha256.Size]byte]object.LocalReference
}

type cachingClientTestMetadata struct{}

func (cachingClientTestMetadata) Discard() {}

func (s *cachingClientTestStorage) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	s.lock.Lock()
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	s.lock.Unlock()
	return cachingClientTestMetadata{}, nil
}

func (*cachingClientTestStorage) CaptureExistingObject(reference object.LocalReference) model_core.ReferenceMetadata {
	return cachingClientTestMetadata{}
}

func (*cachingClientTestStorage) ReferenceObject(capturedObject model_core.MetadataEntry[model_core.ReferenceMetadata]) object.LocalReference {
	return capturedObject.LocalReference
}

func (s *cachingClientTestStorage) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	s.lock.Lock()
	contents, ok := s.objects[reference]
	s.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (s *cachingClientTestStorage) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (object.LocalReference, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	reference, ok := s.tags[keyHash]
	if !ok {
		return object.LocalReference{}, status.Error(codes.NotFound, "Tag not found")
	}
	return reference, nil
}

func (s *cachingClientTestStorage) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) error {
	s.lock.Lock()
	s.tags[keyHash] = reference
	s.lock.Unlock()
	return nil
}

// cachingClientTestBaseClient is a fake remote execution client that
// counts the number of actions that it runs, and returns a result
// whose decoding parameters are non-empty, so that tests can validate
// that they are preserved by the cache.
type cachingClientTestBaseClient struct {
	executions int
	err        error
}

var cachingClientTestResultReference = util.Must(model_core.NewDecodable(
	object.MustNewSHA256V1LocalReference("3333333333333333333333333333333333333333333333333333333333333333", 100, 0, 0, 0),
	[]byte("result params 01"),
))

func (c *cachingClientTestBaseClient) RunAction(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *executewithstorage.Action[object.LocalReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReferenceOut **model_core.Decodable[object.LocalReference],
	errOut *error,
) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]] {
	c.executions++
	return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]) bool) {
		if !yield(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]{Stage: remoteexecution.ExecutionStageExecuting}) {
			// Behave like remoteexecution.NewRemoteClient(),
			// which reports cancelation once the caller
			// stops iterating.
			*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
			return
		}
		resultReference := cachingClientTestResultReference
		*resultReferenceOut = &resultReference
		// Return a result even if an error is reported, so
		// that tests can validate that results of failed
		// executions are not stored.
		*errOut = c.err
	}
}

func TestCachingClient(t *testing.T) {
	ctx := context.Background()
	storage := &cachingClientTestStorage{
		objects: map[object.LocalReference]*object.Contents{},
		tags:    map[[sha256.Size]byte]object.LocalReference{},
	}
	keyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(bytes.Repeat([]byte{0x43}, 32), nil))
	newEncoders := func(compress bool) protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView] {
		if !compress {
			return model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder]()
		}
		return model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView](
			(&model_encoding_pb.BinaryEncoderBuilder{}).SetZstdCompressing((&wellknown.EmptyBuilder{}).Build()),
		)
	}
	newCache := func(signaturePublicKey []byte, entryEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]) executewithstorage.ActionCache[object.LocalReference] {
		return executewithstorage.NewTagBackedActionCache[object.LocalReference, model_core.ReferenceMetadata](
			storage,
			storage,
			object.SHA256V1ReferenceFormat,
			signaturePublicKey,
			entryEncoders,
			keyedEncoder,
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](keyedEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_executewithstorage_pb.ActionResultCacheEntryView](),
				),
			),
		)
	}
	baseClient := &cachingClientTestBaseClient{}
	client := executewithstorage.NewCachingClient(
		baseClient,
		newCache([]byte("signature public key"), newEncoders(false)),
		/* resultPreparer = */ nil,
		executewithstorage.CachedFailuresAccepted,
		/* flakeReporter = */ nil,
		util.DefaultErrorLogger,
	)

	platformPrivateKey1, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPrivateKey2, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	actionReference1 := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", 100, 0, 0, 0),
		[]byte("action params 01"),
	))
	actionReference2 := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("2222222222222222222222222222222222222222222222222222222222222222", 100, 0, 0, 0),
		[]byte("action params 01"),
	))
	actionReference1OtherDecodingParameters := util.Must(model_core.NewDecodable(
		actionReference1.Value,
		[]byte("action params 02"),
	))
	actionType1 := util.Must(protorecord.NewKey(messagetype_pb.NewType("foo", messagetype_pb.NewMessage("Action"))))
	actionType2 := util.Must(protorecord.NewKey(messagetype_pb.NewType("bar", messagetype_pb.NewMessage("Action"))))

	type request struct {
		platformPrivateKey *ecdh.PrivateKey
		actionReference    *model_core.Decodable[object.LocalReference]
		compress           bool
		actionType         protorecord.Key[messagetype_pb.TypeView]
		timeoutSeconds     int64
	}
	run := func(r request) (*model_core.Decodable[object.LocalReference], int, error) {
		var resultReference *model_core.Decodable[object.LocalReference]
		var errRun error
		updates := 0
		for range client.RunAction(
			ctx,
			r.platformPrivateKey.PublicKey(),
			&executewithstorage.Action[object.LocalReference]{
				Reference: r.actionReference,
				Encoders:  newEncoders(r.compress),
				Type:      r.actionType,
			},
			encryptedaction_pb.Action_AdditionalData_builder{
				ExecutionTimeout: &durationpb.Duration{Seconds: r.timeoutSeconds},
			}.Build(),
			&resultReference,
			&errRun,
		) {
			updates++
		}
		return resultReference, updates, errRun
	}
	baseRequest := request{
		platformPrivateKey: platformPrivateKey1,
		actionReference:    &actionReference1,
		compress:           true,
		actionType:         actionType1,
		timeoutSeconds:     60,
	}

	t.Run("MissThenHit", func(t *testing.T) {
		resultReference, updates, err := run(baseRequest)
		require.NoError(t, err)
		require.Equal(t, &cachingClientTestResultReference, resultReference)
		require.Equal(t, 1, updates)
		require.Equal(t, 1, baseClient.executions)

		// The second time the action is run, the result should
		// be obtained from the cache, including its decoding
		// parameters. No execution updates are reported.
		resultReference, updates, err = run(baseRequest)
		require.NoError(t, err)
		require.Equal(t, &cachingClientTestResultReference, resultReference)
		require.Equal(t, 0, updates)
		require.Equal(t, 1, baseClient.executions)
	})

	t.Run("DifferentActions", func(t *testing.T) {
		// Changing any of the properties of the action that
		// are sent to the worker should cause a cache miss.
		for _, r := range []request{
			{platformPrivateKey: platformPrivateKey2, actionReference: &actionReference1, compress: true, actionType: actionType1, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: &actionReference2, compress: true, actionType: actionType1, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: &actionReference1OtherDecodingParameters, compress: true, actionType: actionType1, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: nil, compress: true, actionType: actionType1, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: &actionReference1, compress: false, actionType: actionType1, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: &actionReference1, compress: true, actionType: actionType2, timeoutSeconds: 60},
			{platformPrivateKey: platformPrivateKey1, actionReference: &actionReference1, compress: true, actionType: actionType1, timeoutSeconds: 61},
		} {
			executionsBefore := baseClient.executions
			_, updates, err := run(r)
			require.NoError(t, err)
			require.Equal(t, 1, updates)
			require.Equal(t, executionsBefore+1, baseClient.executions)
		}
	})

	t.Run("IgnoredProperties", func(t *testing.T) {
		// The stable fingerprint is only used by the scheduler
		// to keep track of performance characteristics of
		// actions. It does not affect the result of the action,
		// so it should not be part of the key.
		executionsBefore := baseClient.executions
		for _, stableFingerprint := range [][]byte{
			[]byte("fingerprint 1"),
			[]byte("fingerprint 2"),
		} {
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range client.RunAction(
				ctx,
				baseRequest.platformPrivateKey.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{
					Reference: baseRequest.actionReference,
					Encoders:  newEncoders(baseRequest.compress),
					Type:      baseRequest.actionType,
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					StableFingerprint: stableFingerprint,
					ExecutionTimeout:  &durationpb.Duration{Seconds: baseRequest.timeoutSeconds},
				}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			require.Equal(t, &cachingClientTestResultReference, resultReference)
		}
		require.Equal(t, executionsBefore, baseClient.executions)
	})

	t.Run("FailuresAreNotCached", func(t *testing.T) {
		r := baseRequest
		r.timeoutSeconds = 120
		baseClient.err = status.Error(codes.Unavailable, "Worker went away")
		_, _, err := run(r)
		require.Equal(t, status.Error(codes.Unavailable, "Worker went away"), err)
		executionsBefore := baseClient.executions

		baseClient.err = nil
		resultReference, _, err := run(r)
		require.NoError(t, err)
		require.Equal(t, &cachingClientTestResultReference, resultReference)
		require.Equal(t, executionsBefore+1, baseClient.executions)
	})

	t.Run("EarlyBreak", func(t *testing.T) {
		// If the caller stops iterating, the error reported by
		// the base client should be propagated, and no result
		// should be stored.
		r := baseRequest
		r.timeoutSeconds = 180
		var resultReference *model_core.Decodable[object.LocalReference]
		var errRun error
		for range client.RunAction(
			ctx,
			r.platformPrivateKey.PublicKey(),
			&executewithstorage.Action[object.LocalReference]{
				Reference: r.actionReference,
				Encoders:  newEncoders(r.compress),
				Type:      r.actionType,
			},
			encryptedaction_pb.Action_AdditionalData_builder{
				ExecutionTimeout: &durationpb.Duration{Seconds: r.timeoutSeconds},
			}.Build(),
			&resultReference,
			&errRun,
		) {
			break
		}
		require.Equal(t, status.Error(codes.Canceled, "Caller canceled iteration of execution updates"), errRun)
		executionsBefore := baseClient.executions

		_, updates, err := run(r)
		require.NoError(t, err)
		require.Equal(t, 1, updates)
		require.Equal(t, executionsBefore+1, baseClient.executions)
	})

	t.Run("DifferentCaches", func(t *testing.T) {
		// Entries should only be shared between caches that
		// use the same signature key and entry encoders, as
		// these determine who may write entries and how they
		// are encoded.
		for _, cache := range []executewithstorage.ActionCache[object.LocalReference]{
			newCache([]byte("other signature public key"), newEncoders(false)),
			newCache([]byte("signature public key"), newEncoders(true)),
		} {
			otherClient := executewithstorage.NewCachingClient(baseClient, cache /* resultPreparer = */, nil, executewithstorage.CachedFailuresAccepted /* flakeReporter = */, nil, util.DefaultErrorLogger)
			executionsBefore := baseClient.executions
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range otherClient.RunAction(
				ctx,
				baseRequest.platformPrivateKey.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{
					Reference: baseRequest.actionReference,
					Encoders:  newEncoders(baseRequest.compress),
					Type:      baseRequest.actionType,
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					ExecutionTimeout: &durationpb.Duration{Seconds: baseRequest.timeoutSeconds},
				}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			require.Equal(t, executionsBefore+1, baseClient.executions)
		}
	})

	t.Run("PreparedResultIsStored", func(t *testing.T) {
		// If a ResultPreparer is provided, it should be applied
		// to the result of the action before it is stored. Both
		// the run that stores the result and subsequent cache
		// hits should return the prepared result. Cached results
		// are prepared as well, so that entries written before
		// results were prepared yield the same result.
		preparedResultReference := util.Must(model_core.NewDecodable(
			object.MustNewSHA256V1LocalReference("4444444444444444444444444444444444444444444444444444444444444444", 100, 0, 0, 0),
			[]byte("result params 02"),
		))
		var preparedReferences []*model_core.Decodable[object.LocalReference]
		preparingClient := executewithstorage.NewCachingClient(
			baseClient,
			newCache([]byte("preparing signature public key"), newEncoders(false)),
			func(ctx context.Context, resultReference *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], executewithstorage.ResultOutcome, int64, error) {
				preparedReferences = append(preparedReferences, resultReference)
				return &preparedResultReference, executewithstorage.ResultOutcomeSucceeded, 0, nil
			},
			executewithstorage.CachedFailuresAccepted,
			/* flakeReporter = */ nil,
			util.DefaultErrorLogger,
		)
		runPreparing := func() *model_core.Decodable[object.LocalReference] {
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range preparingClient.RunAction(
				ctx,
				baseRequest.platformPrivateKey.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{
					Reference: baseRequest.actionReference,
					Encoders:  newEncoders(baseRequest.compress),
					Type:      baseRequest.actionType,
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					ExecutionTimeout: &durationpb.Duration{Seconds: baseRequest.timeoutSeconds},
				}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			return resultReference
		}

		executionsBefore := baseClient.executions
		require.Equal(t, &preparedResultReference, runPreparing())
		require.Equal(t, &preparedResultReference, runPreparing())
		require.Equal(t, executionsBefore+1, baseClient.executions)
		require.Equal(t, []*model_core.Decodable[object.LocalReference]{
			&cachingClientTestResultReference,
			&preparedResultReference,
		}, preparedReferences)
	})

	t.Run("RejectedResultsAreNotStored", func(t *testing.T) {
		// If the ResultPreparer indicates that a result may
		// not be stored (e.g., because it did not run to completion), the
		// prepared result should be returned, but not stored.
		// Running the action again should execute it once more.
		preparedResultReference := util.Must(model_core.NewDecodable(
			object.MustNewSHA256V1LocalReference("5555555555555555555555555555555555555555555555555555555555555555", 100, 0, 0, 0),
			[]byte("result params 03"),
		))
		rejectingClient := executewithstorage.NewCachingClient(
			baseClient,
			newCache([]byte("rejecting signature public key"), newEncoders(false)),
			func(ctx context.Context, resultReference *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], executewithstorage.ResultOutcome, int64, error) {
				return &preparedResultReference, executewithstorage.ResultOutcomeNotCompleted, 0, nil
			},
			executewithstorage.CachedFailuresAccepted,
			/* flakeReporter = */ nil,
			util.DefaultErrorLogger,
		)
		executionsBefore := baseClient.executions
		for i := 1; i <= 2; i++ {
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range rejectingClient.RunAction(
				ctx,
				baseRequest.platformPrivateKey.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{
					Reference: baseRequest.actionReference,
					Encoders:  newEncoders(baseRequest.compress),
					Type:      baseRequest.actionType,
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					ExecutionTimeout: &durationpb.Duration{Seconds: baseRequest.timeoutSeconds},
				}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			require.Equal(t, &preparedResultReference, resultReference)
			require.Equal(t, executionsBefore+i, baseClient.executions)
		}
	})

	t.Run("PreparationErrorsAreLogged", func(t *testing.T) {
		// Failing to prepare a result should not cause the
		// action to fail. The original result should be
		// returned, without storing it.
		errorLogger := &cachingClientTestErrorLogger{}
		failingClient := executewithstorage.NewCachingClient(
			baseClient,
			newCache([]byte("failing signature public key"), newEncoders(false)),
			func(ctx context.Context, resultReference *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], executewithstorage.ResultOutcome, int64, error) {
				return nil, 0, 0, status.Error(codes.Internal, "Cannot read result")
			},
			executewithstorage.CachedFailuresAccepted,
			/* flakeReporter = */ nil,
			errorLogger,
		)
		executionsBefore := baseClient.executions
		for i := 1; i <= 2; i++ {
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range failingClient.RunAction(
				ctx,
				platformPrivateKey1.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{Reference: &actionReference1, Encoders: newEncoders(true), Type: actionType1},
				encryptedaction_pb.Action_AdditionalData_builder{}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			require.Equal(t, &cachingClientTestResultReference, resultReference)
			require.Equal(t, executionsBefore+i, baseClient.executions)
		}
		require.Equal(t, []string{
			"rpc error: code = Internal desc = Failed to prepare action result for storage in cache: Cannot read result",
			"rpc error: code = Internal desc = Failed to prepare action result for storage in cache: Cannot read result",
		}, errorLogger.errors)
	})

	t.Run("CacheErrorsAreLogged", func(t *testing.T) {
		// The cache is used on a best-effort basis. If it
		// cannot be accessed, the action should be run and its
		// result returned.
		errorLogger := &cachingClientTestErrorLogger{}
		brokenClient := executewithstorage.NewCachingClient(baseClient, brokenActionCache{} /* resultPreparer = */, nil, executewithstorage.CachedFailuresAccepted /* flakeReporter = */, nil, errorLogger)
		var resultReference *model_core.Decodable[object.LocalReference]
		var errRun error
		executionsBefore := baseClient.executions
		for range brokenClient.RunAction(
			ctx,
			platformPrivateKey1.PublicKey(),
			&executewithstorage.Action[object.LocalReference]{Reference: &actionReference1, Encoders: newEncoders(true), Type: actionType1},
			encryptedaction_pb.Action_AdditionalData_builder{}.Build(),
			&resultReference,
			&errRun,
		) {
		}
		require.NoError(t, errRun)
		require.Equal(t, &cachingClientTestResultReference, resultReference)
		require.Equal(t, executionsBefore+1, baseClient.executions)
		require.Equal(t, []string{
			"rpc error: code = Unavailable desc = Failed to look up cached action result: Storage offline",
			"rpc error: code = Unavailable desc = Failed to store action result in cache: Storage offline",
		}, errorLogger.errors)
	})
}

// cachingClientTestErrorLogger records all errors that are logged.
type cachingClientTestErrorLogger struct {
	errors []string
}

func (l *cachingClientTestErrorLogger) Log(err error) {
	l.errors = append(l.errors, err.Error())
}

func TestTagBackedActionCacheKey(t *testing.T) {
	// The key of a tag is derived from the properties of the
	// action that are sent to the worker, and the parameters of the
	// cache. Changing which fields are part of the key, or how they
	// are encoded, causes all existing entries to be missed. This
	// test pins the key that is computed for a fixed action, so
	// that such changes are made deliberately.
	ctx := context.Background()
	storage := &cachingClientTestStorage{
		objects: map[object.LocalReference]*object.Contents{},
		tags:    map[[sha256.Size]byte]object.LocalReference{},
	}
	keyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(bytes.Repeat([]byte{0x43}, 32), nil))
	cache := executewithstorage.NewTagBackedActionCache[object.LocalReference, model_core.ReferenceMetadata](
		storage,
		storage,
		object.SHA256V1ReferenceFormat,
		[]byte("signature public key"),
		model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder](),
		keyedEncoder,
		model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](keyedEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_executewithstorage_pb.ActionResultCacheEntryView](),
			),
		),
	)
	platformPrivateKey, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x01}, 32))
	require.NoError(t, err)
	actionReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", 100, 0, 0, 0),
		[]byte("action params 01"),
	))
	require.NoError(t, cache.UpdateActionResult(
		ctx,
		platformPrivateKey.PublicKey(),
		&executewithstorage.Action[object.LocalReference]{
			Reference: &actionReference,
			Encoders: model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView](
				(&model_encoding_pb.BinaryEncoderBuilder{}).SetZstdCompressing((&wellknown.EmptyBuilder{}).Build()),
			),
			Type: util.Must(protorecord.NewKey(messagetype_pb.NewType("foo", messagetype_pb.NewMessage("Action")))),
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			StableFingerprint: []byte("fingerprint"),
			ExecutionTimeout:  &durationpb.Duration{Seconds: 60},
		}.Build(),
		&cachingClientTestResultReference,
		/* exitCode = */ 0,
	))

	require.Len(t, storage.tags, 1)
	for keyHash := range storage.tags {
		require.Equal(t, "6ec342fc0a601fcd4784a3c05d1ffd1e5702142b4230993f30c7a509a62c8180", hex.EncodeToString(keyHash[:]))
	}
}

type brokenActionCache struct{}

func (brokenActionCache) GetActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *executewithstorage.Action[object.LocalReference], actionAdditionalData *encryptedaction_pb.Action_AdditionalData) (*model_core.Decodable[object.LocalReference], int64, bool, error) {
	return nil, 0, false, status.Error(codes.Unavailable, "Storage offline")
}

func (brokenActionCache) UpdateActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *executewithstorage.Action[object.LocalReference], actionAdditionalData *encryptedaction_pb.Action_AdditionalData, resultReference *model_core.Decodable[object.LocalReference], exitCode int64) error {
	return status.Error(codes.Unavailable, "Storage offline")
}

func TestCachingClientCachedFailures(t *testing.T) {
	ctx := context.Background()
	keyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(bytes.Repeat([]byte{0x43}, 32), nil))
	encoders := model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder]()
	platformPrivateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	actionReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", 100, 0, 0, 0),
		[]byte("action params 01"),
	))
	failureResultReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("6666666666666666666666666666666666666666666666666666666666666666", 100, 0, 0, 0),
		[]byte("failure params"),
	))
	successResultReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("7777777777777777777777777777777777777777777777777777777777777777", 100, 0, 0, 0),
		[]byte("success params"),
	))
	otherFailureResultReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("9999999999999999999999999999999999999999999999999999999999999999", 100, 0, 0, 0),
		[]byte("other failure"),
	))
	notCompletedResultReference := util.Must(model_core.NewDecodable(
		object.MustNewSHA256V1LocalReference("8888888888888888888888888888888888888888888888888888888888888888", 100, 0, 0, 0),
		[]byte("timeout params"),
	))

	// cachingClientTestHarness runs a single action against a
	// cache that is shared by all clients of the harness. The
	// outcome of running the action can be changed between runs.
	type cachingClientTestHarness struct {
		storage    *cachingClientTestStorage
		cache      executewithstorage.ActionCache[object.LocalReference]
		baseClient *cachingClientTestBaseClient
		outcome    executewithstorage.ResultOutcome
		// If set, failures have a different result than
		// usual (e.g., because their logs contain times).
		otherFailure bool
		// The number of results that were prepared.
		preparations int
		flakes       [][2]*model_core.Decodable[object.LocalReference]
	}
	newHarness := func() *cachingClientTestHarness {
		storage := &cachingClientTestStorage{
			objects: map[object.LocalReference]*object.Contents{},
			tags:    map[[sha256.Size]byte]object.LocalReference{},
		}
		return &cachingClientTestHarness{
			storage: storage,
			cache: executewithstorage.NewTagBackedActionCache[object.LocalReference, model_core.ReferenceMetadata](
				storage,
				storage,
				object.SHA256V1ReferenceFormat,
				[]byte("signature public key"),
				encoders,
				keyedEncoder,
				model_parser.NewParsedObjectReader(
					storage,
					model_parser.NewChainedObjectParser(
						model_parser.NewEncodedObjectParser[object.LocalReference](keyedEncoder),
						model_parser.NewProtoObjectParser[object.LocalReference, model_executewithstorage_pb.ActionResultCacheEntryView](),
					),
				),
			),
			baseClient: &cachingClientTestBaseClient{},
		}
	}
	// run runs the action with a given policy. The ResultPreparer
	// maps the result of running the action to a result whose
	// reference identifies the outcome that is configured in the
	// harness. Results obtained from the cache are left intact.
	run := func(t *testing.T, h *cachingClientTestHarness, policy executewithstorage.CachedFailurePolicy) (*model_core.Decodable[object.LocalReference], bool) {
		client := executewithstorage.NewCachingClient(
			h.baseClient,
			h.cache,
			func(ctx context.Context, resultReference *model_core.Decodable[object.LocalReference]) (*model_core.Decodable[object.LocalReference], executewithstorage.ResultOutcome, int64, error) {
				h.preparations++
				switch resultReference.Value {
				case cachingClientTestResultReference.Value:
					switch h.outcome {
					case executewithstorage.ResultOutcomeSucceeded:
						return &successResultReference, h.outcome, 0, nil
					case executewithstorage.ResultOutcomeCommandFailed:
						if h.otherFailure {
							return &otherFailureResultReference, h.outcome, 2, nil
						}
						return &failureResultReference, h.outcome, 1, nil
					default:
						return &notCompletedResultReference, h.outcome, 0, nil
					}
				case successResultReference.Value:
					return resultReference, executewithstorage.ResultOutcomeSucceeded, 0, nil
				case failureResultReference.Value:
					return resultReference, executewithstorage.ResultOutcomeCommandFailed, 1, nil
				case otherFailureResultReference.Value:
					return resultReference, executewithstorage.ResultOutcomeCommandFailed, 2, nil
				case notCompletedResultReference.Value:
					return resultReference, executewithstorage.ResultOutcomeNotCompleted, 0, nil
				default:
					panic("unexpected result")
				}
			},
			policy,
			func(failureResultReference, successResultReference *model_core.Decodable[object.LocalReference]) {
				h.flakes = append(h.flakes, [2]*model_core.Decodable[object.LocalReference]{failureResultReference, successResultReference})
			},
			util.DefaultErrorLogger,
		)
		executionsBefore := h.baseClient.executions
		var resultReference *model_core.Decodable[object.LocalReference]
		var errRun error
		for range client.RunAction(
			ctx,
			platformPrivateKey.PublicKey(),
			&executewithstorage.Action[object.LocalReference]{
				Reference: &actionReference,
				Encoders:  encoders,
				Type:      util.Must(protorecord.NewKey(messagetype_pb.NewType("foo", messagetype_pb.NewMessage("Action")))),
			},
			encryptedaction_pb.Action_AdditionalData_builder{
				ExecutionTimeout: &durationpb.Duration{Seconds: 60},
			}.Build(),
			&resultReference,
			&errRun,
		) {
		}
		require.NoError(t, errRun)
		return resultReference, h.baseClient.executions != executionsBefore
	}
	// getCached returns the result that is stored in the cache.
	getCached := func(t *testing.T, h *cachingClientTestHarness) *model_core.Decodable[object.LocalReference] {
		resultReference, _, found, err := h.cache.GetActionResult(
			ctx,
			platformPrivateKey.PublicKey(),
			&executewithstorage.Action[object.LocalReference]{
				Reference: &actionReference,
				Encoders:  encoders,
				Type:      util.Must(protorecord.NewKey(messagetype_pb.NewType("foo", messagetype_pb.NewMessage("Action")))),
			},
			encryptedaction_pb.Action_AdditionalData_builder{
				ExecutionTimeout: &durationpb.Duration{Seconds: 60},
			}.Build(),
		)
		require.NoError(t, err)
		if !found {
			return nil
		}
		return resultReference
	}

	t.Run("ReturnedFailureIsNotExecutedAgain", func(t *testing.T) {
		// Failures of actions that are expected to fail
		// deterministically (e.g., compilation errors) are
		// stored, and returned without executing the action.
		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		resultReference, executed := run(t, h, executewithstorage.CachedFailuresAccepted)
		require.Equal(t, &failureResultReference, resultReference)
		require.True(t, executed)
		require.Equal(t, &failureResultReference, getCached(t, h))

		resultReference, executed = run(t, h, executewithstorage.CachedFailuresAccepted)
		require.Equal(t, &failureResultReference, resultReference)
		require.False(t, executed)
		require.Empty(t, h.flakes)
	})

	t.Run("RerunFailureIsReplacedBySuccess", func(t *testing.T) {
		// Failures of actions that are often not reproducible
		// (e.g., tests) are stored, but cause the action to be
		// executed again. Its success replaces the failure, and
		// is reported as a flake. Subsequent runs obtain the
		// success from the cache.
		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		resultReference, executed := run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &failureResultReference, resultReference)
		require.True(t, executed)
		require.Equal(t, &failureResultReference, getCached(t, h))

		// A failure that is reproduced is not a flake.
		resultReference, executed = run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &failureResultReference, resultReference)
		require.True(t, executed)
		require.Empty(t, h.flakes)

		h.outcome = executewithstorage.ResultOutcomeSucceeded
		resultReference, executed = run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &successResultReference, resultReference)
		require.True(t, executed)
		require.Equal(t, &successResultReference, getCached(t, h))
		require.Equal(t, [][2]*model_core.Decodable[object.LocalReference]{
			{&failureResultReference, &successResultReference},
		}, h.flakes)

		// Successes are always returned from the cache. If
		// executing the action would now fail, the success is
		// still returned.
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		resultReference, executed = run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &successResultReference, resultReference)
		require.False(t, executed)
		require.Len(t, h.flakes, 1)
	})

	t.Run("NotCompletedIsNeverCached", func(t *testing.T) {
		// Results of actions whose command did not run to
		// completion say more about the worker than about the
		// action. They are never stored, regardless of the
		// policy. They also don't replace a cached failure.
		for _, policy := range []executewithstorage.CachedFailurePolicy{
			executewithstorage.CachedFailuresAccepted,
			executewithstorage.CachedFailuresRerun,
		} {
			h := newHarness()
			h.outcome = executewithstorage.ResultOutcomeNotCompleted
			for i := 0; i < 2; i++ {
				resultReference, executed := run(t, h, policy)
				require.Equal(t, &notCompletedResultReference, resultReference)
				require.True(t, executed)
				require.Nil(t, getCached(t, h))
			}
		}

		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		run(t, h, executewithstorage.CachedFailuresRerun)
		h.outcome = executewithstorage.ResultOutcomeNotCompleted
		resultReference, executed := run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &notCompletedResultReference, resultReference)
		require.True(t, executed)
		require.Equal(t, &failureResultReference, getCached(t, h))
		require.Empty(t, h.flakes)
	})

	t.Run("CachedNotCompletedIsNotReturned", func(t *testing.T) {
		// Entries written before results were classified may
		// contain results of actions that did not run to
		// completion. These are never returned.
		for _, policy := range []executewithstorage.CachedFailurePolicy{
			executewithstorage.CachedFailuresAccepted,
			executewithstorage.CachedFailuresRerun,
		} {
			h := newHarness()
			require.NoError(t, h.cache.UpdateActionResult(
				ctx,
				platformPrivateKey.PublicKey(),
				&executewithstorage.Action[object.LocalReference]{
					Reference: &actionReference,
					Encoders:  encoders,
					Type:      util.Must(protorecord.NewKey(messagetype_pb.NewType("foo", messagetype_pb.NewMessage("Action")))),
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					ExecutionTimeout: &durationpb.Duration{Seconds: 60},
				}.Build(),
				&notCompletedResultReference,
				/* exitCode = */ 0,
			))
			h.outcome = executewithstorage.ResultOutcomeSucceeded
			resultReference, executed := run(t, h, policy)
			require.Equal(t, &successResultReference, resultReference)
			require.True(t, executed)
			require.Equal(t, &successResultReference, getCached(t, h))
			require.Empty(t, h.flakes)
		}
	})

	t.Run("DifferentFailureKeepsFirst", func(t *testing.T) {
		// If the action is run again and fails differently
		// (e.g., because its logs contain times), nothing is
		// written. The failure that was stored first is kept,
		// and no flake is reported.
		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		run(t, h, executewithstorage.CachedFailuresRerun)
		h.otherFailure = true
		resultReference, executed := run(t, h, executewithstorage.CachedFailuresRerun)
		require.Equal(t, &otherFailureResultReference, resultReference)
		require.True(t, executed)
		require.Equal(t, &failureResultReference, getCached(t, h))
		require.Empty(t, h.flakes)
	})

	t.Run("RecordedFailureIsNotRead", func(t *testing.T) {
		// The exit code is stored in the entry, so that a
		// failure that is not returned does not need to be
		// read.
		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		run(t, h, executewithstorage.CachedFailuresRerun)
		h.preparations = 0
		run(t, h, executewithstorage.CachedFailuresRerun)
		// Only the result of running the action is prepared.
		require.Equal(t, 1, h.preparations)
	})

	t.Run("PoliciesShareEntries", func(t *testing.T) {
		// The policy is not part of the key of the cache, as
		// it is not sent to the worker. A failure stored by a
		// requester that accepts it is run again by one that
		// requests that, and vice versa.
		h := newHarness()
		h.outcome = executewithstorage.ResultOutcomeCommandFailed
		_, executed := run(t, h, executewithstorage.CachedFailuresAccepted)
		require.True(t, executed)
		_, executed = run(t, h, executewithstorage.CachedFailuresRerun)
		require.True(t, executed)
		_, executed = run(t, h, executewithstorage.CachedFailuresAccepted)
		require.False(t, executed)
	})
}
