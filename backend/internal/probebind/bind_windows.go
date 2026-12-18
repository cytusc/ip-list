package probebind

import (
	"encoding/binary"
	"golang.org/x/sys/windows"
	"net"
	"syscall"
)

func Socket(raw syscall.RawConn, iface net.Interface) error {
	var bindErr error
	err := raw.Control(func(fd uintptr) {
		var index [4]byte
		binary.BigEndian.PutUint32(index[:], uint32(iface.Index))
		bindErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, 31, int(binary.NativeEndian.Uint32(index[:])))
	})
	if err != nil {
		return err
	}
	return bindErr
}
