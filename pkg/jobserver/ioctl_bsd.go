//go:build darwin || freebsd

package jobserver

// ioctlUnread is FIONREAD, which is not provided by the unix package.
const ioctlUnread = 0x4004667f
