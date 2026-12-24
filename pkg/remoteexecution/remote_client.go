package remoteexecution

import (
	"context"
	"crypto/ecdh"
	"crypto/x509"
	"iter"
	"time"

	"bonanza.build/pkg/encryptedaction"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// Schedulers only retain operations that have no clients
	// attached for a limited amount of time (one minute for
	// bonanza_scheduler). There is no point in attempting to
	// reattach for much longer than that.
	reattachTimeout  = 90 * time.Second
	reattachInterval = time.Second
)

type remoteClient struct {
	executionClient        remoteexecution_pb.ExecutionClient
	clientPrivateKey       *ecdh.PrivateKey
	clientCertificateChain [][]byte
}

// NewRemoteClient creates a new remote execution client that uses a
// provided gRPC client and X.509 client key pair.
func NewRemoteClient(
	executionClient remoteexecution_pb.ExecutionClient,
	clientPrivateKey *ecdh.PrivateKey,
	clientCertificateChain [][]byte,
) Client[[]byte, []byte, []byte] {
	return &remoteClient{
		executionClient:        executionClient,
		clientPrivateKey:       clientPrivateKey,
		clientCertificateChain: clientCertificateChain,
	}
}

// RunAction encrypts an action and sends it to a scheduler to request
// its execution on a worker. An iterator is returned that yields the
// stage of execution and any execution events reported by the worker.
// Upon completion, the result is set.
//
// If the connection with the scheduler is lost while the action is
// queued or executing, attempts are made to reattach to it. This
// prevents short network outages from discarding the work performed by
// the worker.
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

	return func(yield func(ExecutionUpdate[[]byte]) bool) {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		defer cancel()
		var client grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse]
		client, err := c.executionClient.Execute(ctxWithCancel, remoteexecution_pb.ExecuteRequest_builder{
			Action: action,
			// TODO: Priority.
		}.Build())
		if err != nil {
			*errOut = err
			return
		}
		defer func() {
			cancel()
			for {
				if _, err := client.Recv(); err != nil {
					return
				}
			}
		}()

		operationName := ""
		eventEncoder := encryptedaction.NewEventEncoder(action, sharedSecret)
		for {
			response, err := client.Recv()
			if err != nil {
				if operationName == "" || status.Code(err) != codes.Unavailable {
					*errOut = err
					return
				}
				newClient, newResponse, ok := c.reattach(ctxWithCancel, operationName)
				if !ok {
					// Report why the connection was
					// lost, as that is more useful
					// than why reattaching failed.
					*errOut = err
					return
				}
				client, response = newClient, newResponse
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
			}
		}
	}
}

// reattach to an operation after the connection with the scheduler was
// lost. Upon success, it returns a new stream of responses, and the
// first response that was received through it.
func (c *remoteClient) reattach(ctx context.Context, operationName string) (grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse], *remoteexecution_pb.ExecuteResponse, bool) {
	deadline := time.Now().Add(reattachTimeout)
	for {
		client, err := c.executionClient.WaitExecution(ctx, remoteexecution_pb.WaitExecutionRequest_builder{
			Name: operationName,
		}.Build())
		if err == nil {
			var response *remoteexecution_pb.ExecuteResponse
			if response, err = client.Recv(); err == nil {
				return client, response, true
			}
		}
		if status.Code(err) != codes.Unavailable || time.Now().After(deadline) {
			return nil, nil, false
		}
		select {
		case <-ctx.Done():
			return nil, nil, false
		case <-time.After(reattachInterval):
		}
	}
}
