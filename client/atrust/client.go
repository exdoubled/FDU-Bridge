package atrust

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/mythologyli/zju-connect/client"
	"github.com/mythologyli/zju-connect/client/atrust/auth"
	"github.com/mythologyli/zju-connect/client/authchallenge"
	"github.com/mythologyli/zju-connect/internal/ipresource"
	"github.com/mythologyli/zju-connect/internal/keylog"
	"github.com/mythologyli/zju-connect/log"
	"github.com/mythologyli/zju-connect/underlay"
	"inet.af/netaddr"
)

type SessionOptions struct {
	Username string
	SID      string
	DeviceID string
	SignKey  string
}

type ClientOptions struct {
	Session         SessionOptions
	UnderlayDialer  client.UnderlayDialer
	TLSKeyLogWriter io.Writer
	// OnSessionInvalid replaces process exit for an opt-in embedded router.
	OnSessionInvalid func(error)
	// OnConnectionState reports loss/restoration of established L3 transports.
	// The owner decides when its stack is ready to publish a connected state.
	OnConnectionState func(connected bool)
}

type SetupOptions struct {
	ServerAddress            string
	ServerPort               int
	LoginMethod              auth.LoginMethod
	TOTPSecret               string
	ClientData               []byte
	ResourceData             []byte
	BestNodesRefreshInterval time.Duration
	ChallengeHandler         authchallenge.Handler
	SessionRefreshInterval   time.Duration
	SaveClientData           func([]byte) error
	// OnAuthenticated retains successful auth in memory even if tunnel setup
	// subsequently fails. Persistent saves still follow successful setup.
	OnAuthenticated func([]byte)
	// ResumeOnly validates existing credentials without interactive login.
	ResumeOnly bool
	// ForceLogin discards session credentials in memory, preserving device data.
	ForceLogin bool
}

type Client struct {
	Username     string
	SID          string
	DeviceID     string
	ConnectionID string
	SignKey      string

	sessionMu         sync.RWMutex
	sessionErr        error
	refreshDone       chan struct{}
	onSessionInvalid  func(error)
	onConnectionState func(bool)
	connectionMu      sync.Mutex
	reconnecting      map[string]bool
	connectionWake    chan struct{}

	serverAddress   string
	ipResources     []client.IPResource
	resourceIndex   *ipresource.Index
	domainResources client.DomainResources
	ipSet           *netaddr.IPSet
	dnsResource     map[string][]net.IP
	dnsServer       string
	dnsServers      []string

	MajorNodeGroup   string
	NodeGroups       map[string]NodeGroup
	BestNodes        map[string]string
	BestNodesRWMutex sync.RWMutex

	ipMu sync.RWMutex
	ip   net.IP // Client IP

	ipUpdateMu      sync.RWMutex
	ipUpdateHandler func(net.IP) error

	l3Tunnel   *L3Tunnel
	l3TunnelMu sync.Mutex

	lifecycleCtx     context.Context
	lifecycleCancel  context.CancelFunc
	closeOnce        sync.Once
	underlayDialer   client.UnderlayDialer
	tlsKeyLogWriter  io.Writer
	tcpTunnelZeroRTT bool
}

func NewClient(options ClientOptions) *Client {
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	c := &Client{
		onSessionInvalid:  options.OnSessionInvalid,
		onConnectionState: options.OnConnectionState,
		Username:          options.Session.Username,
		SID:               options.Session.SID,
		DeviceID:          options.Session.DeviceID,
		SignKey:           options.Session.SignKey,
		underlayDialer:    options.UnderlayDialer,
		tlsKeyLogWriter:   options.TLSKeyLogWriter,
		lifecycleCtx:      lifecycleCtx,
		lifecycleCancel:   lifecycleCancel,
	}
	if c.onConnectionState != nil {
		c.connectionWake = make(chan struct{}, 1)
		go c.reportConnectionStates()
	}
	return c
}

func (c *Client) canResume(resourceData []byte) bool {
	return c.SID != "" && c.DeviceID != "" && resourceData != nil
}

func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.lifecycleCancel()
		if c.refreshDone != nil {
			<-c.refreshDone
		}
		c.l3TunnelMu.Lock()
		tunnel := c.l3Tunnel
		c.l3TunnelMu.Unlock()
		if tunnel != nil {
			tunnel.Close()
		}
	})
}

func (c *Client) IP() (net.IP, error) {
	c.ipMu.RLock()
	defer c.ipMu.RUnlock()
	if c.ip == nil {
		return nil, errors.New("IP not available")
	}

	return append(net.IP(nil), c.ip.To4()...), nil
}

func (c *Client) setIP(ip net.IP) {
	c.ipMu.Lock()
	c.ip = append(net.IP(nil), ip...)
	c.ipMu.Unlock()
}

func (c *Client) SetIPUpdateHandler(handler func(net.IP) error) {
	c.ipUpdateMu.Lock()
	c.ipUpdateHandler = handler
	c.ipUpdateMu.Unlock()
}

func (c *Client) applyIPUpdate(ip net.IP) error {
	c.ipUpdateMu.RLock()
	handler := c.ipUpdateHandler
	c.ipUpdateMu.RUnlock()
	if handler == nil {
		return errors.New("network stack does not support virtual IP updates")
	}
	return handler(append(net.IP(nil), ip...))
}

func (c *Client) IPSet() (*netaddr.IPSet, error) {
	if c.ipSet == nil {
		return nil, errors.New("IP set not available")
	}

	return c.ipSet, nil
}

func (c *Client) IPResources() ([]client.IPResource, error) {
	if c.ipResources == nil {
		return nil, errors.New("IP resources not available")
	}

	return c.ipResources, nil
}

func (c *Client) DomainResources() (client.DomainResources, error) {
	if c.domainResources == nil {
		return nil, errors.New("domain resources not available")
	}

	return c.domainResources, nil
}

func (c *Client) DNSResource() (map[string][]net.IP, error) {
	if c.dnsResource == nil {
		return nil, errors.New("DNS resource not available")
	}

	return c.dnsResource, nil
}

func (c *Client) DNSServer() (string, error) {
	if c.dnsServer == "" {
		return "", errors.New("DNS server not available")
	}

	return c.dnsServer, nil
}

func (c *Client) DNSServers() ([]string, error) {
	if len(c.dnsServers) == 0 {
		return nil, errors.New("DNS servers not available")
	}
	return append([]string(nil), c.dnsServers...), nil
}

func randHex(n int) string {
	numBytes := (n + 1) / 2
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return strings.ToUpper(hex.EncodeToString(b)[:n])
}

func GetAuthInfoList(serverAddress string, serverPort int, bindInterface string, autoDetectInterface bool, localDNSServer, debugTLSLogFile string) (authInfo []auth.AuthInfo, err error) {
	return GetAuthInfoListContext(context.Background(), serverAddress, serverPort, bindInterface, autoDetectInterface, localDNSServer, debugTLSLogFile)
}

func GetAuthInfoListContext(ctx context.Context, serverAddress string, serverPort int, bindInterface string, autoDetectInterface bool, localDNSServer, debugTLSLogFile string) (authInfo []auth.AuthInfo, err error) {
	var serverHost string
	if serverPort == 443 {
		serverHost = serverAddress
	} else {
		serverHost = fmt.Sprintf("%s:%d", serverAddress, serverPort)
	}
	dialer, err := newUnderlayDialer(bindInterface, autoDetectInterface, localDNSServer)
	if err != nil {
		return nil, err
	}
	defer dialer.Close()
	tlsKeyLogWriter, err := keylog.Open(debugTLSLogFile)
	if err != nil {
		return nil, fmt.Errorf("open TLS key log: %w", err)
	}
	defer func() {
		if tlsKeyLogWriter != nil {
			if closeErr := tlsKeyLogWriter.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close TLS key log: %w", closeErr))
			}
		}
	}()
	sess := auth.NewSessionContext(ctx, serverHost, tlsKeyLogWriter, dialer.DialContext)
	defer sess.Close()
	return sess.GetAuthInfoList()
}

func (c *Client) CanUseTCPTunnel() bool {
	return true
}

func (c *Client) NewL3Conn() (io.ReadWriteCloser, error) {
	c.l3TunnelMu.Lock()
	tunnel := c.l3Tunnel
	c.l3TunnelMu.Unlock()
	if tunnel == nil {
		return nil, errors.New("L3 tunnel not initialized")
	}
	return tunnel.NewL3Conn()
}

func SetTrusted(serverAddress string, serverPort int, authData []byte, trusted bool, bindInterface string, autoDetectInterface bool, localDNSServer, debugTLSLogFile string) (err error) {
	return SetTrustedContext(context.Background(), serverAddress, serverPort, authData, trusted, bindInterface, autoDetectInterface, localDNSServer, debugTLSLogFile)
}

func SetTrustedContext(ctx context.Context, serverAddress string, serverPort int, authData []byte, trusted bool, bindInterface string, autoDetectInterface bool, localDNSServer, debugTLSLogFile string) (err error) {
	var clientAuthData auth.ClientAuthData
	if authData != nil {
		err := json.Unmarshal(authData, &clientAuthData)
		if err != nil {
			log.Println("Error parsing client data:", err)
			return err
		}
	}
	log.DebugPrintf("Given auth data: %+v", clientAuthData)

	if clientAuthData.DeviceID == "" {
		clientAuthData.DeviceID = strings.ToLower(randHex(32))
	}

	var serverHost string
	if serverPort == 443 {
		serverHost = serverAddress
	} else {
		serverHost = fmt.Sprintf("%s:%d", serverAddress, serverPort)
	}
	dialer, err := newUnderlayDialer(bindInterface, autoDetectInterface, localDNSServer)
	if err != nil {
		return err
	}
	defer dialer.Close()
	tlsKeyLogWriter, err := keylog.Open(debugTLSLogFile)
	if err != nil {
		return fmt.Errorf("open TLS key log: %w", err)
	}
	defer func() {
		if tlsKeyLogWriter != nil {
			if closeErr := tlsKeyLogWriter.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close TLS key log: %w", closeErr))
			}
		}
	}()
	sess := auth.NewSessionContext(ctx, serverHost, tlsKeyLogWriter, dialer.DialContext)
	defer sess.Close()

	if _, err := sess.Login(nil, auth.LoginOptions{
		DeviceID: clientAuthData.DeviceID,
		Cookies:  clientAuthData.Cookies,
	}); err != nil {
		return err
	}
	result, err := sess.QueryDevice()
	if err != nil {
		return err
	}

	if trusted {
		if result.DeviceTrusted {
			log.Println("Device already trusted, skipping")
			return nil
		}
		return sess.TrustDevice([]string{result.SelfID})
	} else {
		if !result.DeviceTrusted {
			log.Println("Device already untrusted, skipping")
			return nil
		}
		return sess.UntrustDevice([]string{result.SelfID})
	}
}

func (c *Client) Setup(options SetupOptions) ([]byte, error) {
	if options.ForceLogin {
		authchallenge.GUIState("authentication")
	}
	data, err := c.SetupContext(context.Background(), options)
	if errors.Is(err, auth.ErrSessionInvalid) {
		authchallenge.GUIState("auth-required")
	}
	return data, err
}

func (c *Client) SetupContext(ctx context.Context, options SetupOptions) ([]byte, error) {
	setupCtx, cancelSetup := context.WithCancel(ctx)
	defer cancelSetup()
	stopLifecycleCancellation := context.AfterFunc(c.lifecycleCtx, cancelSetup)
	defer stopLifecycleCancellation()
	if err := setupCtx.Err(); err != nil {
		return nil, err
	}
	if c.underlayDialer == nil {
		return nil, errors.New("underlay dialer is required")
	}
	c.serverAddress = options.ServerAddress

	var clientAuthData auth.ClientAuthData
	if options.ClientData != nil {
		if err := json.Unmarshal(options.ClientData, &clientAuthData); err != nil {
			log.Println("Error parsing client data:", err)
			return nil, err
		}
	}
	log.DebugPrintf("Given auth data: %+v", clientAuthData)
	if clientAuthData.DeviceID == "" && c.DeviceID != "" {
		clientAuthData.DeviceID = c.DeviceID
	}
	if options.ForceLogin {
		c.clearSessionCredentials(&clientAuthData)
	}
	if options.ChallengeHandler == nil {
		options.ChallengeHandler = authchallenge.DefaultHandlerContext(setupCtx)
	}

	var authServerHost string
	if options.ServerPort == 443 {
		authServerHost = options.ServerAddress
	} else {
		authServerHost = fmt.Sprintf("%s:%d", options.ServerAddress, options.ServerPort)
	}
	sess := auth.NewSessionContext(setupCtx, authServerHost, c.tlsKeyLogWriter, c.underlayDialer.DialContext)
	context.AfterFunc(c.lifecycleCtx, sess.Close)
	serverVersionInfo, manifestErr := sess.ServerVersionInfo()
	serverVersionInfo, err := resolveServerVersionInfo(clientAuthData.ServerVersionInfo, serverVersionInfo, manifestErr)
	if err != nil {
		return nil, err
	}
	if manifestErr != nil {
		log.Printf("Failed to refresh aTrust server manifest, using cached version: %v", manifestErr)
	}
	clientAuthData.ServerVersionInfo = serverVersionInfo
	parsedServerVersion, err := auth.ParseServerVersionInfo(serverVersionInfo)
	if err != nil {
		return nil, err
	}
	c.tcpTunnelZeroRTT = parsedServerVersion.TCPTunnelZeroRTT()
	log.Printf("aTrust TCP tunnel zero-RTT: %t", c.tcpTunnelZeroRTT)
	var lastAuthData []byte
	snapshotAuth := func() ([]byte, error) {
		snapshot, err := sess.Snapshot()
		if err != nil {
			return nil, err
		}
		c.setSessionSID(snapshot.SID, nil)
		clientAuthData.DeviceID = c.DeviceID
		clientAuthData.Cookies = snapshot.Cookies
		data, err := json.Marshal(clientAuthData)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal client data: %w", err)
		}
		if options.OnAuthenticated != nil && !bytes.Equal(lastAuthData, data) {
			lastAuthData = append(lastAuthData[:0], data...)
			options.OnAuthenticated(data)
		}
		return data, nil
	}

	resourceData := options.ResourceData
	if options.ForceLogin {
		resourceData = nil
	}
	if options.ResumeOnly || c.canResume(resourceData) {
		log.Println("Skipping login")
		if c.DeviceID == "" {
			c.DeviceID = clientAuthData.DeviceID
		}
		if c.DeviceID == "" || (c.SID == "" && len(clientAuthData.Cookies) == 0) {
			return nil, auth.ErrSessionInvalid
		}

		c.ConnectionID = buildConnectionID(c.DeviceID)
		if c.SignKey == "" {
			c.SignKey = randHex(64)
		}
		sess.Restore(c.DeviceID, c.SID, clientAuthData.Cookies)
		if options.ResumeOnly {
			if _, err := sess.Refresh(setupCtx); err != nil {
				return nil, err
			}
			if resourceData == nil {
				if options.OnAuthenticated != nil {
					if _, err := snapshotAuth(); err != nil {
						return nil, err
					}
				}
				resourceData, err = sess.ClientResource()
				if err != nil {
					return nil, err
				}
			}
		}
	} else {
		if clientAuthData.DeviceID == "" {
			clientAuthData.DeviceID = strings.ToLower(randHex(32))
		}
		c.DeviceID = clientAuthData.DeviceID
		c.ConnectionID = buildConnectionID(c.DeviceID)
		c.SignKey = randHex(64)

		if options.LoginMethod == nil {
			log.Println("No auth type specified, trying to skip auth")
		}

		loginResult, err := sess.Login(options.LoginMethod, auth.LoginOptions{
			DeviceID:         c.DeviceID,
			Cookies:          clientAuthData.Cookies,
			TOTPSecret:       options.TOTPSecret,
			ChallengeHandler: options.ChallengeHandler,
		})
		if err != nil {
			log.Println("Login error:", err)
			return nil, err
		}
		c.Username = loginResult.Username
		if options.OnAuthenticated != nil {
			if _, err := snapshotAuth(); err != nil {
				return nil, err
			}
		}

		resourceData, err = sess.ClientResource()
		if err != nil {
			log.Println("Error fetching client resource:", err)
			return nil, err
		}

	}
	authData, err := snapshotAuth()
	if err != nil {
		return nil, err
	}

	err = c.parseResource(resourceData)
	if err != nil {
		return nil, err
	}

	log.DebugPrintf("SID: %s, DeviceID: %s, ConnectionID: %s, SignKey: %s", c.SID, c.DeviceID, c.ConnectionID, c.SignKey)

	c.BestNodes = getBestNodes(setupCtx, c.NodeGroups, c.underlayDialer.DialContext, c.tlsKeyLogWriter)
	if err := setupCtx.Err(); err != nil {
		return nil, err
	}

	err = c.getIP(setupCtx)
	if err != nil {
		return nil, err
	}
	c.underlayDialer.ExcludeIP(c.ip)

	if err := setupCtx.Err(); err != nil {
		return nil, err
	}
	l3Tunnel, err := NewL3Tunnel(c)
	if err != nil {
		return nil, fmt.Errorf("failed to create L3 tunnel: %w", err)
	}
	c.l3TunnelMu.Lock()
	c.l3Tunnel = l3Tunnel
	c.l3TunnelMu.Unlock()
	if options.SaveClientData != nil {
		if err := options.SaveClientData(authData); err != nil {
			return nil, fmt.Errorf("failed to save client data: %w", err)
		}
	}
	if options.SessionRefreshInterval > 0 {
		c.startSessionRefresh(sess.Refresh, clientAuthData, options.SaveClientData, options.SessionRefreshInterval)
	}

	if options.BestNodesRefreshInterval > 0 {
		go c.updateBestNodes(c.lifecycleCtx, options.BestNodesRefreshInterval)
	}

	return authData, nil
}

func (c *Client) clearSessionCredentials(data *auth.ClientAuthData) {
	c.setSessionSID("", nil)
	c.SignKey = ""
	data.Cookies = nil
}

func (c *Client) setTransportReconnecting(group string, reconnecting bool) {
	if c.onConnectionState == nil || c.lifecycleCtx.Err() != nil {
		return
	}
	c.connectionMu.Lock()
	wasReconnecting := len(c.reconnecting) != 0
	if reconnecting {
		if c.reconnecting == nil {
			c.reconnecting = make(map[string]bool)
		}
		c.reconnecting[group] = true
	} else {
		delete(c.reconnecting, group)
	}
	changed := (len(c.reconnecting) != 0) != wasReconnecting
	c.connectionMu.Unlock()
	if changed {
		c.PublishConnectionState()
	}
}

// PublishConnectionState also replays losses observed before the owner's stack
// was ready. The callback runs on one worker, never under tunnel/state locks.
func (c *Client) PublishConnectionState() {
	select {
	case c.connectionWake <- struct{}{}:
	default:
	}
}

func (c *Client) reportConnectionStates() {
	for {
		select {
		case <-c.lifecycleCtx.Done():
			return
		case <-c.connectionWake:
		}
		if c.lifecycleCtx.Err() != nil {
			return
		}
		c.connectionMu.Lock()
		connected := len(c.reconnecting) == 0
		c.connectionMu.Unlock()
		c.onConnectionState(connected)
	}
}

func newUnderlayDialer(bindInterface string, autoDetectInterface bool, localDNSServer string) (*underlay.Dialer, error) {
	return underlay.New(underlay.Options{
		InterfaceName:  bindInterface,
		AutoDetect:     autoDetectInterface,
		LocalDNSServer: localDNSServer,
	})
}

func resolveServerVersionInfo(cached, fetched []byte, fetchErr error) ([]byte, error) {
	if fetchErr == nil {
		return fetched, nil
	}
	if len(cached) == 0 {
		return nil, fmt.Errorf("failed to acquire aTrust server manifest: %w", fetchErr)
	}
	return cached, nil
}

func buildConnectionID(deviceID string) string {
	sum := md5.Sum([]byte(deviceID))
	return fmt.Sprintf("%X-%d", sum, time.Now().UnixMicro())
}
