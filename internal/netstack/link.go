package netstack

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Link returns the two ends of a guest's NIC: the stack's, and the file the
// VM's network device is attached to. Each datagram is one Ethernet frame.
func Link() (net.Conn, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("netstack: socketpair: %w", err)
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		// A frame travels as one datagram, and macOS allows a local one 2 KiB
		// unless the buffers are larger. Apple asks for a receive buffer
		// several times the send buffer.
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, 1<<20)
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 4<<20)
	}
	ours := os.NewFile(uintptr(fds[0]), "netstack")
	conn, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		unix.Close(fds[1])
		return nil, nil, fmt.Errorf("netstack: link: %w", err)
	}
	return conn, os.NewFile(uintptr(fds[1]), "guest-nic"), nil
}
