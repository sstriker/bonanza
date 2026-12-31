package remoteexecution

import (
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"

	"google.golang.org/grpc/status"
)

// IsWorkerDisappeared returns true if an action failed because the
// worker executing it disappeared. Executing the action again may
// succeed.
func IsWorkerDisappeared(err error) bool {
	for _, detail := range status.Convert(err).Details() {
		if _, ok := detail.(*remoteexecution_pb.WorkerDisappeared); ok {
			return true
		}
	}
	return false
}
