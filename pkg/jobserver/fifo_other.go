//go:build !(darwin || freebsd || linux)

package jobserver

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AddFIFO adds an action that obtains tokens through a FIFO. This is not
// supported on this platform.
func (*Pool) AddFIFO(path string, sizeClass uint32) (func(), error) {
	return nil, status.Error(codes.Unimplemented, "Jobservers are not supported on this platform")
}
