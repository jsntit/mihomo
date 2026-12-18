//go:build with_gvisor && !no_tailscale

package outbound

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	C "github.com/metacubex/mihomo/constant"
)

func TestTailscaleAdvertisedRouteHandlers(t *testing.T) {
	ts := &Tailscale{option: TailscaleOption{UDP: true}, advertisedRoutes: []netip.Prefix{
		netip.MustParsePrefix("192.168.123.0/24"), netip.MustParsePrefix("fd12:3456::/64"),
	}}
	for _, tc := range []struct {
		dst  string
		want bool
	}{
		{"192.168.123.1:80", true}, {"[fd12:3456::1]:53", true},
		{"192.168.124.1:80", false}, {"100.100.100.100:53", false},
		{"192.168.123.1:0", false}, {"127.0.0.1:80", false},
	} {
		dst := netip.MustParseAddrPort(tc.dst)
		tcp, intercept := ts.tcpHandlerForInboundFlow(netip.AddrPort{}, dst)
		if intercept != tc.want || (tcp != nil) != tc.want {
			t.Fatalf("TCP %s: intercept=%v handler=%v", tc.dst, intercept, tcp != nil)
		}
		udp, intercept := ts.udpHandlerForInboundFlow(netip.AddrPort{}, dst)
		if intercept != tc.want || (udp != nil) != tc.want {
			t.Fatalf("UDP %s: intercept=%v handler=%v", tc.dst, intercept, udp != nil)
		}
	}
	ts.option.UDP = false
	if h, ok := ts.udpHandlerForInboundFlow(netip.AddrPort{}, netip.MustParseAddrPort("192.168.123.1:53")); h != nil || ok {
		t.Fatal("UDP disabled")
	}
	ts.advertisedRoutes = nil
	if ts.advertisesDestination(netip.MustParseAddrPort("192.168.123.1:80")) {
		t.Fatal("withdrawn route still allowed")
	}
	// Default routes must not expose host-scoped or multicast addresses.
	ts.advertisedRoutes = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
	for _, addr := range []string{"127.0.0.1:80", "[::1]:80", "169.254.1.1:80", "[fe80::1]:80", "224.0.0.1:80"} {
		if ts.advertisesDestination(netip.MustParseAddrPort(addr)) {
			t.Fatalf("host-scoped target allowed: %s", addr)
		}
	}
}

type tailscaleTestDialer struct {
	conn   net.Conn
	target string
}

func (d *tailscaleTestDialer) DialContext(_ context.Context, _, addr string) (net.Conn, error) {
	d.target = addr
	return d.conn, nil
}
func (d *tailscaleTestDialer) ListenPacket(context.Context, string, string, netip.AddrPort) (net.PacketConn, error) {
	panic("unexpected ListenPacket")
}

func TestTailscaleForwardTCPAndCancel(t *testing.T) {
	client, incoming := net.Pipe()
	backend, echo := net.Pipe()
	defer client.Close()
	defer echo.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &tailscaleTestDialer{conn: backend}
	ts := &Tailscale{Base: &Base{dialer: d}, ctx: ctx}
	done := make(chan struct{})
	go func() { ts.forwardTCP(incoming, netip.MustParseAddrPort("192.168.123.1:80"), d); close(done) }()
	go func() { _, _ = io.Copy(echo, echo) }()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	payload := []byte("forward through the configured system dialer")
	if _, err := client.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("response %q", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("TCP relay did not stop on cancellation")
	}
	if d.target != "192.168.123.1:80" {
		t.Fatalf("dialed %s", d.target)
	}
}

type tailscaleTestUDPFlow struct {
	*net.UDPConn
	peer *net.UDPAddr
}

func (c tailscaleTestUDPFlow) Write(p []byte) (int, error) { return c.WriteToUDP(p, c.peer) }

func TestTailscaleRelayUDP(t *testing.T) {
	for _, mode := range []string{"cancel", "idle"} {
		t.Run(mode, func(t *testing.T) {
			listen := func() *net.UDPConn {
				c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				if err := c.SetWriteBuffer(128 * 1024); err != nil {
					t.Fatal(err)
				}
				return c
			}
			incoming, backend, echo, rogue := listen(), listen(), listen(), listen()
			client, err := net.DialUDP("udp4", nil, incoming.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := client.SetWriteBuffer(128 * 1024); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			idle := 5 * time.Second
			if mode == "idle" {
				idle = 250 * time.Millisecond
			}
			done := make(chan struct{})
			go func() {
				tailscaleRelayUDP(ctx, tailscaleTestUDPFlow{incoming, client.LocalAddr().(*net.UDPAddr)}, backend, echo.LocalAddr().(*net.UDPAddr).AddrPort(), idle)
				close(done)
			}()
			go func() {
				buf := make([]byte, 65535)
				for {
					n, addr, err := echo.ReadFromUDP(buf)
					if err != nil {
						return
					}
					_, _ = echo.WriteToUDP(buf[:n], addr)
				}
			}()
			_ = client.SetDeadline(time.Now().Add(3 * time.Second))
			// A packet from any other source must not be returned to the Tailnet client.
			_, _ = rogue.WriteToUDP([]byte("wrong source"), backend.LocalAddr().(*net.UDPAddr))
			for _, payload := range [][]byte{[]byte("DNS-sized packet"), {}, bytes.Repeat([]byte("a"), 60000), []byte("last packet")} {
				if _, err := client.Write(payload); err != nil {
					t.Fatal(err)
				}
				buf := make([]byte, 65535)
				n, err := client.Read(buf)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(buf[:n], payload) {
					t.Fatalf("datagram mismatch: got %d, want %d", n, len(payload))
				}
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("UDP relay did not stop: %s", mode)
			}
		})
	}
}

func TestTailscaleInboundModeConfig(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"", tailscaleInboundModeDialer},
		{"dialer", tailscaleInboundModeDialer},
		{" Direct ", tailscaleInboundModeDirect},
		{"TUNNEL", tailscaleInboundModeTunnel},
	} {
		ts, err := NewTailscale(TailscaleOption{
			Name:        "ts-mode-" + tc.want,
			InboundMode: tc.input,
		})
		if err != nil {
			t.Fatalf("NewTailscale(%q): %v", tc.input, err)
		}
		if ts.inboundMode != tc.want {
			_ = ts.Close()
			t.Fatalf("inboundMode(%q) = %q, want %q", tc.input, ts.inboundMode, tc.want)
		}
		// Close must be idempotent.
		if err := ts.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := ts.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	}
	if _, err := NewTailscale(TailscaleOption{Name: "ts-bad-mode", InboundMode: "invalid"}); err == nil {
		t.Fatal("expected error for invalid inbound-mode")
	}
}

func TestTailscaleInboundDirectModeDecouplesDialer(t *testing.T) {
	underlay := &tailscaleTestDialer{}
	direct := &tailscaleTestDialer{}
	ts := &Tailscale{
		Base:         &Base{dialer: underlay},
		inboundMode:  tailscaleInboundModeDirect,
		directDialer: direct,
	}
	if got := ts.inboundDialer(false); got != direct {
		t.Fatalf("direct mode used %T, want directDialer", got)
	}
	if _, ok := ts.inboundDialer(true).(tailscaleHostDialer); !ok {
		t.Fatalf("host-forward local mode used %T, want tailscaleHostDialer", ts.inboundDialer(true))
	}
	ts.inboundMode = tailscaleInboundModeDialer
	if got := ts.inboundDialer(false); got != underlay {
		t.Fatalf("dialer mode used %T, want underlay dialer", got)
	}
}

func TestTailscaleUDPIdleTimeoutDefault(t *testing.T) {
	if tailscaleUDPIdleTimeout < 60*time.Second {
		t.Fatalf("tailscaleUDPIdleTimeout = %v, want >= 60s", tailscaleUDPIdleTimeout)
	}
}

type tailscaleTestNatTable struct {
	C.NatTable
	mu      sync.Mutex
	deleted []string
}

func (n *tailscaleTestNatTable) Delete(key string) {
	n.mu.Lock()
	n.deleted = append(n.deleted, key)
	n.mu.Unlock()
}

type tailscaleTestTunnel struct {
	mu       sync.Mutex
	tcpMeta  *C.Metadata
	udpMeta  *C.Metadata
	udpKey   string
	udpCaps  []int
	natTable *tailscaleTestNatTable
}

func (tt *tailscaleTestTunnel) HandleTCPConn(conn net.Conn, metadata *C.Metadata) {
	defer conn.Close()
	tt.mu.Lock()
	tt.tcpMeta = metadata
	tt.mu.Unlock()
	_, _ = io.Copy(conn, conn)
}

func (tt *tailscaleTestTunnel) HandleUDPPacket(packet C.UDPPacket, metadata *C.Metadata) {
	defer packet.Drop()
	tt.mu.Lock()
	tt.udpMeta = metadata
	tt.udpKey = packet.LocalAddr().String()
	tt.udpCaps = append(tt.udpCaps, cap(packet.Data()))
	tt.mu.Unlock()
	_, _ = packet.WriteBack(packet.Data(), nil)
}

func (tt *tailscaleTestTunnel) NatTable() C.NatTable {
	return tt.natTable
}

func TestTailscaleForwardToTunnel(t *testing.T) {
	nat := &tailscaleTestNatTable{}
	tun := &tailscaleTestTunnel{natTable: nat}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ts := &Tailscale{
		Base:             NewBase(BaseOption{Name: "ts-exit"}),
		option:           TailscaleOption{UDP: true},
		ctx:              ctx,
		inboundMode:      tailscaleInboundModeTunnel,
		tunnel:           tun,
		advertisedRoutes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
	}

	src := netip.MustParseAddrPort("100.64.0.10:54321")
	dst := netip.MustParseAddrPort("192.168.123.1:443")

	// TCP through tunnel
	tcpHandler, ok := ts.tcpHandlerForInboundFlow(src, dst)
	if !ok || tcpHandler == nil {
		t.Fatal("expected TCP tunnel handler")
	}
	client, incoming := net.Pipe()
	defer client.Close()
	tcpDone := make(chan struct{})
	go func() {
		tcpHandler(incoming)
		close(tcpDone)
	}()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	msg := []byte("hello through tunnel")
	if _, err := client.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("TCP echo = %q, want %q", got, msg)
	}
	_ = client.Close()
	select {
	case <-tcpDone:
	case <-time.After(3 * time.Second):
		t.Fatal("TCP tunnel handler did not exit")
	}
	tun.mu.Lock()
	tcpMeta := tun.tcpMeta
	tun.mu.Unlock()
	if tcpMeta == nil || tcpMeta.NetWork != C.TCP || tcpMeta.Type != C.TUNNEL ||
		tcpMeta.SrcIP != src.Addr() || tcpMeta.SrcPort != src.Port() ||
		tcpMeta.DstIP != dst.Addr() || tcpMeta.DstPort != dst.Port() ||
		tcpMeta.InName != "ts-exit" {
		t.Fatalf("unexpected TCP metadata: %+v", tcpMeta)
	}

	// UDP through tunnel (including empty datagram and idle cleanup)
	incomingUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer incomingUDP.Close()
	clientUDP, err := net.DialUDP("udp4", nil, incomingUDP.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer clientUDP.Close()

	udpDone := make(chan struct{})
	go func() {
		ts.forwardUDPToTunnelWithIdle(tailscaleTestUDPFlow{incomingUDP, clientUDP.LocalAddr().(*net.UDPAddr)}, src, dst, 200*time.Millisecond)
		close(udpDone)
	}()
	_ = clientUDP.SetDeadline(time.Now().Add(3 * time.Second))
	for _, payload := range [][]byte{[]byte("dns query"), {}, []byte("second packet")} {
		if _, err := clientUDP.Write(payload); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 65535)
		n, err := clientUDP.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf[:n], payload) {
			t.Fatalf("UDP echo = %q, want %q", buf[:n], payload)
		}
	}
	select {
	case <-udpDone:
	case <-time.After(3 * time.Second):
		t.Fatal("UDP tunnel handler did not stop on idle")
	}
	tun.mu.Lock()
	udpMeta := tun.udpMeta
	udpKey := tun.udpKey
	udpCaps := append([]int(nil), tun.udpCaps...)
	tun.mu.Unlock()
	if udpMeta == nil || udpMeta.NetWork != C.UDP || udpMeta.Type != C.TUNNEL ||
		udpMeta.SrcIP != src.Addr() || udpMeta.DstIP != dst.Addr() || udpMeta.InName != "ts-exit" {
		t.Fatalf("unexpected UDP metadata: %+v", udpMeta)
	}
	if len(udpCaps) != 3 || udpCaps[0] > 64 || udpCaps[1] != 0 || udpCaps[2] > 64 {
		t.Fatalf("expected right-sized pooled UDP packet caps, got %v", udpCaps)
	}
	nat.mu.Lock()
	deleted := append([]string(nil), nat.deleted...)
	nat.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != udpKey {
		t.Fatalf("NAT deleted keys = %v, want [%s]", deleted, udpKey)
	}
}

func TestTailscaleUDPTimeoutConfig(t *testing.T) {
	tsDefault, err := NewTailscale(TailscaleOption{Name: "ts-udp-default"})
	if err != nil {
		t.Fatal(err)
	}
	defer tsDefault.Close()
	if got := tsDefault.udpIdleDuration(); got != 60*time.Second {
		t.Fatalf("default udp timeout = %v, want 60s", got)
	}

	tsCustom, err := NewTailscale(TailscaleOption{Name: "ts-udp-custom", UDPTimeout: 180})
	if err != nil {
		t.Fatal(err)
	}
	defer tsCustom.Close()
	if got := tsCustom.udpIdleDuration(); got != 180*time.Second {
		t.Fatalf("custom udp timeout = %v, want 180s", got)
	}

	if _, err := NewTailscale(TailscaleOption{Name: "ts-udp-negative", UDPTimeout: -5}); err == nil {
		t.Fatal("expected error for negative udp-timeout")
	}
}

func TestTailscaleInboundTunnelSelfLoopBlocked(t *testing.T) {
	ts, err := NewTailscale(TailscaleOption{Name: "ts-self", InboundMode: "tunnel"})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()

	selfMeta := &C.Metadata{
		NetWork: C.TCP,
		Type:    C.TUNNEL,
		InName:  "ts-self",
		DstIP:   netip.MustParseAddr("1.1.1.1"),
		DstPort: 443,
	}
	if _, err := ts.DialContext(context.Background(), selfMeta); err == nil || !strings.Contains(err.Error(), "self-loop") {
		t.Fatalf("DialContext self-loop err = %v, want self-loop error", err)
	}
	selfUDPMeta := *selfMeta
	selfUDPMeta.NetWork = C.UDP
	if _, err := ts.ListenPacketContext(context.Background(), &selfUDPMeta); err == nil || !strings.Contains(err.Error(), "self-loop") {
		t.Fatalf("ListenPacketContext self-loop err = %v, want self-loop error", err)
	}

	otherMeta := &C.Metadata{Type: C.TUNNEL, InName: "ts-other"}
	if ts.isInboundLoop(otherMeta) {
		t.Fatal("cross-node tunnel traffic should not be treated as self-loop")
	}
	nonTunnelMeta := &C.Metadata{Type: C.SOCKS5, InName: "ts-self"}
	if ts.isInboundLoop(nonTunnelMeta) {
		t.Fatal("non-tunnel inbound traffic should not be treated as self-loop")
	}
}

func TestTailscaleStartBackgroundRetriesUntilSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := &Tailscale{
		Base: NewBase(BaseOption{Name: "ts-retry"}),
		ctx:  ctx,
	}
	attempts := 0
	ts.startBackgroundLoop(func() error {
		attempts++
		if attempts < 3 {
			return errors.New("temporary network error")
		}
		return nil
	}, []time.Duration{5 * time.Millisecond, 10 * time.Millisecond})
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}

	cancelCtx, stop := context.WithCancel(context.Background())
	tsCancel := &Tailscale{
		Base: NewBase(BaseOption{Name: "ts-retry-cancel"}),
		ctx:  cancelCtx,
	}
	done := make(chan struct{})
	go func() {
		tsCancel.startBackgroundLoop(func() error {
			stop()
			return errors.New("cancelled during startup")
		}, []time.Duration{time.Second})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("startBackgroundLoop did not stop promptly on cancel")
	}
}
