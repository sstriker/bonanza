package grpc

import (
	"bonanza.build/pkg/storage/object"
)

// GetUploaderOperationCounts returns the number of operations of an
// uploader created by NewUploader() that are queued, and the number of
// operations for which no result has been received yet, including the
// ones that are queued.
func GetUploaderOperationCounts(u object.Uploader[object.GlobalReference, []byte]) (queued, pending int) {
	uu := u.(*uploader)
	uu.lock.Lock()
	defer uu.lock.Unlock()
	for _, s := range uu.streams {
		queued += len(s.queue)
		pending += len(s.queue) + len(s.pending)
	}
	return queued, pending
}
