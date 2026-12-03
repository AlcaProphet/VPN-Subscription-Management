package restore

import (
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func samePeerUID(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var same bool
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		same = err == nil && cred.Uid == uint32(os.Geteuid())
	})
	return err == nil && same
}
