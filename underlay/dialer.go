package underlay

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"time"

	tun "github.com/mythologyli/sing-tun"
	"github.com/mythologyli/zju-connect/internal/platformdialer"
	"github.com/mythologyli/zju-connect/log"
	"github.com/sagernet/sing/common/logger"
)

// Dialer creates connections on the interface that was used to reach the VPN
// server before the TUN interface was installed. This prevents VPN underlay
// connections from being captured by the TUN interface itself.
type Dialer struct {
	mu             sync.RWMutex
	interfaceName  string
	autoDetect     bool
	excludedIPs    []net.IP
	requireBound   bool
	capture        *pcapCapture
	localDNSServer string
	addresses      addressCache
}

// Options configures a Dialer.
type Options struct {
	// InterfaceName explicitly selects the interface used by underlay sockets.
	// It takes precedence over AutoDetect.
	InterfaceName string
	AutoDetect    bool
	// DebugPCAPFile records application-visible TCP traffic on underlay sockets.
	DebugPCAPFile string
	// LocalDNSServer overrides the system DNS for VPN server hostname resolution.
	// It must be an IP address with an optional port.
	LocalDNSServer string
}

// New creates an underlay dialer. With no options, interface auto-detection is
// enabled. The caller must close the returned dialer.
func New(options ...Options) (*Dialer, error) {
	option := Options{AutoDetect: true}
	if len(options) > 0 {
		option = options[0]
	}
	d := &Dialer{autoDetect: option.AutoDetect}
	localDNSServer, err := normalizeLocalDNSServer(option.LocalDNSServer)
	if err != nil {
		return nil, err
	}
	d.localDNSServer = localDNSServer
	if option.InterfaceName != "" {
		d.updateInterfaceName(option.InterfaceName)
		d.autoDetect = false
	}
	if option.DebugPCAPFile != "" {
		capture, err := newPCAPCapture(option.DebugPCAPFile)
		if err != nil {
			return nil, fmt.Errorf("initialize underlay PCAP capture: %w", err)
		}
		d.capture = capture
	}
	return d, nil
}

// Close flushes and closes the optional packet capture.
func (d *Dialer) Close() error {
	if d == nil {
		return nil
	}
	if d.capture != nil {
		return d.capture.Close()
	}
	return nil
}

// InterfaceName returns the currently selected underlay interface.
func (d *Dialer) InterfaceName() string {
	if d == nil {
		return ""
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.interfaceName
}

// Prepare selects the physical interface before a system TUN changes routes.
func (d *Dialer) Prepare(address string) error {
	if d.ensureInterface(address) == "" {
		return fmt.Errorf("no usable physical interface before starting TUN")
	}
	return nil
}

// ExcludeIP prevents an interface carrying ip from being selected as the
// underlay. VPN clients use this to exclude their own TUN interface.
func (d *Dialer) ExcludeIP(ip net.IP) {
	if d == nil || ip == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.excludedIPs = append(d.excludedIPs, append(net.IP(nil), ip...))
	d.requireBound = true
}

// DialContext connects through the selected underlay interface.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if d == nil {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	interfaceName := d.ensureInterface(address)
	d.mu.RLock()
	autoDetect := d.autoDetect
	requireBound := d.requireBound
	d.mu.RUnlock()
	if autoDetect && requireBound && interfaceName == "" {
		interfaceName = d.refreshInterface()
		if interfaceName == "" {
			return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("no usable underlay interface")}
		}
	}

	conn, err := d.dialHost(ctx, network, address, interfaceName)
	if err == nil {
		return d.wrapCapture(conn), nil
	}
	if ctx.Err() != nil {
		return nil, err
	}

	refreshedInterface := d.refreshInterface()
	if refreshedInterface == "" || refreshedInterface == interfaceName {
		return nil, err
	}

	conn, retryErr := d.dialHost(ctx, network, address, refreshedInterface)
	if retryErr != nil {
		return nil, fmt.Errorf("dial underlay via %q failed after %q failed: %w", refreshedInterface, interfaceName, retryErr)
	}
	return d.wrapCapture(conn), nil
}

// dialHost dials normally, then retries a hostname through the address cache
// and DNS over HTTPS when the system or adapter resolver cannot reach it.
func (d *Dialer) dialHost(ctx context.Context, network, address, interfaceName string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	if net.ParseIP(host) != nil {
		return dialOnInterface(ctx, network, address, interfaceName, d.localDNSServer)
	}
	if ip := d.addresses.preferCached(host, time.Now()); ip != nil {
		// The resolver failed moments ago; do not wait for it on every dial.
		_, port, _ := net.SplitHostPort(address)
		conn, err := dialOnInterface(ctx, network, net.JoinHostPort(ip.String(), port), interfaceName, d.localDNSServer)
		if err == nil {
			return conn, nil
		}
	}
	// A blocked resolver can stall until the caller's deadline; keep part of
	// the budget for the fallback.
	primaryCtx, cancel := context.WithTimeout(ctx, primaryDialBudget(ctx))
	conn, err := dialOnInterface(primaryCtx, network, address, interfaceName, d.localDNSServer)
	cancel()
	if err == nil {
		d.addresses.rememberRemote(host, conn)
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	d.addresses.resolverFailed(time.Now())
	return dialFallback(ctx, &d.addresses, network, address, interfaceName, err)
}

func primaryDialBudget(ctx context.Context) time.Duration {
	budget := 4 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	return budget
}

var dialFallback = fallbackDial

func (d *Dialer) ensureInterface(address string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.autoDetect || d.interfaceName != "" {
		return d.interfaceName
	}
	if interfaceName := detectInterface(address); usableInterface(interfaceName, d.excludedIPs) {
		d.updateInterfaceName(interfaceName)
	}
	return d.interfaceName
}

func (d *Dialer) updateInterfaceName(interfaceName string) {
	if interfaceName == "" || interfaceName == d.interfaceName {
		return
	}
	d.interfaceName = interfaceName
	log.Printf("Underlay interface: %s", interfaceName)
}

func (d *Dialer) wrapCapture(conn net.Conn) net.Conn {
	if d.capture == nil {
		return conn
	}
	return d.capture.Wrap(conn)
}

func dialContextOnInterface(ctx context.Context, network, address, interfaceName, localDNSServer string) (net.Conn, error) {
	dialer := &platformdialer.Dialer{InterfaceName: interfaceName}
	if runtime.GOOS == "windows" && interfaceName != "" && localDNSServer == "" && network != "tcp6" && network != "udp6" {
		// A TUN may block application DNS sockets while Windows DNS still works.
		// Try real IPv4 answers with bound sockets, preserving the total deadline
		// and a share of its budget for the physical DNS fallback below.
		host, port, err := net.SplitHostPort(address)
		if err == nil && net.ParseIP(host) == nil {
			lookupTimeout := 3 * time.Second
			if deadline, ok := ctx.Deadline(); ok {
				lookupTimeout = min(lookupTimeout, time.Until(deadline)/2)
			}
			lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
			addresses, _ := net.DefaultResolver.LookupIP(lookupCtx, "ip4", host)
			cancel()
			var candidates []net.IP
			for _, ip := range addresses {
				ipv4 := ip.To4()
				if ipv4 == nil || ipv4[0] == 198 && (ipv4[1] == 18 || ipv4[1] == 19) {
					continue
				}
				candidates = append(candidates, ipv4)
			}
			for i, ip := range candidates {
				timeout := 3 * time.Second
				if deadline, ok := ctx.Deadline(); ok {
					timeout = time.Until(deadline) / time.Duration(len(candidates)-i+1)
				}
				attemptCtx, cancel := context.WithTimeout(ctx, timeout)
				conn, err := dialer.DialContext(attemptCtx, network, net.JoinHostPort(ip.String(), port))
				cancel()
				if err == nil {
					return conn, nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
	}
	if interfaceName != "" || localDNSServer != "" {
		dialer.Resolver = newUnderlayResolver(interfaceName, localDNSServer)
	}
	return dialer.DialContext(ctx, network, address)
}

func newUnderlayResolver(interfaceName, localDNSServer string) *net.Resolver {
	dnsServer := localDNSServer
	if runtime.GOOS == "windows" && dnsServer == "" {
		// Query the physical adapter's resolver rather than a TUN fake-IP DNS.
		dnsServer = interfaceDNSServer(interfaceName)
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, systemDNSServer string) (net.Conn, error) {
			target := systemDNSServer
			if dnsServer != "" {
				target = dnsServer
			}
			boundInterface := interfaceName
			// When adapter DNS cannot be identified, system DNS may point at
			// the TUN adapter and must remain reachable through its own route.
			if isLoopbackAddress(target) || runtime.GOOS == "windows" && dnsServer == "" {
				boundInterface = ""
			}
			dialer := &platformdialer.Dialer{InterfaceName: boundInterface}
			return dialer.DialContext(ctx, network, target)
		},
	}
}

var interfaceDNSServer = systemInterfaceDNSServer

func isLoopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func normalizeLocalDNSServer(address string) (string, error) {
	if address == "" {
		return "", nil
	}
	if ip := net.ParseIP(address); ip != nil {
		return net.JoinHostPort(address, "53"), nil
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil {
		return "", fmt.Errorf("local DNS server must be an IP address with an optional port: %q", address)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", fmt.Errorf("invalid local DNS server port in %q", address)
	}
	return net.JoinHostPort(host, port), nil
}

var dialOnInterface = dialContextOnInterface

// DialTimeout connects through the underlay with the provided timeout.
func (d *Dialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func detectInterface(targetAddress string) string {
	if interfaceName := findDefaultInterface(); usableInterface(interfaceName, nil) {
		return interfaceName
	}

	// This fallback is primarily for platforms without a default-interface
	// monitor. The first DialContext runs before the TUN interface is installed.
	host, port, err := net.SplitHostPort(targetAddress)
	if err != nil {
		host = targetAddress
		port = "443"
	}
	conn, err := net.DialTimeout("udp", net.JoinHostPort(host, port), 3*time.Second)
	if err != nil {
		return ""
	}
	localIP := conn.LocalAddr().(*net.UDPAddr).IP
	_ = conn.Close()

	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch value := addr.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ip != nil && ip.Equal(localIP) {
				if usableInterface(iface.Name, nil) {
					return iface.Name
				}
				return ""
			}
		}
	}
	return ""
}

func (d *Dialer) refreshInterface() string {
	d.mu.RLock()
	autoDetect := d.autoDetect
	d.mu.RUnlock()
	if !autoDetect {
		return ""
	}

	interfaceName := findDefaultInterface()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !usableInterface(interfaceName, d.excludedIPs) {
		return ""
	}
	d.updateInterfaceName(interfaceName)
	return interfaceName
}

var findDefaultInterface = detectDefaultInterface

func detectDefaultInterface() string {
	networkMonitor, err := tun.NewNetworkUpdateMonitor(logger.NOP())
	if err != nil {
		return ""
	}
	if err := networkMonitor.Start(); err != nil {
		_ = networkMonitor.Close()
		return ""
	}
	defer networkMonitor.Close()

	interfaceMonitor, err := tun.NewDefaultInterfaceMonitor(networkMonitor, logger.NOP(), tun.DefaultInterfaceMonitorOptions{OverrideAndroidVPN: true})
	if err != nil {
		return ""
	}
	if err := interfaceMonitor.Start(); err != nil {
		_ = interfaceMonitor.Close()
		return ""
	}
	defer interfaceMonitor.Close()

	return interfaceMonitor.DefaultInterfaceName(netip.IPv4Unspecified())
}

func usableInterface(interfaceName string, excludedIPs []net.IP) bool {
	if interfaceName == "" {
		return false
	}
	iface, err := net.InterfaceByName(interfaceName)
	if err != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return false
	}
	if len(excludedIPs) == 0 {
		return true
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, address := range addresses {
		var interfaceIP net.IP
		switch value := address.(type) {
		case *net.IPNet:
			interfaceIP = value.IP
		case *net.IPAddr:
			interfaceIP = value.IP
		}
		for _, excludedIP := range excludedIPs {
			if interfaceIP != nil && interfaceIP.Equal(excludedIP) {
				return false
			}
		}
	}
	return true
}
