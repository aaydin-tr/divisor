package proxy

import "syscall"

// Winsock's WSAEMFILE, WSAENOBUFS and WSAEADDRNOTAVAIL: divisor's own sockets or local ports ran out.
var localResourceExhaustionErrnos = []syscall.Errno{10024, 10055, 10049}
