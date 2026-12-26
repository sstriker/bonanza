package virtual_test

import (
	"context"
	"sync"
	"testing"
	"time"

	model_filesystem_virtual "bonanza.build/pkg/model/filesystem/virtual"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeDirectoryHandle records the names for which removal notifications
// were sent, together with whether a concurrent AddChild() call had
// already returned at that point.
type fakeDirectoryHandle struct {
	virtual.StatefulHandleAllocation
	virtual.StatefulDirectoryHandle

	lock          sync.Mutex
	notifications []string
	addReturned   bool
}

func (h *fakeDirectoryHandle) AsStatefulDirectory(directory virtual.Directory) virtual.StatefulDirectoryHandle {
	return h
}

func (h *fakeDirectoryHandle) NotifyRemoval(name path.Component) {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.addReturned {
		h.notifications = append(h.notifications, name.String()+" after add returned")
	} else {
		h.notifications = append(h.notifications, name.String())
	}
}

func (h *fakeDirectoryHandle) setAddReturned() {
	h.lock.Lock()
	h.addReturned = true
	h.lock.Unlock()
}

func (h *fakeDirectoryHandle) getNotifications() []string {
	h.lock.Lock()
	defer h.lock.Unlock()
	return append([]string(nil), h.notifications...)
}

// blockingDirectoryHandle lets the next call to NotifyRemoval() block
// until it is released, so that other calls can be made while the
// kernel is being notified.
type blockingDirectoryHandle struct {
	virtual.StatefulHandleAllocation
	virtual.StatefulDirectoryHandle

	lock    sync.Mutex
	release chan struct{}
	entered chan struct{}
}

func (h *blockingDirectoryHandle) AsStatefulDirectory(directory virtual.Directory) virtual.StatefulDirectoryHandle {
	return h
}

func (h *blockingDirectoryHandle) blockNextNotification() (entered, release chan struct{}) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.entered = make(chan struct{})
	h.release = make(chan struct{})
	return h.entered, h.release
}

func (h *blockingDirectoryHandle) NotifyRemoval(name path.Component) {
	h.lock.Lock()
	entered, release := h.entered, h.release
	h.entered, h.release = nil, nil
	h.lock.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
}

func TestWorkerTopLevelDirectory(t *testing.T) {
	ctx := context.Background()
	name := path.MustNewComponent("c6add83b-eeae-4755-9dde-68ad80fed342")

	t.Run("AddChildInvalidates", func(t *testing.T) {
		// Adding a child must discard anything the kernel has
		// cached for the name, including negative entries.
		h := &fakeDirectoryHandle{}
		d := model_filesystem_virtual.NewWorkerTopLevelDirectory(h)
		require.NoError(t, d.AddChild(ctx, name, virtual.DirectoryChild{}))
		require.Equal(t, []string{name.String()}, h.getNotifications())
	})

	t.Run("RemoveChildInvalidatesBeforeReuse", func(t *testing.T) {
		// When an action waits to reuse a stable name, the
		// entry of the previous directory must be invalidated
		// before the waiting AddChild() returns. Otherwise the
		// next action may see the previous directory's contents.
		h := &fakeDirectoryHandle{}
		d := model_filesystem_virtual.NewWorkerTopLevelDirectory(h)
		require.NoError(t, d.AddChild(ctx, name, virtual.DirectoryChild{}))

		added := make(chan error, 1)
		go func() {
			err := d.AddChild(ctx, name, virtual.DirectoryChild{})
			h.setAddReturned()
			added <- err
		}()

		d.RemoveChild(name)
		require.NoError(t, <-added)

		notifications := h.getNotifications()
		require.Len(t, notifications, 3)
		require.Equal(t, name.String(), notifications[0], "AddChild")
		require.Equal(t, name.String(), notifications[1], "RemoveChild must notify before the waiting AddChild returns")
	})

	t.Run("AddChildWaitsForRemovalNotification", func(t *testing.T) {
		// An AddChild() call made after RemoveChild() has removed
		// the name, but before the kernel has been notified, must
		// wait for the notification to complete. Otherwise the
		// kernel may still show the previous directory.
		h := &blockingDirectoryHandle{}
		d := model_filesystem_virtual.NewWorkerTopLevelDirectory(h)
		require.NoError(t, d.AddChild(ctx, name, virtual.DirectoryChild{}))

		entered, release := h.blockNextNotification()
		removed := make(chan struct{})
		go func() {
			d.RemoveChild(name)
			close(removed)
		}()
		<-entered

		added := make(chan error, 1)
		go func() {
			added <- d.AddChild(ctx, name, virtual.DirectoryChild{})
		}()
		select {
		case <-added:
			t.Fatal("AddChild() returned before the kernel was notified of the removal")
		case <-time.After(100 * time.Millisecond):
		}

		close(release)
		<-removed
		require.NoError(t, <-added)
	})

	t.Run("AddChildCanceledWhileWaiting", func(t *testing.T) {
		// Actions that are canceled while waiting for a name to
		// become available must not keep waiting, nor claim the
		// name afterwards.
		d := model_filesystem_virtual.NewWorkerTopLevelDirectory(&fakeDirectoryHandle{})
		require.NoError(t, d.AddChild(ctx, name, virtual.DirectoryChild{}))

		canceledCtx, cancel := context.WithCancel(ctx)
		added := make(chan error, 1)
		go func() {
			added <- d.AddChild(canceledCtx, name, virtual.DirectoryChild{})
		}()
		cancel()
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), <-added)

		d.RemoveChild(name)
		require.NoError(t, d.AddChild(ctx, name, virtual.DirectoryChild{}))
	})
}
