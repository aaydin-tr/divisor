package proxy

import "syscall"

// Winsock's WSAEMFILE, WSAENOBUFS, WSAEADDRNOTAVAIL and WSAEADDRINUSE (how Windows reports its local ports ran out):
// divisor's own sockets or local ports ran out.
var localResourceExhaustionErrnos = []syscall.Errno{10024, 10055, 10049, 10048}
