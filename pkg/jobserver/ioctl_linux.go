package jobserver

import (
	"golang.org/x/sys/unix"
)

// ioctlUnread is FIONREAD, which goes by another name on Linux.
const ioctlUnread = unix.TIOCINQ
