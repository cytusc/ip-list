package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	icmpDLL      = windows.NewLazySystemDLL("iphlpapi.dll")
	icmpCreate   = icmpDLL.NewProc("IcmpCreateFile")
	icmpClose    = icmpDLL.NewProc("IcmpCloseHandle")
	icmpSendEcho = icmpDLL.NewProc("IcmpSendEcho2Ex")
)

// Use the Windows ICMP service, as system ping does, instead of receiving echo
// replies through a raw Winsock socket (which has different firewall behavior).
// Always specify the selected physical interface's source address.
func windowsPing(ip netip.Addr, timeout time.Duration, name string) (float64, bool, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, false, fmt.Errorf("读取出口网卡 %s：%w", name, err)
	}
	source, err := netip.ParseAddr(interfaceAddress(*iface))
	if err != nil {
		return 0, false, fmt.Errorf("出口网卡 %s 没有 IPv4 源地址", name)
	}
	return windowsICMPEcho(ip, source, timeout, name)
}

func windowsICMPEcho(ip, source netip.Addr, timeout time.Duration, name string) (float64, bool, error) {
	if !ip.Is4() || !source.Is4() {
		return 0, false, fmt.Errorf("仅支持 IPv4")
	}
	for _, proc := range []*windows.LazyProc{icmpCreate, icmpSendEcho, icmpClose} {
		if err := proc.Find(); err != nil {
			return 0, false, fmt.Errorf("加载 Windows ICMP API：%w", err)
		}
	}
	handle, _, callErr := icmpCreate.Call()
	if handle == ^uintptr(0) || handle == 0 {
		return 0, false, fmt.Errorf("创建 Windows ICMP 句柄：%w", callErr)
	}
	defer icmpClose.Call(handle)
	request := []byte("ip-list-physical-icmp")
	// uint64 backing storage ensures native structure alignment on amd64/arm64.
	storage := make([]uint64, 512)
	reply := unsafe.Slice((*byte)(unsafe.Pointer(&storage[0])), len(storage)*8)
	src, dst := source.As4(), ip.As4()
	count, _, callErr := icmpSendEcho.Call(handle, 0, 0, 0,
		uintptr(binary.LittleEndian.Uint32(src[:])), uintptr(binary.LittleEndian.Uint32(dst[:])),
		uintptr(unsafe.Pointer(&request[0])), uintptr(len(request)), 0,
		uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), uintptr(max(1, timeout.Milliseconds())))
	runtime.KeepAlive(request)
	runtime.KeepAlive(storage)
	if count == 0 {
		if code, ok := callErr.(syscall.Errno); ok && icmpRemoteFailure(uint32(code)) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("Windows ICMP 请求失败（网卡 %s，源地址 %s）：%w", name, source, callErr)
	}
	return parseWindowsICMPReply(reply, ip)
}
