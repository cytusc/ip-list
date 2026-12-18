package probebind

import (
	"golang.org/x/sys/unix"
	"net"
	"syscall"
)

func Socket(raw syscall.RawConn, iface net.Interface) error {
	var bindErr error
	err := raw.Control(func(fd uintptr) {
		bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface.Name)
	})
	if err != nil {
		return err
	}
	return bindErr
}
