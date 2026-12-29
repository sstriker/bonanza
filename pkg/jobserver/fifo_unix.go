//go:build darwin || freebsd || linux

package jobserver

import (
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

// AddFIFO adds an action that obtains tokens through a FIFO that has
// already been created, running on a worker of a given size class. The
// function that is returned must be called exactly once, when the
// action has completed.
func (p *Pool) AddFIFO(path string, sizeClass uint32) (func(), error) {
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
	return p.addPipe(&fifo{file: file, conn: conn}, sizeClass), nil
}

// control runs a function against the file descriptor of the FIFO.
// Unlike File.Read() and File.Write(), this does not wait for a
// concurrent call to WaitReadable() to complete.
func (f *fifo) control(fn func(fd int) error) error {
	var err error
	if controlErr := f.conn.Control(func(fd uintptr) {
		err = fn(int(fd))
	}); controlErr != nil {
		return controlErr
	}
	return err
}

func (f *fifo) Unread() (int, error) {
	var count int
	err := f.control(func(fd int) (err error) {
		count, err = unix.IoctlGetInt(fd, ioctlUnread)
		return err
	})
	return count, err
}

func (f *fifo) TryTake(buffer []byte) (int, error) {
	var n int
	err := f.control(func(fd int) (err error) {
		n, err = unix.Read(fd, buffer)
		return err
	})
	if errors.Is(err, unix.EAGAIN) {
		return 0, nil
	}
	return max(n, 0), err
}

func (f *fifo) Put(tokens []byte) (int, error) {
	var n int
	err := f.control(func(fd int) (err error) {
		n, err = unix.Write(fd, tokens)
		return err
	})
	if errors.Is(err, unix.EAGAIN) {
		return 0, nil
	}
	return max(n, 0), err
}

func (f *fifo) WaitReadable(fn func() bool) error {
	return f.conn.Read(func(uintptr) bool { return fn() })
}

func (f *fifo) Close() error {
	return f.file.Close()
}
