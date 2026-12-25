//go:build darwin || freebsd || linux

package jobserver

import (
	"bytes"
	"errors"
	"os"
	"syscall"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sys/unix"
)

type fifo struct {
	file *os.File
	conn syscall.RawConn
}

// AddFIFO makes slots of the pool available to an action through a FIFO
// that has already been created. The function that is returned must be
// called when the action completes.
func (p *Pool) AddFIFO(path string) (func(), error) {
	// Opening the FIFO for both reading and writing ensures that
	// this doesn't wait for the action to open it. It also prevents
	// tokens from being discarded if the action closes it.
	file, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to open jobserver FIFO")
	}
	conn, err := file.SyscallConn()
	if err != nil {
		file.Close()
		return nil, util.StatusWrap(err, "Failed to access file descriptor of jobserver FIFO")
	}
	return p.add(&fifo{file: file, conn: conn}), nil
}

func (f *fifo) Unread() (int, error) {
	var count int
	var err error
	if controlErr := f.conn.Control(func(fd uintptr) {
		count, err = unix.IoctlGetInt(int(fd), ioctlUnread)
	}); controlErr != nil {
		return 0, controlErr
	}
	return count, err
}

func (f *fifo) TryTake(count int) (int, error) {
	// Don't call File.Read(), as that would block if another
	// goroutine is calling WaitTake().
	var n int
	var err error
	if controlErr := f.conn.Control(func(fd uintptr) {
		n, err = unix.Read(int(fd), make([]byte, count))
	}); controlErr != nil {
		return 0, controlErr
	}
	if err != nil {
		if errors.Is(err, unix.EAGAIN) {
			return 0, nil
		}
		return 0, err
	}
	return n, nil
}

func (f *fifo) WaitTake() error {
	// On platforms where Go is not able to wait for FIFOs to become
	// readable, this returns EAGAIN. We then attempt this again when
	// tokens are redistributed.
	var token [1]byte
	_, err := f.file.Read(token[:])
	return err
}

func (f *fifo) Put(count int) (int, error) {
	// Don't call File.Write(), as that would block if the action
	// managed to fill up the FIFO.
	var n int
	var err error
	if controlErr := f.conn.Control(func(fd uintptr) {
		n, err = unix.Write(int(fd), bytes.Repeat([]byte{'+'}, count))
	}); controlErr != nil {
		return 0, controlErr
	}
	return max(n, 0), err
}

func (f *fifo) Close() error {
	return f.file.Close()
}
