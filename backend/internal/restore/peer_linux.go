package restore

import (
	"net"
	"os"
	"syscall"
)

func samePeerUID(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var same bool
	err = raw.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		same = err == nil && cred.Uid == uint32(os.Geteuid())
	})
	return err == nil && same
}
