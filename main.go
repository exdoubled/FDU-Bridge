//go:build !tun

package main

import (
	"context"
	"crypto"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/containers/winquit/pkg/winquit"
	"github.com/mythologyli/zju-connect/client"
	atrustclient "github.com/mythologyli/zju-connect/client/atrust"
	"github.com/mythologyli/zju-connect/client/atrust/auth"
	"github.com/mythologyli/zju-connect/client/authchallenge"
	easyconnectclient "github.com/mythologyli/zju-connect/client/easyconnect"
	"github.com/mythologyli/zju-connect/configs"
	"github.com/mythologyli/zju-connect/dial"
	"github.com/mythologyli/zju-connect/internal/hook_func"
	"github.com/mythologyli/zju-connect/internal/keylog"
	"github.com/mythologyli/zju-connect/log"
	"github.com/mythologyli/zju-connect/resolve"
	"github.com/mythologyli/zju-connect/service"
	"github.com/mythologyli/zju-connect/stack"
	"github.com/mythologyli/zju-connect/stack/gvisor"
	"github.com/mythologyli/zju-connect/stack/tcptunnel"
	"github.com/mythologyli/zju-connect/stack/tun"
	"github.com/mythologyli/zju-connect/underlay"
	"golang.org/x/crypto/pkcs12"
	"inet.af/netaddr"
)

var conf configs.Config

func main() {
	guiStop := authchallenge.GUIStop()
	if guiStop != nil && runtime.GOOS != "windows" {
		// Let a disconnected stdout return EPIPE so shutdown hooks can run.
		signal.Ignore(syscall.SIGPIPE)
	}
	// initialize also runs GUI tools that can block on a network request.
	lifecycleCtx, stopShutdown := startShutdownContext(context.Background(), guiStop)
	defer stopShutdown()
	if guiStop != nil {
		// A hook or network teardown can ignore cancellation. Allow the
		// normal 10s cleanup budget plus slack, without relying on any pipe.
		disarm := context.AfterFunc(lifecycleCtx, func() {
			time.Sleep(12 * time.Second)
			os.Exit(1)
		})
		defer disarm()
	}
	if exitCode := initialize(lifecycleCtx, os.Args[1:]); exitCode >= 0 {
		os.Exit(exitCode)
	}
	log.SetOutput(authchallenge.BindGUIOutput(lifecycleCtx))

	log.Println("Start ZJU Connect " + zjuConnectVersionString())
	if conf.DebugDump {
		log.EnableDebug()
	}
	if errs := hook_func.ExecInitialFunc(context.Background(), conf); errs != nil {
		for _, err := range errs {
			log.Printf("Initial ZJU-Connect failed: %s", err)
		}
		os.Exit(1)
	}
	if conf.Routing.Enabled {
		if err := runSelective(lifecycleCtx, conf); err != nil {
			log.Printf("FDU routing stopped: %v", err)
			os.Exit(1)
		}
		return
	}
	runTerminalHooks := func() {
		log.Println("Shutdown ZJU-Connect ......")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if errs := hook_func.ExecTerminalFunc(shutdownCtx); errs != nil {
			for _, err := range errs {
				log.Printf("Shutdown ZJU-Connect failed: %s", err)
			}
		} else {
			log.Println("Shutdown ZJU-Connect success, Bye~")
		}
	}
	if lifecycleCtx.Err() != nil {
		runTerminalHooks()
		return
	}
	underlayDialer, underlayErr := underlay.New(underlay.Options{
		InterfaceName:  conf.BindInterface,
		AutoDetect:     conf.AutoDetectInterface,
		DebugPCAPFile:  conf.DebugPCAPFile,
		LocalDNSServer: conf.LocalDNSServer,
	})
	if underlayErr != nil {
		log.Fatalf("Create underlay dialer: %v", underlayErr)
	}
	tlsKeyLogWriter, tlsKeyLogErr := keylog.Open(conf.DebugTLSLogFile)
	if tlsKeyLogErr != nil {
		_ = underlayDialer.Close()
		log.Fatalf("Create TLS key log: %v", tlsKeyLogErr)
	}
	if conf.DebugPCAPFile != "" {
		log.Printf("VPN underlay PCAP capture enabled: %s", conf.DebugPCAPFile)
	}
	if conf.DebugTLSLogFile != "" {
		log.Printf("TLS key logging enabled: %s", conf.DebugTLSLogFile)
	}
	var vpnClient client.Client
	switch conf.Protocol {
	case "easyconnect":
		tlsCert := tls.Certificate{}
		if conf.CertFile != "" {
			p12Data, err := os.ReadFile(conf.CertFile)
			if err != nil {
				log.Fatalf("Read certificate file error: %s", err)
			}

			key, cert, err := pkcs12.Decode(p12Data, conf.CertPassword)
			if err != nil {
				log.Fatalf("Decode certificate file error: %s", err)
			}

			tlsCert = tls.Certificate{
				Certificate: [][]byte{cert.Raw},
				PrivateKey:  key.(crypto.PrivateKey),
				Leaf:        cert,
			}
		}

		vpnClient = easyconnectclient.NewClientContext(lifecycleCtx, easyconnectclient.Options{
			Server: net.JoinHostPort(conf.ServerAddress, strconv.Itoa(conf.ServerPort)),
			Auth: easyconnectclient.AuthOptions{
				Username:      conf.Username,
				Password:      conf.Password,
				TOTPSecret:    conf.TOTPSecret,
				Certificate:   tlsCert,
				GraphCodeFile: conf.GraphCodeFile,
			},
			SessionID:     conf.TwfID,
			TestMultiLine: !conf.DisableMultiLine,
			Resources: easyconnectclient.ResourceOptions{
				Fetch:          !conf.DisableServerConfig,
				IncludeDomains: !conf.SkipDomainResource,
			},
			UnderlayDialer:  underlayDialer,
			TLSKeyLogWriter: tlsKeyLogWriter,
		})

		log.Printf("VPN protocol: %s", conf.Protocol)
		err := vpnClient.(*easyconnectclient.Client).Setup()
		if err != nil {
			vpnClient.(*easyconnectclient.Client).Close()
			_ = underlayDialer.Close()
			if tlsKeyLogWriter != nil {
				_ = tlsKeyLogWriter.Close()
			}
			if lifecycleCtx.Err() != nil {
				runTerminalHooks()
				return
			}
			log.Fatalf("VPN client setup error: %s", err)
		}
		if vpnClient.CanUseTCPTunnel() {
			conf.TCPTunnelMode = true
		}
	case "atrust":
		var err error
		var resourceData []byte

		if conf.ResourceFile != "" {
			resourceData, err = os.ReadFile(conf.ResourceFile)
			if err != nil {
				log.Fatalf("Read resource file error: %s", err)
			}
		}

		var clientData []byte
		if conf.ClientDataFile != "" {
			clientData, err = os.ReadFile(conf.ClientDataFile)
			if err != nil {
				log.Printf("Read client data file error: %s", err)
				log.Println("Will create a new client data file if log in successfully")
			}
			log.Printf("Client data will be saved to %s", conf.ClientDataFile)
		}

		setupOptions, err := aTrustSetupOptions(conf, resourceData, clientData)
		if err != nil {
			log.Fatalf("Configure aTrust login: %v", err)
		}

		vpnClient = atrustclient.NewClient(atrustclient.ClientOptions{
			Session: atrustclient.SessionOptions{
				Username: conf.Username,
				SID:      conf.SID,
				DeviceID: conf.DeviceID,
				SignKey:  conf.SignKey,
			},
			UnderlayDialer:  underlayDialer,
			TLSKeyLogWriter: tlsKeyLogWriter,
		})

		log.Printf("VPN protocol: %s", conf.Protocol)
		if setupOptions.ForceLogin {
			authchallenge.GUIState("authentication")
		}
		clientData, err = vpnClient.(*atrustclient.Client).SetupContext(lifecycleCtx, setupOptions)
		if errors.Is(err, auth.ErrSessionInvalid) {
			authchallenge.GUIState("auth-required")
		}
		if err != nil {
			vpnClient.(*atrustclient.Client).Close()
			_ = underlayDialer.Close()
			if tlsKeyLogWriter != nil {
				_ = tlsKeyLogWriter.Close()
			}
			if lifecycleCtx.Err() != nil {
				runTerminalHooks()
				return
			}
			log.Fatalf("VPN client setup error: %s", err)
		}
	}

	log.Printf("VPN client started")
	if closer, ok := vpnClient.(interface{ Close() }); ok {
		hook_func.RegisterTerminalFunc("CloseVPNClient", func(ctx context.Context) error {
			closer.Close()
			return nil
		})
	}
	hook_func.RegisterTerminalFunc("CloseUnderlayDialer", func(ctx context.Context) error {
		return underlayDialer.Close()
	})
	if tlsKeyLogWriter != nil {
		hook_func.RegisterTerminalFunc("CloseTLSKeyLog", func(ctx context.Context) error {
			return tlsKeyLogWriter.Close()
		})
	}

	ipResources, err := vpnClient.IPResources()
	if err != nil && !conf.DisableServerConfig {
		log.Println("No IP resources")
	}

	ipSet, err := vpnClient.IPSet()
	if err != nil && !conf.DisableServerConfig {
		log.Println("No IP set")
	}

	domainResources, err := vpnClient.DomainResources()
	if err != nil && !conf.DisableServerConfig {
		log.Println("No domain resources")
	}

	dnsResource, err := vpnClient.DNSResource()
	if err != nil && !conf.DisableServerConfig {
		log.Println("No DNS resource")
	}

	if conf.Protocol == "easyconnect" {
		if !conf.DisableZJUConfig {
			if domainResources == nil {
				domainResources = make(client.DomainResources)
			}

			domainResources["zju.edu.cn"] = []client.DomainResource{{
				PortMin:  1,
				PortMax:  65535,
				Protocol: "all",
			}}

			if ipResources == nil {
				ipResources = []client.IPResource{}
			}

			ipResources = append([]client.IPResource{{
				IPMin:    net.ParseIP("10.0.0.0"),
				IPMax:    net.ParseIP("10.255.255.255"),
				PortMin:  1,
				PortMax:  65535,
				Protocol: "all",
			}}, ipResources...)

			ipSetBuilder := netaddr.IPSetBuilder{}
			if ipSet != nil {
				ipSetBuilder.AddSet(ipSet)
			}
			ipSetBuilder.AddPrefix(netaddr.MustParseIPPrefix("10.0.0.0/8"))
			ipSet, _ = ipSetBuilder.IPSet()
		}

		for _, customProxyDomain := range conf.CustomProxyDomain {
			if domainResources != nil {
				domainResources[customProxyDomain] = append(domainResources[customProxyDomain], client.DomainResource{
					PortMin:  1,
					PortMax:  65535,
					Protocol: "all",
				})
			} else {
				domainResources = client.DomainResources{
					customProxyDomain: {{
						PortMin:  1,
						PortMax:  65535,
						Protocol: "all",
					}},
				}
			}
		}
	}

	var vpnStack stack.Stack
	if conf.TCPTunnelMode {
		vpnStack, err = tcptunnel.NewStack(vpnClient)
		if err != nil {
			log.Fatalf("TCP Tunnel stack setup error: %s", err)
		}
	} else if conf.TUNMode {
		vpnTUNStack, err := tun.NewStack(vpnClient, conf.DNSHijack, conf.FakeIP, ipResources)
		if err != nil {
			log.Fatalf("Tun stack setup error, make sure you are root user : %s", err)
		}

		if conf.AddRoute && ipSet != nil {
			for _, prefix := range ipSet.Prefixes() {
				log.Printf("Add route to %s", prefix.String())
				_ = vpnTUNStack.AddRoute(prefix.String())
			}
		} else if !conf.AddRoute && !conf.DisableZJUConfig && conf.Protocol == "easyconnect" {
			log.Println("Add route to 10.0.0.0/8")
			_ = vpnTUNStack.AddRoute("10.0.0.0/8")
		}

		if conf.FakeIP {
			_ = vpnTUNStack.AddRoute("198.18.0.0/16")
		}

		vpnStack = vpnTUNStack
	} else {
		vpnStack, err = gvisor.NewStack(vpnClient)
		if err != nil {
			log.Fatalf("gVisor stack setup error: %s", err)
		}
	}

	useRemoteDNS := !conf.DisableRemoteDNS
	remoteDNSServer := conf.RemoteDNSServer
	policyDNSServers, _ := vpnClient.DNSServers()
	if useRemoteDNS && remoteDNSServer == "auto" {
		remoteDNSServer, err = vpnClient.DNSServer()
		if err != nil {
			useRemoteDNS = false
			remoteDNSServer = "10.10.0.21"
			log.Println("No DNS server provided by server. Disable remote DNS")
		} else {
			log.Printf("Use DNS server %s provided by server", remoteDNSServer)
		}
	}
	secondaryDNSServer := conf.SecondaryDNSServer
	if secondaryDNSServer == "auto" {
		secondaryDNSServer = "114.114.114.114"
		if len(policyDNSServers) > 1 {
			secondaryDNSServer = policyDNSServers[1]
			log.Printf("Use secondary DNS server %s provided by server", secondaryDNSServer)
		}
	}

	vpnResolver := resolve.NewResolver(
		vpnStack,
		remoteDNSServer,
		secondaryDNSServer,
		conf.DNSTTL,
		domainResources,
		dnsResource,
		useRemoteDNS,
	)
	hook_func.RegisterTerminalFunc("CloseResolver", func(ctx context.Context) error {
		vpnResolver.Close()
		return nil
	})

	for _, customDns := range conf.CustomDNSList {
		ipAddr := net.ParseIP(customDns.IP)
		if ipAddr == nil {
			log.Printf("Custom DNS for host name %s is invalid, SKIP", customDns.HostName)
		}
		vpnResolver.SetPermanentDNS(customDns.HostName, ipAddr)
		log.Printf("Add custom DNS: %s -> %s\n", customDns.HostName, customDns.IP)
	}
	localResolver := service.NewDnsServer(vpnResolver, []string{remoteDNSServer, conf.SecondaryDNSServer})
	vpnStack.SetupResolve(localResolver)
	vpnStack.SetupIPPool(vpnResolver.IPPool)

	go vpnStack.Run()

	vpnDialer := dial.NewDialer(vpnStack, vpnResolver, ipResources, conf.ProxyAll, conf.DialDirectProxy)

	if conf.DNSServerBind != "" {
		go service.ServeDNS(conf.DNSServerBind, localResolver)
	}
	if conf.TUNMode {
		clientIP, err := vpnClient.IP()
		if err != nil || clientIP == nil {
			log.Printf("Client IP unavailable, skip DNS binding: %v", err)
		} else {
			go service.ServeDNS(clientIP.String()+":53", localResolver)
		}
	}

	if conf.SocksBind != "" {
		go service.ServeSocks5(conf.SocksBind, vpnDialer, vpnResolver, conf.SocksUser, conf.SocksPasswd)
	}

	if conf.HTTPBind != "" {
		go service.ServeHTTP(conf.HTTPBind, vpnDialer)
	}

	if conf.ShadowsocksURL != "" {
		go service.ServeShadowsocks(vpnDialer, conf.ShadowsocksURL)
	}

	for _, portForwarding := range conf.PortForwardingList {
		switch portForwarding.NetworkType {
		case "tcp":
			go service.ServeTCPForwarding(vpnDialer.Dial, portForwarding.BindAddress, portForwarding.RemoteAddress)
		case "udp":
			go service.ServeUDPForwarding(vpnStack, portForwarding.BindAddress, portForwarding.RemoteAddress)
		default:
			log.Printf("Port forwarding: unknown network type %s. Aborting", portForwarding.NetworkType)
		}
	}

	if !conf.DisableKeepAlive {
		if conf.KeepAliveURL == "" && !useRemoteDNS {
			log.Println("Keep alive is disabled because remote DNS is disabled, and no KeepAliveURL is provided")
		} else {
			keepAliveCtx, keepAliveCancel := context.WithCancel(lifecycleCtx)
			hook_func.RegisterTerminalFunc("CloseKeepAlive", func(ctx context.Context) error {
				keepAliveCancel()
				return nil
			})
			go service.KeepAlive(keepAliveCtx, vpnResolver, vpnDialer, conf.KeepAliveURL)
		}
	}

	if lifecycleCtx.Err() == nil {
		authchallenge.GUIState("connected")
		<-lifecycleCtx.Done()
	}
	runTerminalHooks()
}

func startShutdownContext(parent context.Context, guiStop <-chan struct{}) (context.Context, func()) {
	done := make(chan os.Signal, 1)
	if runtime.GOOS == "windows" {
		signal.Notify(done, syscall.SIGINT)
		winquit.SimulateSigTermOnQuit(done)
	} else {
		signal.Notify(done, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	}
	return watchShutdownSignals(parent, done, guiStop, func() { signal.Stop(done) })
}

func watchShutdownSignals(parent context.Context, sigCh <-chan os.Signal, guiStop <-chan struct{}, stopSignals func()) (context.Context, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	var stopOnce sync.Once
	releaseSignals := func() {
		stopOnce.Do(func() {
			if stopSignals != nil {
				stopSignals()
			}
		})
	}
	go func() {
		defer releaseSignals()
		select {
		case <-sigCh:
			releaseSignals()
			cancel()
		case <-guiStop:
			releaseSignals()
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		releaseSignals()
		cancel()
	}
}
