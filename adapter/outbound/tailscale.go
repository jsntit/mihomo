//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/ca"
	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/iface/anet"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/dns"
	"github.com/metacubex/mihomo/log"

	ts "github.com/metacubex/tailscale"
	"github.com/metacubex/tailscale/envknob"
	"github.com/metacubex/tailscale/hostinfo"
	"github.com/metacubex/tailscale/ipn"
	"github.com/metacubex/tailscale/net/netmon"
	"github.com/metacubex/tailscale/tailcfg"
	"github.com/metacubex/tailscale/tsnet"
	D "github.com/miekg/dns"
	"github.com/samber/lo"
)

type tailscaleInitState struct {
	once sync.Once
	ch   chan struct{}
	err  error
}

func newTailscaleInitState() *tailscaleInitState {
	return &tailscaleInitState{ch: make(chan struct{})}
}

func (s *tailscaleInitState) set(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.ch)
	})
}

func (s *tailscaleInitState) wait(ctx, parent context.Context) error {
	select {
	case <-s.ch:
		return s.err
	case <-ctx.Done():
		return ctx.Err()
	case <-parent.Done():
		return parent.Err()
	}
}

type Tailscale struct {
	*Base
	server           *tsnet.Server
	dnsResolver      *dns.Resolver
	option           TailscaleOption
	ctx              context.Context
	cancel           context.CancelFunc
	startMu          sync.Mutex
	serverStarted    bool
	serverNeedsReset bool
	closed           bool
	backgroundOnce   sync.Once
	advertisedRoutes []netip.Prefix
	hostForward      *tailscaleHostForward
	inboundMode      string
	udpIdleTimeout   time.Duration
	directDialer     C.Dialer
	tunnel           C.Tunnel

	// Initial backend notification preserved for callers/tests inspecting the first start attempt.
	backendInitOnce sync.Once
	backendInitCh   chan struct{}
	backendInitErr  error
	initState       *tailscaleInitState

	udpDisabledWarnOnce sync.Once

	closeOnce sync.Once
	closeErr  error

	unregisterDNSResolver func()
}

type TailscaleOption struct {
	BasicOption
	Name       string  `proxy:"name"`
	Hostname   string  `proxy:"hostname,omitempty"`
	AuthKey    string  `proxy:"auth-key,omitempty"`
	ControlURL string  `proxy:"control-url,omitempty"`
	StateDir   string  `proxy:"state-dir,omitempty"`
	Ephemeral  bool    `proxy:"ephemeral,omitempty"`
	UDP        bool    `proxy:"udp,omitempty"`
	UDPTimeout int     `proxy:"udp-timeout,omitempty"`
	Port       *uint16 `proxy:"port,omitempty"`

	AdvertiseTags []string `proxy:"advertise-tags,omitempty"`

	AcceptRoutes           *bool                       `proxy:"accept-routes,omitempty"`
	AdvertiseRoutes        []string                    `proxy:"advertise-routes,omitempty"`
	InboundMode            string                      `proxy:"inbound-mode,omitempty"`
	ExitNode               string                      `proxy:"exit-node,omitempty"`
	ExitNodeAllowLANAccess *bool                       `proxy:"exit-node-allow-lan-access,omitempty"`
	HostForward            *TailscaleHostForwardOption `proxy:"host-forward,omitempty"`
}

func init() {
	hostinfo.RegisterHostinfoNewHook(func(hi *tailcfg.Hostinfo) {
		versionDotTxt := strings.TrimSpace(ts.VersionDotTxt)
		hi.IPNVersion = fmt.Sprintf("%s-%s-%s", versionDotTxt, C.MihomoName, C.Version)
	})
	envknob.SetNoLogsNoSupport()
	if runtime.GOOS == "android" { // Android SDK 30 no longer permits Go's net.Interfaces to work (Issue 2293)
		netmon.RegisterInterfaceGetter(func() (nif []netmon.Interface, err error) {
			log.Debugln("[Tailscale] InterfaceGetter: start, IsForceAnet: %v", anet.IsForceAnet())
			ifaces, err := anet.Interfaces()
			if err != nil {
				log.Warnln("[Tailscale] anet.Interfaces failed: %v", err)
				return nil, err
			}
			for _, iff := range ifaces {
				addrs, err := anet.InterfaceAddrsByInterface(&iff)
				if err != nil {
					log.Warnln("[Tailscale] anet.InterfaceAddrsByInterface(%v) failed: %v", iff.Name, err)
					continue
				}
				nif = append(nif, netmon.Interface{
					Interface: &net.Interface{
						Index:        iff.Index,
						MTU:          iff.MTU,
						Name:         iff.Name,
						HardwareAddr: iff.HardwareAddr,
						Flags:        iff.Flags,
					},
					AltAddrs: addrs,
				})
			}

			log.Debugln("[Tailscale] InterfaceGetter: %v", lo.Map(nif, func(item netmon.Interface, index int) string {
				var addrs any
				addrs, err := item.Addrs()
				if err != nil {
					addrs = err
				}
				return fmt.Sprintf("{Name: %s, Addrs: %v, IsUp: %v, IsLoopback: %v}", item.Name, addrs, item.IsUp(), item.IsLoopback())
			}))
			return
		})
	}
}

func NewTailscale(option TailscaleOption) (*Tailscale, error) {
	hostForward, err := buildTailscaleHostForward(option.HostForward)
	if err != nil {
		return nil, err
	}
	inboundMode, err := parseTailscaleInboundMode(option.InboundMode)
	if err != nil {
		return nil, err
	}
	udpIdleTimeout, err := parseTailscaleUDPTimeout(option.UDPTimeout)
	if err != nil {
		return nil, err
	}
	if _, err := buildTailscaleMaskedPrefs(option); err != nil {
		return nil, err
	}
	routes, _ := parseTailscaleAdvertiseRoutes(option.AdvertiseRoutes)
	for _, tag := range option.AdvertiseTags {
		if err := tailcfg.CheckTag(tag); err != nil {
			return nil, fmt.Errorf("invalid advertise-tags %q: %w", tag, err)
		}
	}
	if option.StateDir == "" {
		option.StateDir = "tailscale"
	}
	option.StateDir = C.Path.Resolve(option.StateDir)
	if !C.Path.IsSafePath(option.StateDir) {
		return nil, C.Path.ErrNotSafePath(option.StateDir)
	}
	port := uint16(41641)
	if option.Port != nil {
		port = *option.Port
	}

	addr := option.ControlURL
	if addr == "" {
		addr = "tailscale"
	}
	ctx, cancel := context.WithCancel(context.Background())
	outbound := &Tailscale{
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Addr:         addr,
			Type:         C.Tailscale,
			ProviderName: option.ProviderName,
			UDP:          option.UDP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		option:           option,
		ctx:              ctx,
		cancel:           cancel,
		backendInitCh:    make(chan struct{}),
		initState:        newTailscaleInitState(),
		advertisedRoutes: routes,
		hostForward:      hostForward,
		inboundMode:      inboundMode,
		udpIdleTimeout:   udpIdleTimeout,
		directDialer:     dialer.NewDialer(),
		tunnel:           option.NewTunnel(),
	}
	outbound.dialer = option.NewDialer(outbound.DialOptions())
	outbound.server = outbound.newServer(option.StateDir, port)
	dnsTransport := tailscaleDNSTransport{tailscale: outbound}
	outbound.dnsResolver = dns.NewResolverFromClient(dnsTransport)
	outbound.unregisterDNSResolver = dns.RegisterTailscaleDnsClient(option.Name, dnsTransport)
	return outbound, nil
}

func (t *Tailscale) newServer(dir string, port uint16) *tsnet.Server {
	name := t.option.Name
	srv := &tsnet.Server{
		Dir:           dir,
		Hostname:      t.option.Hostname,
		AuthKey:       t.option.AuthKey,
		ControlURL:    t.option.ControlURL,
		Ephemeral:     t.option.Ephemeral,
		AdvertiseTags: t.option.AdvertiseTags,
		Port:          port,
		SystemDialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			log.Debugln("[Tailscale](%s) SystemDialer: start dial %s %s", name, network, address)
			conn, err := t.dialer.DialContext(ctx, network, address)
			log.Debugln("[Tailscale](%s) SystemDialer: finish dial %s %s, err: %v", name, network, address, err)
			return conn, err
		},
		SystemPacketListener: func(ctx context.Context, network, address string) (net.PacketConn, error) {
			log.Debugln("[Tailscale](%s) SystemPacketListener: start listen %s %s", name, network, address)
			var rAddrPort netip.AddrPort
			if strings.HasSuffix(network, "6") {
				rAddrPort = netip.AddrPortFrom(netip.IPv6Unspecified(), 0)
			} else {
				rAddrPort = netip.AddrPortFrom(netip.IPv4Unspecified(), 0)
			}
			pc, err := t.dialer.ListenPacket(ctx, network, address, rAddrPort)
			log.Debugln("[Tailscale](%s) SystemPacketListener: finish listen %s %s, err: %v", name, network, address, err)
			return pc, err
		},
		ExtraRootCAs: ca.GetCertPool(),
		LookupHook: func(ctx context.Context, host string) ([]netip.Addr, error) {
			log.Debugln("[Tailscale](%s) LookupHook: start lookup %s", name, host)
			ips, err := resolver.LookupIPWithResolver(ctx, host, resolver.ProxyServerHostResolver)
			log.Debugln("[Tailscale](%s) LookupHook: finish lookup %s, ips: %v, err: %v", name, host, ips, err)
			return ips, err
		},
		UserLogf: func(format string, args ...any) {
			log.Infoln("[Tailscale](%s) %s", name, fmt.Sprintf(format, args...))
		},
		Logf: func(format string, args ...any) {
			log.Debugln("[Tailscale](%s) %s", name, fmt.Sprintf(format, args...))
		},
	}
	srv.RegisterFallbackTCPHandler(t.tcpHandlerForInboundFlow)
	srv.RegisterFallbackUDPHandler(t.udpHandlerForInboundFlow)
	return srv
}

func (t *Tailscale) currentServer() *tsnet.Server {
	t.startMu.Lock()
	srv := t.server
	t.startMu.Unlock()
	return srv
}

func (t *Tailscale) start() (*tailscaleInitState, error) {
	t.startMu.Lock()
	defer t.startMu.Unlock()

	if t.closed {
		return nil, errors.New("tailscale outbound closed")
	}
	if t.serverStarted {
		return t.initState, nil
	}
	if t.serverNeedsReset {
		dir := t.option.StateDir
		port := uint16(41641)
		if t.option.Port != nil {
			port = *t.option.Port
		}
		if t.server != nil {
			dir = t.server.Dir
			port = t.server.Port
		}
		t.server = t.newServer(dir, port)
		t.initState = newTailscaleInitState()
		t.serverNeedsReset = false
	}
	state := t.initState
	srv := t.server
	if err := srv.Start(); err != nil {
		t.serverNeedsReset = true
		t.setBackendInitialized(state, err)
		return nil, err
	}
	t.serverStarted = true
	ctx, cancel := context.WithTimeout(t.ctx, 30*time.Second)
	defer cancel()
	if err := t.applyPrefs(ctx, srv); err != nil {
		_ = srv.Close()
		t.serverStarted = false
		t.serverNeedsReset = true
		t.setBackendInitialized(state, err)
		return nil, err
	}
	go t.watchBackendState(srv, state)
	return state, nil
}

func (t *Tailscale) ensureStarted(ctx context.Context) error {
	state, err := t.start()
	if err != nil {
		return err
	}
	return state.wait(ctx, t.ctx)
}

func (t *Tailscale) watchBackendState(srv *tsnet.Server, state *tailscaleInitState) {
	lc, err := srv.LocalClient()
	if err != nil {
		t.setBackendInitialized(state, err)
		return
	}
	watcher, err := lc.WatchIPNBus(t.ctx, ipn.NotifyInitialState)
	if err != nil {
		t.setBackendInitialized(state, err)
		return
	}
	defer watcher.Close()

	backendInitialized := false
	exitNodeNeedsStatus := tailscaleExitNodeNeedsStatus(t.option)
	for {
		n, err := watcher.Next()
		if err != nil {
			t.setBackendInitialized(state, err)
			return
		}
		if n.State == nil {
			continue
		}

		if *n.State != ipn.NoState && !backendInitialized {
			t.setBackendInitialized(state, nil)
			backendInitialized = true
		}
		if *n.State == ipn.Running {
			if exitNodeNeedsStatus {
				if err := t.applyExitNodePrefs(t.ctx, srv); err != nil {
					log.Warnln("[Tailscale](%s) set exit node failed: %v", t.Name(), err)
				}
			}
			t.logRunningSummary(srv)
			return
		}
	}
}

func (t *Tailscale) logRunningSummary(srv *tsnet.Server) {
	if srv == nil {
		return
	}
	ip4, ip6 := srv.TailscaleIPs()
	var ips []string
	if ip4.IsValid() {
		ips = append(ips, ip4.String())
	}
	if ip6.IsValid() {
		ips = append(ips, ip6.String())
	}
	parts := []string{fmt.Sprintf("ips=[%s]", strings.Join(ips, ", "))}
	if len(t.advertisedRoutes) > 0 {
		parts = append(parts,
			fmt.Sprintf("inbound-mode=%s", t.inboundMode),
			fmt.Sprintf("advertise-routes=[%s]", formatTailscalePrefixes(t.advertisedRoutes)),
			fmt.Sprintf("udp=%v", t.option.UDP),
			fmt.Sprintf("udp-timeout=%s", t.udpIdleDuration()),
		)
	}
	if t.hostForward != nil {
		parts = append(parts, fmt.Sprintf("host-forward=%s(tcp=%v,udp=%v)", t.hostForward.target, t.hostForward.tcp, t.hostForward.udp))
	}
	log.Infoln("[Tailscale](%s) node running: %s", t.logName(), strings.Join(parts, " "))
}

func (t *Tailscale) setBackendInitialized(state *tailscaleInitState, err error) {
	if state != nil {
		state.set(err)
	}
	t.backendInitOnce.Do(func() {
		t.backendInitErr = err
		close(t.backendInitCh)
	})
}

func (t *Tailscale) applyPrefs(ctx context.Context, srv *tsnet.Server) error {
	mp, err := buildTailscaleMaskedPrefs(t.option)
	if err != nil {
		return err
	}
	if mp == nil {
		return nil
	}
	lc, err := srv.LocalClient()
	if err != nil {
		return err
	}
	_, err = lc.EditPrefs(ctx, mp)
	if err != nil {
		return err
	}
	if mp.AdvertiseRoutesSet {
		if len(mp.AdvertiseRoutes) == 0 {
			log.Infoln("[Tailscale](%s) cleared advertised routes", t.Name())
		} else {
			log.Infoln("[Tailscale](%s) advertising routes: %s", t.Name(), formatTailscalePrefixes(mp.AdvertiseRoutes))
		}
	}
	return nil
}

func (t *Tailscale) applyExitNodePrefs(ctx context.Context, srv *tsnet.Server) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	lc, err := srv.LocalClient()
	if err != nil {
		return err
	}
	status, err := lc.Status(ctx)
	if err != nil {
		return err
	}
	mp := &ipn.MaskedPrefs{
		ExitNodeIPSet: true,
	}
	if t.option.ExitNodeAllowLANAccess != nil {
		mp.ExitNodeAllowLANAccess = *t.option.ExitNodeAllowLANAccess
		mp.ExitNodeAllowLANAccessSet = true
	}
	if err = mp.SetExitNodeIP(t.option.ExitNode, status); err != nil {
		return err
	}
	_, err = lc.EditPrefs(ctx, mp)
	return err
}

func buildTailscaleMaskedPrefs(option TailscaleOption) (*ipn.MaskedPrefs, error) {
	var mp ipn.MaskedPrefs
	changed := false

	if option.AcceptRoutes != nil {
		mp.RouteAll = *option.AcceptRoutes
		mp.RouteAllSet = true
		changed = true
	}
	if option.AdvertiseRoutes != nil {
		routes, err := parseTailscaleAdvertiseRoutes(option.AdvertiseRoutes)
		if err != nil {
			return nil, err
		}
		if option.ExitNode != "" && tailscaleAdvertisesExitNode(routes) {
			return nil, errors.New("cannot advertise an exit node (0.0.0.0/0 and ::/0) and use an exit node at the same time")
		}
		mp.AdvertiseRoutes = routes
		mp.AdvertiseRoutesSet = true
		changed = true
	}
	if option.ExitNode != "" {
		if autoExitNode, ok := ipn.ParseAutoExitNodeString(option.ExitNode); ok {
			mp.AutoExitNode = autoExitNode
			mp.AutoExitNodeSet = true
			changed = true
		}
	}
	if option.ExitNodeAllowLANAccess != nil && !tailscaleExitNodeNeedsStatus(option) {
		mp.ExitNodeAllowLANAccess = *option.ExitNodeAllowLANAccess
		mp.ExitNodeAllowLANAccessSet = true
		changed = true
	}
	if !changed {
		return nil, nil
	}
	return &mp, nil
}

func tailscaleExitNodeNeedsStatus(option TailscaleOption) bool {
	if option.ExitNode == "" {
		return false
	}
	_, ok := ipn.ParseAutoExitNodeString(option.ExitNode)
	return !ok
}

// parseTailscaleAdvertiseRoutes parses CIDRs advertised to the tailnet.
// An empty input clears previously advertised routes. Prefixes are masked so host bits are ignored.
func parseTailscaleAdvertiseRoutes(routes []string) ([]netip.Prefix, error) {
	parsed := make([]netip.Prefix, 0, len(routes))
	seen := make(map[netip.Prefix]struct{}, len(routes))
	for _, route := range routes {
		route = strings.TrimSpace(route)
		if route == "" {
			return nil, errors.New("tailscale advertise-routes contains an empty prefix")
		}
		prefix, err := netip.ParsePrefix(route)
		if err != nil {
			return nil, fmt.Errorf("invalid tailscale advertise-routes prefix %q: %w", route, err)
		}
		prefix = prefix.Masked()
		if !prefix.IsValid() {
			return nil, fmt.Errorf("invalid tailscale advertise-routes prefix %q", route)
		}
		if _, ok := seen[prefix]; ok {
			return nil, fmt.Errorf("duplicate tailscale advertise-routes prefix %s", prefix)
		}
		seen[prefix] = struct{}{}
		parsed = append(parsed, prefix)
	}
	return parsed, nil
}

func tailscaleAdvertisesExitNode(routes []netip.Prefix) bool {
	var v4, v6 bool
	for _, route := range routes {
		if route.Bits() != 0 {
			continue
		}
		if route.Addr().Is4() {
			v4 = true
		} else if route.Addr().Is6() {
			v6 = true
		}
	}
	return v4 && v6
}

func formatTailscalePrefixes(routes []netip.Prefix) string {
	parts := make([]string, len(routes))
	for i, route := range routes {
		parts[i] = route.String()
	}
	return strings.Join(parts, ", ")
}

func (t *Tailscale) isInboundLoop(metadata *C.Metadata) bool {
	if metadata == nil || metadata.Type != C.TUNNEL || metadata.InName == "" {
		return false
	}
	return metadata.InName == t.logName()
}

func (t *Tailscale) DialContext(ctx context.Context, metadata *C.Metadata) (_ C.Conn, err error) {
	if t.isInboundLoop(metadata) {
		return nil, fmt.Errorf("tailscale outbound %q: inbound-mode tunnel self-loop blocked for %s", t.logName(), metadata.RemoteAddress())
	}
	if err = t.ensureStarted(ctx); err != nil {
		return nil, err
	}
	srv := t.currentServer()
	netStack, err := srv.Netstack(ctx)
	if err != nil {
		return nil, err
	}
	v4, v6 := srv.TailscaleIPs()
	options := t.DialOptions()
	options = append(options, dialer.WithResolver(t.dnsResolver))
	options = append(options, dialer.WithNetDialer(dialer.NetDialerFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
		dst, err := netip.ParseAddrPort(address) // the dialer will resolve the domain to ip
		if err != nil {
			return nil, err
		}
		src := v4
		if dst.Addr().Is6() {
			src = v6
		}
		tcpConn, err := netStack.DialContextTCPWithBind(ctx, src, dst)
		if err != nil {
			return nil, err
		}
		return tcpConn, nil
	})))
	var conn net.Conn
	conn, err = dialer.NewDialer(options...).DialContext(ctx, "tcp", metadata.RemoteAddress())
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("conn is nil")
	}
	return NewConn(conn, t), nil
}

func (t *Tailscale) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (_ C.PacketConn, err error) {
	if t.isInboundLoop(metadata) {
		return nil, fmt.Errorf("tailscale outbound %q: inbound-mode tunnel self-loop blocked for %s", t.logName(), metadata.RemoteAddress())
	}
	if err = t.ensureStarted(ctx); err != nil {
		return nil, err
	}
	if err = t.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	srv := t.currentServer()
	v4, v6 := srv.TailscaleIPs()
	src := v4
	if metadata.DstIP.Is6() {
		src = v6
	}
	pc, err := srv.ListenPacket("udp", net.JoinHostPort(src.String(), "0"))
	if err != nil {
		return nil, err
	}
	if pc == nil {
		return nil, errors.New("packetConn is nil")
	}
	return NewPacketConn(pc, t), nil
}

func (t *Tailscale) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	if metadata.Host != "" {
		ip, err := resolveIPWithResolver(ctx, metadata.Host, t.prefer, t.dnsResolver)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
	}
	return nil
}

type tailscaleDNSTransport struct {
	tailscale *Tailscale
}

func (t tailscaleDNSTransport) Address() string {
	return "tailscale://" + t.tailscale.Name()
}

func (t tailscaleDNSTransport) ResetConnection() {}

func (t tailscaleDNSTransport) ExchangeContext(ctx context.Context, msg *D.Msg) (*D.Msg, error) {
	if len(msg.Question) == 0 {
		return nil, errors.New("should have one question at least")
	}
	if err := t.tailscale.ensureStarted(ctx); err != nil {
		return nil, err
	}
	q := msg.Question[0]
	qtypeName, ok := D.TypeToString[q.Qtype]
	if !ok {
		return nil, fmt.Errorf("unsupported query type: %d", q.Qtype)
	}
	lc, err := t.tailscale.currentServer().LocalClient()
	if err != nil {
		return nil, err
	}
	response, _, err := lc.QueryDNS(ctx, q.Name, qtypeName)
	if err != nil {
		return nil, err
	}
	var responseMsg D.Msg
	if err = responseMsg.Unpack(response); err != nil {
		return nil, err
	}
	responseMsg.Id = msg.Id
	return &responseMsg, nil
}

func (t *Tailscale) ProxyInfo() C.ProxyInfo {
	info := t.Base.ProxyInfo()
	info.DialerProxy = t.option.DialerProxy
	return info
}

func (t *Tailscale) IsL3Protocol(metadata *C.Metadata) bool {
	return true
}

func (t *Tailscale) Close() error {
	t.closeOnce.Do(func() {
		t.cancel()
		if t.unregisterDNSResolver != nil {
			t.unregisterDNSResolver()
		}
		t.startMu.Lock()
		t.closed = true
		srv := t.server
		started := t.serverStarted
		t.serverStarted = false
		t.startMu.Unlock()
		if srv != nil && started { // tsnet.Server.Close() must not be called before or concurrently with Start.
			t.closeErr = srv.Close()
		}
	})
	return t.closeErr
}
