//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	N "github.com/metacubex/mihomo/common/net"
	"github.com/metacubex/mihomo/common/pool"
	"github.com/metacubex/mihomo/common/utils"
	"github.com/metacubex/mihomo/component/dialer"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/log"
	"github.com/metacubex/tailscale/types/nettype"
)

const (
	// tailscaleUDPIdleTimeout matches tunnel/tunnel.go's UDP session idle timeout.
	// C.DefaultUDPTimeout is only the dial timeout (5s) and is too short for active UDP flows.
	tailscaleUDPIdleTimeout = 60 * time.Second
	tailscaleUDPMaxPayload  = 65535

	tailscaleInboundModeDialer = "dialer"
	tailscaleInboundModeDirect = "direct"
	tailscaleInboundModeTunnel = "tunnel"
)

var tailscaleStartBackoffs = []time.Duration{
	2 * time.Second,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

func parseTailscaleInboundMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", tailscaleInboundModeDialer:
		return tailscaleInboundModeDialer, nil
	case tailscaleInboundModeDirect:
		return tailscaleInboundModeDirect, nil
	case tailscaleInboundModeTunnel:
		return tailscaleInboundModeTunnel, nil
	default:
		return "", fmt.Errorf("invalid tailscale inbound-mode %q: must be dialer, direct or tunnel", mode)
	}
}

func parseTailscaleUDPTimeout(seconds int) (time.Duration, error) {
	if seconds < 0 {
		return 0, fmt.Errorf("invalid tailscale udp-timeout %d: must be >= 0", seconds)
	}
	if seconds == 0 {
		return tailscaleUDPIdleTimeout, nil
	}
	return time.Duration(seconds) * time.Second, nil
}

func (t *Tailscale) udpIdleDuration() time.Duration {
	if t.udpIdleTimeout > 0 {
		return t.udpIdleTimeout
	}
	return tailscaleUDPIdleTimeout
}

func (t *Tailscale) logName() string {
	if t.Base != nil {
		return t.Name()
	}
	return t.option.Name
}

// StartBackground enables inbound forwarding and publishes (or explicitly clears)
// routes even if no outbound connection uses this adapter. Constructors remain
// free of network side effects. Startup retries with backoff on transient errors
// until it succeeds or the adapter is closed.
func (t *Tailscale) StartBackground() {
	if t.option.AdvertiseRoutes == nil && t.hostForward == nil {
		return
	}
	t.backgroundOnce.Do(func() {
		go t.startBackgroundLoop(func() error {
			_, err := t.start()
			return err
		}, tailscaleStartBackoffs)
	})
}

func (t *Tailscale) startBackgroundLoop(attemptStart func() error, backoffs []time.Duration) {
	for attempt := 0; ; attempt++ {
		err := attemptStart()
		if err == nil || t.ctx.Err() != nil {
			return
		}
		backoff := 30 * time.Second
		if len(backoffs) > 0 {
			idx := attempt
			if idx >= len(backoffs) {
				idx = len(backoffs) - 1
			}
			backoff = backoffs[idx]
		}
		log.Warnln("[Tailscale](%s) start inbound forwarding failed (retrying in %s): %v", t.logName(), backoff, err)
		timer := time.NewTimer(backoff)
		select {
		case <-t.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (t *Tailscale) advertisesDestination(dst netip.AddrPort) bool {
	ip := dst.Addr().Unmap()
	if dst.Port() == 0 || !ip.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range t.advertisedRoutes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (t *Tailscale) tcpHandlerForInboundFlow(src, dst netip.AddrPort) (func(net.Conn), bool) {
	dst, local, ok := t.inboundDestination("tcp", dst)
	if !ok {
		return nil, false
	}
	if !local && t.inboundMode == tailscaleInboundModeTunnel {
		if t.tunnel == nil {
			log.Warnln("[Tailscale](%s) inbound-mode tunnel unavailable for TCP %s", t.Name(), dst)
			return nil, false
		}
		return func(conn net.Conn) { t.forwardTCPToTunnel(conn, src, dst) }, true
	}
	return func(conn net.Conn) { t.forwardTCP(conn, dst, t.inboundDialer(local)) }, true
}

func (t *Tailscale) udpHandlerForInboundFlow(src, dst netip.AddrPort) (func(nettype.ConnPacketConn), bool) {
	dst, local, ok := t.inboundDestination("udp", dst)
	if !ok {
		return nil, false
	}
	if !local && t.inboundMode == tailscaleInboundModeTunnel {
		if t.tunnel == nil {
			log.Warnln("[Tailscale](%s) inbound-mode tunnel unavailable for UDP %s", t.Name(), dst)
			return nil, false
		}
		return func(conn nettype.ConnPacketConn) { t.forwardUDPToTunnel(conn, src, dst) }, true
	}
	return func(conn nettype.ConnPacketConn) { t.forwardUDP(conn, dst, t.inboundDialer(local)) }, true
}

func (t *Tailscale) inboundDialer(local bool) C.Dialer {
	if local {
		return tailscaleHostDialer{}
	}
	if t.inboundMode == tailscaleInboundModeDirect {
		if t.directDialer != nil {
			return t.directDialer
		}
		return dialer.NewDialer()
	}
	return t.dialer
}

func (t *Tailscale) forwardTCP(client net.Conn, dst netip.AddrPort, d C.Dialer) {
	defer client.Close()
	defer N.SetupContextForConn(t.ctx, client)(nil)
	ctx, cancel := context.WithTimeout(t.ctx, C.DefaultTCPTimeout)
	backend, err := d.DialContext(ctx, "tcp", dst.String())
	cancel()
	if err != nil {
		log.Debugln("[Tailscale](%s) forward TCP to %s: %v", t.Name(), dst, err)
		return
	}
	defer backend.Close()
	_ = N.RelayContext(t.ctx, client, backend)
}

func (t *Tailscale) forwardTCPToTunnel(client net.Conn, src, dst netip.AddrPort) {
	defer N.SetupContextForConn(t.ctx, client)(nil)
	srcIP := src.Addr().Unmap()
	dstIP := dst.Addr().Unmap()
	metadata := &C.Metadata{
		NetWork: C.TCP,
		Type:    C.TUNNEL,
		SrcIP:   srcIP,
		SrcPort: src.Port(),
		DstIP:   dstIP,
		DstPort: dst.Port(),
		InName:  t.Name(),
	}
	if srcIP.IsValid() {
		metadata.RawSrcAddr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(srcIP, src.Port()))
	}
	if dstIP.IsValid() {
		metadata.RawDstAddr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(dstIP, dst.Port()))
	}
	t.tunnel.HandleTCPConn(client, metadata)
}

func (t *Tailscale) forwardUDP(client net.Conn, dst netip.AddrPort, d C.Dialer) {
	defer client.Close()
	defer N.SetupContextForConn(t.ctx, client)(nil)
	dialCtx, dialCancel := context.WithTimeout(t.ctx, C.DefaultUDPTimeout)
	network := "udp4"
	if dst.Addr().Is6() {
		network = "udp6"
	}
	backend, err := d.ListenPacket(dialCtx, network, "", dst)
	dialCancel()
	if err != nil {
		log.Debugln("[Tailscale](%s) forward UDP to %s: %v", t.Name(), dst, err)
		return
	}
	defer backend.Close()
	tailscaleRelayUDP(t.ctx, client, backend, dst, t.udpIdleDuration())
}

func (t *Tailscale) forwardUDPToTunnel(client net.Conn, src, dst netip.AddrPort) {
	t.forwardUDPToTunnelWithIdle(client, src, dst, t.udpIdleDuration())
}

func (t *Tailscale) forwardUDPToTunnelWithIdle(client net.Conn, src, dst netip.AddrPort, idle time.Duration) {
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
	})
	defer stop()
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()

	srcIP := src.Addr().Unmap()
	dstIP := dst.Addr().Unmap()
	var rawSrcAddr, rawDstAddr net.Addr
	if srcIP.IsValid() {
		rawSrcAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(srcIP, src.Port()))
	}
	if dstIP.IsValid() {
		rawDstAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(dstIP, dst.Port()))
	}
	connID := utils.NewUUIDV4().String()
	customSrcAddr := N.NewCustomAddr("Tailscale", connID, rawSrcAddr)
	inAddr := client.LocalAddr()

	var mu sync.Mutex
	closed := false
	defer func() {
		mu.Lock()
		closed = true
		mu.Unlock()
		_ = client.Close()
		if nat := t.tunnel.NatTable(); nat != nil {
			nat.Delete(customSrcAddr.String())
		}
	}()

	readBuf := pool.Get(tailscaleUDPMaxPayload)
	defer func() { _ = pool.Put(readBuf) }()

	for {
		n, err := client.Read(readBuf)
		if err != nil {
			return
		}
		timer.Reset(idle)
		var payload []byte
		if n > 0 {
			payload = pool.Get(n)
			copy(payload, readBuf[:n])
		} else {
			payload = []byte{}
		}
		pkt := &tailscaleTunnelPacket{
			client:  client,
			mu:      &mu,
			closed:  &closed,
			rAddr:   customSrcAddr,
			lAddr:   inAddr,
			payload: payload,
			pooled:  n > 0,
			timer:   timer,
			idle:    idle,
		}
		metadata := &C.Metadata{
			NetWork:    C.UDP,
			Type:       C.TUNNEL,
			SrcIP:      srcIP,
			SrcPort:    src.Port(),
			DstIP:      dstIP,
			DstPort:    dst.Port(),
			InName:     t.Name(),
			RawSrcAddr: rawSrcAddr,
			RawDstAddr: rawDstAddr,
		}
		t.tunnel.HandleUDPPacket(pkt, metadata)
	}
}

type tailscaleTunnelPacket struct {
	client  net.Conn
	mu      *sync.Mutex
	closed  *bool
	rAddr   net.Addr
	lAddr   net.Addr
	payload []byte
	pooled  bool
	timer   *time.Timer
	idle    time.Duration
}

func (p *tailscaleTunnelPacket) Data() []byte {
	return p.payload
}

func (p *tailscaleTunnelPacket) WriteBack(b []byte, _ net.Addr) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if *p.closed {
		return 0, net.ErrClosed
	}
	n, err := p.client.Write(b)
	if err == nil {
		p.timer.Reset(p.idle)
	}
	return n, err
}

func (p *tailscaleTunnelPacket) LocalAddr() net.Addr {
	return p.rAddr
}

func (p *tailscaleTunnelPacket) Drop() {
	if p.pooled && p.payload != nil {
		_ = pool.Put(p.payload)
	}
	p.payload = nil
	p.pooled = false
}

func (p *tailscaleTunnelPacket) InAddr() net.Addr {
	return p.lAddr
}

func tailscaleMatchUDPAddr(addr net.Addr, dst netip.AddrPort) bool {
	if udpAddr, ok := addr.(*net.UDPAddr); ok {
		ap := udpAddr.AddrPort()
		return ap.Port() == dst.Port() && ap.Addr().Unmap() == dst.Addr().Unmap()
	}
	from, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return false
	}
	return from.Port() == dst.Port() && from.Addr().Unmap() == dst.Addr().Unmap()
}

// A UDP flow keeps datagram boundaries (including empty packets), accepts replies
// only from its destination, and releases both sockets on idle, error or shutdown.
func tailscaleRelayUDP(parent context.Context, client net.Conn, backend net.PacketConn, dst netip.AddrPort, idle time.Duration) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = backend.Close()
	})
	defer stop()
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		buf := pool.Get(tailscaleUDPMaxPayload)
		defer func() { _ = pool.Put(buf) }()
		for {
			n, addr, err := backend.ReadFrom(buf)
			if err != nil {
				return
			}
			if !tailscaleMatchUDPAddr(addr, dst) {
				continue
			}
			if _, err = client.Write(buf[:n]); err != nil {
				return
			}
			timer.Reset(idle)
		}
	}()
	buf := pool.Get(tailscaleUDPMaxPayload)
	defer func() { _ = pool.Put(buf) }()
	remote := net.UDPAddrFromAddrPort(dst)
	for {
		n, err := client.Read(buf)
		if err != nil {
			break
		}
		if _, err = backend.WriteTo(buf[:n], remote); err != nil {
			break
		}
		timer.Reset(idle)
	}
	cancel()
	<-done
}
