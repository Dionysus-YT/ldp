package servicelog

import (
	"errors"

	"golang.org/x/sys/windows"
)

func nativeCause(err error) string {
	switch {
	case errors.Is(err, windows.WSAEADDRINUSE):
		return "address_in_use"
	case errors.Is(err, windows.WSAEADDRNOTAVAIL):
		return "address_unavailable"
	case errors.Is(err, windows.WSAEACCES):
		return "access_denied"
	case errors.Is(err, windows.WSAECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, windows.WSAECONNRESET):
		return "connection_reset"
	case errors.Is(err, windows.WSAENETUNREACH), errors.Is(err, windows.WSAEHOSTUNREACH):
		return "network_unreachable"
	case errors.Is(err, windows.ERROR_DISK_FULL), errors.Is(err, windows.ERROR_HANDLE_DISK_FULL):
		return "disk_full"
	case errors.Is(err, windows.ERROR_WRITE_PROTECT):
		return "read_only"
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION), errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return "file_in_use"
	case errors.Is(err, windows.ERROR_DIRECTORY):
		return "invalid_directory"
	case errors.Is(err, windows.ERROR_IO_DEVICE):
		return "file_io"
	case errors.Is(err, windows.ERROR_FILENAME_EXCED_RANGE):
		return "path_too_long"
	case errors.Is(err, windows.ERROR_TOO_MANY_OPEN_FILES):
		return "handle_limit"
	default:
		return ""
	}
}
