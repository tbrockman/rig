package guestd

import (
	"os"

	"golang.org/x/sys/unix"
)

// setWinsize tells the terminal its size; zero means leave it. Through
// SyscallConn, which keeps the descriptor open while it is used: a resize
// can arrive as the command exits and the master is closed, and Fd would
// hand back a number the next open may have taken (and make the master
// blocking besides).
func setWinsize(master *os.File, rows, cols uint16) {
	if rows == 0 || cols == 0 {
		return
	}
	raw, err := master.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	})
}
