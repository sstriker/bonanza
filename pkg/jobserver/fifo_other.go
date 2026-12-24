//go:build !(darwin || freebsd || linux)

package jobserver

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AddFIFO makes slots of the pool available to an action through a FIFO.
// This is not supported on this platform.
func (p *Pool) AddFIFO(path string) (func(), error) {
	return nil, status.Error(codes.Unimplemented, "Jobservers are not supported on this platform")
}
