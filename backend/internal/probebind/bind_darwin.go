package probebind

import (
	"golang.org/x/sys/unix"
	"net"
	"syscall"
)

func Socket(raw syscall.RawConn, iface net.Interface) error {
	var bindErr error
	err := raw.Control(func(fd uintptr) {
		bindErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, iface.Index)
	})
	if err != nil {
		return err
	}
	return bindErr
}
