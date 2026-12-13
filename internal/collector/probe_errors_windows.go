package collector

import "golang.org/x/sys/windows"

// Winsock uses different error codes from the Windows IP Helper API.
var probeResourceErrors = [...]error{
	windows.WSAEMFILE, windows.WSAENOBUFS,
	windows.ERROR_TOO_MANY_OPEN_FILES, windows.ERROR_NOT_ENOUGH_MEMORY,
	windows.ERROR_OUTOFMEMORY, windows.ERROR_NO_SYSTEM_RESOURCES,
}
