//go:build !windows

package servicelog

import (
	"errors"
	"syscall"
)

func nativeCause(err error) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return "address_in_use"
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return "address_unavailable"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network_unreachable"
	case errors.Is(err, syscall.ENOSPC):
		return "disk_full"
	case errors.Is(err, syscall.EDQUOT):
		return "disk_quota"
	case errors.Is(err, syscall.EROFS):
		return "read_only"
	case errors.Is(err, syscall.EBUSY):
		return "file_in_use"
	case errors.Is(err, syscall.ENOTDIR):
		return "invalid_directory"
	case errors.Is(err, syscall.EIO):
		return "file_io"
	case errors.Is(err, syscall.ENAMETOOLONG):
		return "path_too_long"
	case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE):
		return "handle_limit"
	default:
		return ""
	}
}
