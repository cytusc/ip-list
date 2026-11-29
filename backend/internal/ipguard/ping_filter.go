package ipguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// ASN 地区批次先用一次轻量 ICMP 探测定位整段无响应的 /24。整段无响应的
// 段进入黑名单并跳过；部分响应的 /24 仍对全部地址做 gRPC 探测，因为主机
// 屏蔽 ICMP 并不代表代理端口不可用。
const asnPingTimeout = time.Second

type pingResponder interface {
	ping(ctx context.Context, ip netip.Addr, timeout time.Duration) bool
	close() error
}

// icmpPinger 在同一个 ICMP socket 上并发发送 echo，用唯一 payload 匹配
// 回复。Linux 非 root 进程在有 ping_group_range 时使用 udp4；否则回退到
// 需要 root/CAP_NET_RAW 的原始 ICMP socket。
type icmpPinger struct {
	conn     *icmp.PacketConn
	datagram bool
	nonce    [4]byte
	seq      atomic.Uint32
	mu       sync.Mutex
	waiter   map[string]chan struct{}
	closed   atomic.Bool
}

func newICMPPinger() (*icmpPinger, error) {
	conn, udpErr := icmp.ListenPacket("udp4", "0.0.0.0")
	datagram := udpErr == nil
	if udpErr != nil {
		conn, udpErr = icmp.ListenPacket("ip4:icmp", "0.0.0.0")
	}
	if udpErr != nil {
		return nil, fmt.Errorf("无法创建 ICMP socket: %w", udpErr)
	}
	p := &icmpPinger{conn: conn, datagram: datagram, waiter: map[string]chan struct{}{}}
	if _, err := rand.Read(p.nonce[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("生成 ICMP 标识失败: %w", err)
	}
	go p.readLoop()
	return p, nil
}

func (p *icmpPinger) readLoop() {
	buf := make([]byte, 2048)
	for {
		n, _, err := p.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		msg, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		echo, ok := msg.Body.(*icmp.Echo)
		if !ok || len(echo.Data) == 0 {
			continue
		}
		p.mu.Lock()
		ch := p.waiter[string(echo.Data)]
		p.mu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func (p *icmpPinger) nextToken() string {
	seq := p.seq.Add(1)
	return hex.EncodeToString(p.nonce[:]) + fmt.Sprintf("%08x", seq)
}

func (p *icmpPinger) ping(ctx context.Context, ip netip.Addr, timeout time.Duration) bool {
	if p.closed.Load() || !ip.Is4() {
		return false
	}
	token := p.nextToken()
	ch := make(chan struct{}, 1)
	p.mu.Lock()
	p.waiter[token] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiter, token)
		p.mu.Unlock()
	}()

	seq := int(p.seq.Load() & 0xffff)
	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Code: 0,
		Body: &icmp.Echo{ID: seq, Seq: seq, Data: []byte(token)},
	}
	payload, err := msg.Marshal(nil)
	if err != nil {
		return false
	}
	dst := net.Addr(&net.IPAddr{IP: net.IP(ip.AsSlice())})
	if p.datagram {
		// Linux 非特权 ICMP socket 由 UDP 层发送，目标必须是 UDPAddr；
		// 原始 socket 则使用 IPAddr。
		dst = &net.UDPAddr{IP: net.IP(ip.AsSlice())}
	}
	if _, err = p.conn.WriteTo(payload, dst); err != nil {
		return false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (p *icmpPinger) close() error {
	p.closed.Store(true)
	return p.conn.Close()
}

func pingFilterIPs(ctx context.Context, ips []netip.Addr, timeout time.Duration, concurrency int) ([]netip.Addr, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	pinger, err := newICMPPinger()
	if err != nil {
		return nil, err
	}
	defer func() { _ = pinger.close() }()
	return filterPingResponses(ctx, ips, timeout, concurrency, pinger), nil
}

// filterPingResponses 是 ping 预筛的并发部分，单独抽出来便于用假 responder
// 做确定性测试。
func filterPingResponses(ctx context.Context, ips []netip.Addr, timeout time.Duration, concurrency int, responder pingResponder) []netip.Addr {
	if len(ips) == 0 {
		return nil
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(ips) {
		concurrency = len(ips)
	}
	if concurrency > defaultNodeScanConcurrency {
		concurrency = defaultNodeScanConcurrency
	}
	jobs := make(chan netip.Addr)
	passed := make(chan netip.Addr, len(ips))
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if ctx.Err() != nil {
					return
				}
				if responder.ping(ctx, ip, timeout) {
					select {
					case passed <- ip:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, ip := range ips {
			select {
			case jobs <- ip:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(passed)
	}()

	out := make([]netip.Addr, 0, len(ips))
	for ip := range passed {
		out = append(out, ip)
	}
	return out
}
