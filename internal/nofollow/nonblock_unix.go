//go:build !windows

package nofollow

import "syscall"

// NonBlock is the open flag that keeps an open of a named pipe from waiting
// for its other end.
const NonBlock = syscall.O_NONBLOCK
