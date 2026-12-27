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

const (
	// Schedulers only retain operations that have no clients
	// attached for a limited amount of time (a minute by default).
	// After that, actions need to be submitted again. Attempts to
	// reach the scheduler are made for somewhat longer than that.
	reattachTimeout  = 90 * time.Second
	reattachInterval = time.Second
)

type remoteClient struct {
	executionClient        remoteexecution_pb.ExecutionClient
	clientPrivateKey       *ecdh.PrivateKey
	clientCertificateChain [][]byte
	clock                  clock.Clock
}

// NewRemoteClient creates a new remote execution client that uses a
// provided gRPC client and X.509 client key pair.
func NewRemoteClient(
	executionClient remoteexecution_pb.ExecutionClient,
	clientPrivateKey *ecdh.PrivateKey,
	clientCertificateChain [][]byte,
	clock clock.Clock,
) Client[[]byte, []byte, []byte] {
	return &remoteClient{
		executionClient:        executionClient,
		clientPrivateKey:       clientPrivateKey,
		clientCertificateChain: clientCertificateChain,
		clock:                  clock,
	}
}

// RunAction encrypts an action and sends it to a scheduler to request
// its execution on a worker. An iterator is returned that yields the
// stage of execution and any execution events reported by the worker.
// Upon completion, the result is set.
//
// If the scheduler is unavailable, attempts are made to reattach to
// the action. This prevents short network outages from discarding the
// work performed by the worker, or from failing actions that are
// submitted during the outage. As the scheduler reports the last
// execution event to clients that reattach, an event may be yielded
// more than once.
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
	return func(yield func(ExecutionUpdate[[]byte]) bool) {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		defer cancel()
		operationName := ""
		client, response, err := c.attach(ctxWithCancel, executeRequest, operationName)
		defer func() {
			cancel()
			if client != nil {
				for {
					if _, err := client.Recv(); err != nil {
						return
					}
				}
			}
		}()

		eventEncoder := encryptedaction.NewEventEncoder(action, sharedSecret)
		for {
			if err != nil {
				if err == io.EOF {
					err = status.Error(codes.Internal, "Scheduler closed the stream before the action completed")
				}
				if status.Code(err) != codes.Unavailable {
					*errOut = err
					return
				}
				if !yield(ExecutionUpdate[[]byte]{Stage: ExecutionStageSchedulerUnavailable}) {
					*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
					return
				}
				client, response, err = c.reattach(ctxWithCancel, executeRequest, operationName, err)
				if err != nil {
					*errOut = err
					return
				}
			}
			operationName = response.GetName()

			switch response.WhichStage() {
			case remoteexecution_pb.ExecuteResponse_Queued_case:
				if !yield(ExecutionUpdate[[]byte]{Stage: ExecutionStageQueued}) {
					*errOut = status.Error(codes.Canceled, "Caller canceled iteration of execution updates")
					return
				}
			case remoteexecution_pb.ExecuteResponse_Executing_case:
				// If the worker has posted an execution
				// event, unmarshal it and yield it to the
				// caller.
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
				if err := status.ErrorProto(response.GetFailed()); err != nil {
					*errOut = err
				} else {
					*errOut = status.Error(codes.Internal, "Action failed, but no error was returned")
				}
				return
			default:
				*errOut = status.Error(codes.Internal, "Scheduler sent a response with an unknown stage")
				return
			}
			response, err = client.Recv()
		}
	}
}

// attach to the operation of an action, returning a stream of
// responses and the first response that was received through it. If
// the scheduler has not named the operation yet, the action is
// submitted through Execute(). The scheduler deduplicates it against
// any task that was created by an earlier attempt. Otherwise,
// WaitExecution() is called.
func (c *remoteClient) attach(ctx context.Context, executeRequest *remoteexecution_pb.ExecuteRequest, operationName string) (remoteexecution_pb.Execution_ExecuteClient, *remoteexecution_pb.ExecuteResponse, error) {
	var client remoteexecution_pb.Execution_ExecuteClient
	var err error
	if operationName == "" {
		client, err = c.executionClient.Execute(ctx, executeRequest)
	} else {
		client, err = c.executionClient.WaitExecution(ctx, remoteexecution_pb.WaitExecutionRequest_builder{
			Name: operationName,
		}.Build())
	}
	if err != nil {
		return nil, nil, err
	}
	response, err := client.Recv()
	if err != nil {
		return nil, nil, err
	}
	return client, response, nil
}

// reattach to an operation after the connection with the scheduler was
// lost with error errLost. Upon success, it returns a new stream of
// responses, and the first response that was received through it. If
// the scheduler no longer has the operation, the action is submitted
// again. Upon failure, it returns errLost, as why the connection was
// lost is more useful than why reattaching failed. If ctx is canceled,
// the error of ctx is returned instead.
func (c *remoteClient) reattach(ctx context.Context, executeRequest *remoteexecution_pb.ExecuteRequest, operationName string, errLost error) (remoteexecution_pb.Execution_ExecuteClient, *remoteexecution_pb.ExecuteResponse, error) {
	deadline := c.clock.Now().Add(reattachTimeout)
	for {
		client, response, err := c.attach(ctx, executeRequest, operationName)
		if err == nil {
			return client, response, nil
		}
		if ctx.Err() != nil {
			return nil, nil, util.StatusFromContext(ctx)
		}
		if status.Code(err) == codes.NotFound && operationName != "" {
			// The scheduler restarted, or discarded the
			// operation because no client waited for it.
			// The action may be executed once more.
			operationName = ""
			continue
		}
		if status.Code(err) != codes.Unavailable || !c.clock.Now().Before(deadline) {
			return nil, nil, errLost
		}
		timer, timerChannel := c.clock.NewTimer(reattachInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, util.StatusFromContext(ctx)
		case <-timerChannel:
		}
	}
}
