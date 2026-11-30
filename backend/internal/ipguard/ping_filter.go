package ipguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sync/errgroup"
)

// ASN 地区批次先用一次轻量 ICMP 探测定位整段无响应的 /24。整段无响应的
// 段仅在本轮预筛时跳过；部分响应的 /24 仍对全部地址做 gRPC 探测，因为主机
// 屏蔽 ICMP 并不代表代理端口不可用。
const asnPingTimeout = time.Second

type pingResponder interface {
	ping(ctx context.Context, ip netip.Addr, timeout time.Duration) (bool, error)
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
	readDone chan struct{}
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
	p := &icmpPinger{conn: conn, datagram: datagram, waiter: map[string]chan struct{}{}, readDone: make(chan struct{})}
	if _, err := rand.Read(p.nonce[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("生成 ICMP 标识失败: %w", err)
	}
	go p.readLoop()
	return p, nil
}

func (p *icmpPinger) readLoop() {
	defer close(p.readDone)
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

func (p *icmpPinger) ping(ctx context.Context, ip netip.Addr, timeout time.Duration) (bool, error) {
	if !ip.Is4() {
		return false, nil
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
		return false, err
	}
	dst := net.Addr(&net.IPAddr{IP: net.IP(ip.AsSlice())})
	if p.datagram {
		// Linux 非特权 ICMP socket 由 UDP 层发送，目标必须是 UDPAddr；
		// 原始 socket 则使用 IPAddr。
		dst = &net.UDPAddr{IP: net.IP(ip.AsSlice())}
	}
	if _, err = p.conn.WriteTo(payload, dst); err != nil {
		return false, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true, nil
	case <-timer.C:
		return false, nil
	case <-p.readDone:
		return false, errors.New("ICMP 接收已中断")
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func pingFilterIPs(ctx context.Context, ips []netip.Addr, timeout time.Duration, concurrency int) ([]netip.Addr, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	pinger, err := newICMPPinger()
	if err != nil {
		return nil, err
	}
	defer pinger.conn.Close()
	return filterPingResponses(ctx, ips, timeout, concurrency, pinger)
}

// filterPingResponses 是 ping 预筛的并发部分，单独抽出来便于用假 responder
// 做确定性测试。
func filterPingResponses(ctx context.Context, ips []netip.Addr, timeout time.Duration, concurrency int, responder pingResponder) ([]netip.Addr, error) {
	if len(ips) == 0 {
		return nil, nil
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
	group, ctx := errgroup.WithContext(ctx)
	for i := 0; i < concurrency; i++ {
		group.Go(func() error {
			for ip := range jobs {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				ok, err := responder.ping(ctx, ip, timeout)
				if err != nil {
					return err
				}
				if ok {
					passed <- ip
				}
			}
			return nil
		})
	}
	group.Go(func() error {
		defer close(jobs)
		for _, ip := range ips {
			select {
			case jobs <- ip:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	close(passed)

	out := make([]netip.Addr, 0, len(ips))
	for ip := range passed {
		out = append(out, ip)
	}
	return out, nil
}
