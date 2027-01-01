package remoteexecution

import (
	"context"
	"crypto/ecdh"
	"crypto/x509"
	"io"
	"iter"
	"time"

	"bonanza.build/pkg/encryptedaction"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// retryInterval is the amount of time to wait before retrying an action.
// This prevents the scheduler from being called in a tight loop if
// attempts fail instantly.
const retryInterval = time.Second

type remoteClient struct {
	executionClient        remoteexecution_pb.ExecutionClient
	clientPrivateKey       *ecdh.PrivateKey
	clientCertificateChain [][]byte
	clock                  clock.Clock
	retryDuration          time.Duration
}

// NewRemoteClient creates a new remote execution client that uses a
// provided gRPC client and X.509 client key pair.
//
// Actions that fail due to an infrastructure error are retried, until an
// attempt fails after the scheduler has been unreachable for the
// provided amount of time, or after this amount of time has passed since
// the scheduler first reported that running the action failed.
func NewRemoteClient(
	executionClient remoteexecution_pb.ExecutionClient,
	clientPrivateKey *ecdh.PrivateKey,
	clientCertificateChain [][]byte,
	clock clock.Clock,
	retryDuration time.Duration,
) Client[[]byte, []byte, []byte] {
	return &remoteClient{
		executionClient:        executionClient,
		clientPrivateKey:       clientPrivateKey,
		clientCertificateChain: clientCertificateChain,
		clock:                  clock,
		retryDuration:          retryDuration,
	}
}

// RunAction encrypts an action and sends it to a scheduler to request
// its execution on a worker. An iterator is returned that yields the
// stage of execution and any execution events reported by the worker.
// Upon completion, the result is set.
//
// Every time an attempt to run the action fails and is going to be
// retried, an update is yielded that contains the error. If the
// connection with the scheduler is lost, the client reattaches to the
// action, so that the work performed by the worker is not discarded. As
// the scheduler reports the last execution event to clients that
// reattach, an event may be yielded more than once.
func (c *remoteClient) RunAction(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, actionPlaintext []byte, actionAdditionalData *encryptedaction_pb.Action_AdditionalData, result *[]byte, errOut *error) iter.Seq[ExecutionUpdate[[]byte]] {
	marshaledPlatformECDHPublicKey, err := x509.MarshalPKIXPublicKey(platformECDHPublicKey)
	if err != nil {
		*errOut = util.StatusWrapfWithCode(err, codes.InvalidArgument, "Failed to obtain marshal platform ECDH public key")
		return func(func(ExecutionUpdate[[]byte]) bool) {}
	}

	// Compute shared secret for encrypting the action.
	sharedSecret, err := c.clientPrivateKey.ECDH(platformECDHPublicKey)
	if err != nil {
		*errOut = util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to obtain shared secret")
		return func(func(ExecutionUpdate[[]byte]) bool) {}
	}

	// Encrypt the action.
	action := encryptedaction_pb.Action_builder{
		PlatformPkixPublicKey:  marshaledPlatformECDHPublicKey,
		ClientCertificateChain: c.clientCertificateChain,
		AdditionalData:         actionAdditionalData,
	}.Build()
	if err := encryptedaction.ActionSetCiphertext(action, sharedSecret, actionPlaintext); err != nil {
		*errOut = err
		return func(func(ExecutionUpdate[[]byte]) bool) {}
	}

	executeRequest := remoteexecution_pb.ExecuteRequest_builder{
		Action: action,
		// TODO: Priority.
	}.Build()
	eventEncoder := encryptedaction.NewEventEncoder(action, sharedSecret)
	return func(yield func(ExecutionUpdate[[]byte]) bool) {
		// Time at which the scheduler could no longer be
		// reached, and time at which it first reported that
		// running the action failed. Zero if not applicable.
		var schedulerUnavailableSince, actionFailingSince time.Time
		operationName := ""
		for {
			var schedulerErr error
			var failingSince *time.Time
			for response, err := range c.attach(ctx, executeRequest, operationName) {
				if err != nil {
					schedulerErr = err
					failingSince = &schedulerUnavailableSince
					break
				}
				schedulerUnavailableSince = time.Time{}
				operationName = response.GetName()

				switch response.WhichStage() {
				case remoteexecution_pb.ExecuteResponse_Queued_case:
					if !yield(ExecutionUpdate[[]byte]{Stage: ExecutionStageQueued}) {
						*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
						return
					}
				case remoteexecution_pb.ExecuteResponse_Executing_case:
					// If the worker has posted an execution
					// event, unmarshal it and yield it to
					// the caller.
					update := ExecutionUpdate[[]byte]{Stage: ExecutionStageExecuting}
					if lastEventMessage := response.GetExecuting().GetLastEvent(); lastEventMessage != nil {
						lastEvent, err := eventEncoder.DecodeEvent(lastEventMessage, false)
						if err != nil {
							*errOut = util.StatusWrapWithCode(err, codes.Internal, "Failed to decrypt last event")
							return
						}
						update.Event = lastEvent
						update.HasEvent = true
					}
					if !yield(update) {
						*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
						return
					}
				case remoteexecution_pb.ExecuteResponse_Completed_case:
					// Action has completed. Unmarshal and
					// return the completion event.
					completionEventMessage := response.GetCompleted().GetCompletionEvent()
					if completionEventMessage == nil {
						*errOut = status.Error(codes.Internal, "Action completed, but no completion event was returned")
						return
					}

					completionEvent, err := eventEncoder.DecodeEvent(completionEventMessage, true)
					if err != nil {
						*errOut = util.StatusWrapWithCode(err, codes.Internal, "Failed to decrypt completion event")
						return
					}
					*result = completionEvent
					*errOut = nil
					return
				case remoteexecution_pb.ExecuteResponse_Failed_case:
					// The scheduler was unable to obtain a
					// completion event from a worker.
					schedulerErr = status.ErrorProto(response.GetFailed())
					if schedulerErr == nil {
						*errOut = status.Error(codes.Internal, "Action failed, but no error was returned")
						return
					}
					failingSince = &actionFailingSince
					operationName = ""
				}
				if schedulerErr != nil {
					break
				}
			}
			if schedulerErr == nil {
				*errOut = status.Error(codes.Internal, "Scheduler closed the stream before the action completed")
				return
			}

			if operationName != "" && status.Code(schedulerErr) == codes.NotFound {
				// The scheduler restarted, or discarded
				// the operation because no client waited
				// for it. Submit the action again, which
				// may cause it to be executed once more.
				schedulerUnavailableSince = time.Time{}
				operationName = ""
			} else {
				// Retry infrastructure errors for a
				// limited amount of time.
				if !util.IsInfrastructureError(schedulerErr) {
					*errOut = schedulerErr
					return
				}
				now := c.clock.Now()
				if failingSince.IsZero() {
					*failingSince = now
				}
				if now.Sub(*failingSince) >= c.retryDuration {
					*errOut = schedulerErr
					return
				}
				if !yield(ExecutionUpdate[[]byte]{
					Stage:        ExecutionStageQueued,
					SchedulerErr: schedulerErr,
				}) {
					*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
					return
				}
			}
			timer, timerChannel := c.clock.NewTimer(retryInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				*errOut = util.StatusFromContext(ctx)
				return
			case <-timerChannel:
			}
		}
	}
}

// attach to an action. If the scheduler has named an operation for it,
// this is done by waiting for that operation. Otherwise, the action is
// submitted. The scheduler deduplicates it against any task that was
// created by an earlier attempt and has not completed yet.
//
// The responses returned by the scheduler are yielded, followed by the
// error with which the stream terminated, if any.
func (c *remoteClient) attach(ctx context.Context, executeRequest *remoteexecution_pb.ExecuteRequest, operationName string) iter.Seq2[*remoteexecution_pb.ExecuteResponse, error] {
	return func(yield func(*remoteexecution_pb.ExecuteResponse, error) bool) {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		defer cancel()
		var client remoteexecution_pb.Execution_ExecuteClient
		var err error
		if operationName == "" {
			client, err = c.executionClient.Execute(ctxWithCancel, executeRequest)
		} else {
			client, err = c.executionClient.WaitExecution(ctxWithCancel, remoteexecution_pb.WaitExecutionRequest_builder{
				Name: operationName,
			}.Build())
		}
		if err != nil {
			yield(nil, err)
			return
		}
		for {
			response, err := client.Recv()
			if err != nil {
				if err != io.EOF {
					yield(nil, err)
				}
				return
			}
			if !yield(response, nil) {
				cancel()
				for {
					if _, err := client.Recv(); err != nil {
						return
					}
				}
			}
		}
	}
}
