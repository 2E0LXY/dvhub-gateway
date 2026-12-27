package main

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const BasePort = 62031
const MaxUsers = 8
const LocalMasterPort = 62030

// LocalMasterTG is the only talkgroup the local DMR master bridges.
const LocalMasterTG = 23530

const gatewaySocketPath = "/run/dvhub/gateway.sock"

const (
	ysfConfigPath          = "/etc/ysfreflector/YSFReflector.ini"
	ysfIdentityLockPath    = "/var/lib/dvgateway/ysf-identity.lock"
	ysfDVRefRegisteredPath = "/var/lib/dvgateway/ysf-dvref-registration"
	dvrefTokenPath         = "/etc/dvhub/dvref.token"
	refCheckTokenPath      = "/etc/dvhub/refcheck.token"
	ysf2dmrConfigPath      = "/var/lib/dvgateway/ysf2dmr-runtime.ini"
	dmrHostsPath           = "/var/lib/dvgateway/DMR_Hosts.txt"
	brandMeisterTokenPath  = "/etc/dvhub/brandmeister-api.token"
	yorkshireConfigPath    = "/etc/dvhub/yorkshire-conference.json"
	yorkshirePausedPath    = "/var/lib/dvgateway/yorkshire-conference.paused"
	localMasterSecretPath  = "/etc/dvhub/local-master.secret"
	vocoderTargetsPath     = "/etc/dvhub/vocoder-targets.txt"
	qrzSecretPath          = "/etc/dvhub/qrz.secret.json"
	allStarSecretStagePath = "/var/lib/dvgateway/allstar-node.secret"
	echoLinkStagePath      = "/var/lib/dvgateway/echolink.secret.json"
	gatewayConfigPath      = "/etc/dvhub/gateway.json"
	ysfNetworkName         = "YORKSHIRELINK"
	ysfDescription         = "YORKSHIRE HUB"
	xlxDisplayName         = "XLXYOR"
	xlxProtocolID          = "XLXYOR"
)

const (
	authDisconnected = iota
	authWaitingLogin
	authWaitingAuthorisation
	authWaitingConfig
	authWaitingOptions
	authRunning
)

var upgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host == r.Host
}}

type WSClient struct {
	conn      *websocket.Conn
	user      string
	send      chan WSMessage
	done      chan struct{}
	closeOnce sync.Once
}

type WSMessage struct {
	messageType int
	data        []byte
}

type wsTicket struct {
	user      string
	key       string
	expiresAt time.Time
}

const (
	wsTicketLifetime         = 30 * time.Second
	wsTicketMaxAuthenticated = 128
	wsTicketMaxAnonymous     = 128
	wsTicketMaxPerKey        = 16
	wsMaxMessageBytes        = 64 << 10
	wsPongWait               = 60 * time.Second
	wsPingInterval           = 25 * time.Second
)

// proxySecret, when set via DVHUB_PROXY_SECRET, must be presented by the
// reverse proxy in X-DVHub-Proxy-Secret before the identity header is trusted.
var proxySecret = os.Getenv("DVHUB_PROXY_SECRET")

// requestClientKey identifies the caller for rate limiting. Caddy overwrites
// X-Real-IP with the real remote host; direct socket access has no address.
func requestClientKey(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("X-Real-IP")); value != "" {
		return value
	}
	// Older Caddyfiles only set X-Forwarded-For; Caddy replaces it with the real
	// remote host, so the last element is the address the proxy saw.
	if forwarded := strings.Split(r.Header.Get("X-Forwarded-For"), ","); strings.TrimSpace(forwarded[len(forwarded)-1]) != "" {
		return strings.TrimSpace(forwarded[len(forwarded)-1])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type UserSession struct {
	ID                   int
	Port                 int
	Mode                 string
	Target               string
	TG                   uint32
	UserPassword         string
	MasterPassword       string
	AuthPassword         string
	RequiresUserPassword bool
	UseHWVocoder         atomic.Bool
	DV30Addr             atomic.Value // primary *net.UDPAddr
	DV30Addr2            atomic.Value // secondary *net.UDPAddr, reserved for D-Star -> DMR
	DV30Count            atomic.Int32
	Callsign             string
	DMRID                uint32
	RepeaterID           uint32
	Options              string
	LinkActive           bool
	AuthStage            int
	Conn                 *net.UDPConn
	RemoteAddr           *net.UDPAddr
	LastNetwork          time.Time
	LastControl          time.Time
	LastRejected         time.Time
	mu                   sync.RWMutex
}

type RadioIDInfo struct {
	Callsign string
	Name     string
	City     string
	State    string
	Country  string
}

type YSFGatewayIdentity struct {
	DMRID   uint32 `json:"dmr_id"`
	Name    string `json:"name"`
	City    string `json:"city"`
	State   string `json:"state"`
	Country string `json:"country"`
}

type YSFGatewayEntry struct {
	Callsign            string               `json:"callsign"`
	Address             string               `json:"address"`
	IP                  string               `json:"ip"`
	Port                int                  `json:"port"`
	Protocol            string               `json:"protocol"`
	ConnectedAt         string               `json:"connected_at"`
	LastSeen            string               `json:"last_seen"`
	ConnectedSeconds    int64                `json:"connected_seconds"`
	IdleSeconds         int64                `json:"idle_seconds"`
	TrafficSeen         bool                 `json:"traffic_seen"`
	Status              string               `json:"status"`
	LastSource          string               `json:"last_source"`
	LastDestination     string               `json:"last_destination"`
	TransmissionCount   int                  `json:"transmission_count"`
	TotalAirtimeSeconds int64                `json:"total_airtime_seconds"`
	Identities          []YSFGatewayIdentity `json:"identities"`
}

type DMRTrafficMeta struct {
	DestinationID uint32
	RepeaterID    uint32
	StreamID      uint32
	Sequence      uint8
	Slot          int
	CallType      string
	FrameType     string
	BER           int
	BERAvailable  bool
	RSSI          int
	RSSIAvailable bool
}

type BridgeRoute struct {
	Active       bool
	ANode        int
	ATG          uint32
	BNode        int
	BTG          uint32
	CNode        int
	CTG          uint32
	Suppress     map[int]BridgeSuppression
	ActiveNode   int
	ActiveStream uint32
	ActiveUntil  time.Time
	Fingerprints map[[32]byte]time.Time
}

type BridgeSuppression struct {
	Stream uint32
	Until  time.Time
}

type Talkgroup struct {
	ID   uint32 `json:"id"`
	Name string `json:"name"`
}

type DMRHostEntry struct {
	Name     string
	Host     string
	Password string
	Port     int
}

type YSFIdentity struct {
	ID                  string `json:"id"`
	SuggestedID         string `json:"suggested_id"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	Host                string `json:"host"`
	Port                int    `json:"port"`
	Country             string `json:"country"`
	Locked              bool   `json:"locked"`
	DVRefReady          bool   `json:"dvref_ready"`
	DVRefRegistered     bool   `json:"dvref_registered"`
	RegistrySource      string `json:"registry_source"`
	APITokenConfigured  bool   `json:"api_token_configured"`
	PublicDashboardPath string `json:"public_dashboard_path"`
}

type YorkshireConferenceConfig struct {
	Enabled  bool   `json:"enabled"`
	Callsign string `json:"callsign"`
	YSFDMRID uint32 `json:"ysf_dmr_id"`
	// YSFEnabled controls the YSF2DMR converter leg. It defaults to true when
	// omitted; set false on hosts that run only the DMR master and bridge.
	YSFEnabled           *bool  `json:"ysf_enabled,omitempty"`
	BridgeDMRID          uint32 `json:"bridge_dmr_id"`
	BridgeESSID          uint32 `json:"bridge_essid"`
	BrandMeisterPassword string `json:"brandmeister_password"`
	TGIFPassword         string `json:"tgif_password"`
}

type DMRMasterClient struct {
	RepeaterID uint32
	BaseDMRID  uint32
	Callsign   string
	Address    *net.UDPAddr
	Salt       [4]byte
	Stage      int
	Connected  time.Time
	LastSeen   time.Time
}

const (
	masterWaitingKey = iota + 1
	masterWaitingConfig
	masterRunning
)

type Gateway struct {
	sessions            [MaxUsers]*UserSession
	clients             map[*WSClient]bool
	mu                  sync.Mutex
	idDB                map[uint32]RadioIDInfo
	dbMutex             sync.RWMutex
	bridge              BridgeRoute
	bridgeMu            sync.Mutex
	conferenceMu        sync.Mutex
	conferenceTimer     *time.Timer
	conferenceUntil     time.Time
	conferencePermanent atomic.Bool
	tgCache             map[string][]Talkgroup
	tgTimes             map[string]time.Time
	tgMutex             sync.RWMutex
	rejectedMu          sync.Mutex
	rejectedDMR         map[uint32]time.Time
	masterMu            sync.RWMutex
	masterClients       map[uint32]*DMRMasterClient
	masterConn          *net.UDPConn
	wsTicketMu          sync.Mutex
	wsTickets           map[string]wsTicket
	trafficMu           sync.Mutex
	trafficLast         map[string]time.Time
	trafficHistory      []trafficHistoryEntry
	trafficHistoryPath  string
	trafficSaveMu       sync.Mutex
	trafficSaveRequests chan struct{}
	qrz                 qrzLookupClient
	clientAccess        *clientAccess
}

type trafficHistoryEntry struct {
	key  string
	data map[string]any
}

type GatewayConfig struct {
	PublicURL        string `json:"public_url"`
	PublicHost       string `json:"public_host"`
	OperatorCallsign string `json:"operator_callsign"`
	Contact          string `json:"contact"`
}

type qrzCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type qrzXMLSession struct {
	Key     string `xml:"Key"`
	Error   string `xml:"Error"`
	Message string `xml:"Message"`
}

type qrzXMLCallsign struct {
	Call     string `xml:"call"`
	FName    string `xml:"fname"`
	Name     string `xml:"name"`
	Nickname string `xml:"nickname"`
	NameFmt  string `xml:"name_fmt"`
	Addr2    string `xml:"addr2"`
	State    string `xml:"state"`
	Country  string `xml:"country"`
	Grid     string `xml:"grid"`
	Lat      string `xml:"lat"`
	Lon      string `xml:"lon"`
	Image    string `xml:"image"`
	URL      string `xml:"url"`
}

type qrzXMLDatabase struct {
	Session  qrzXMLSession  `xml:"Session"`
	Callsign qrzXMLCallsign `xml:"Callsign"`
}

type qrzProfile struct {
	Callsign string `json:"callsign"`
	Name     string `json:"name,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Location string `json:"location,omitempty"`
	State    string `json:"state,omitempty"`
	Country  string `json:"country,omitempty"`
	Grid     string `json:"grid,omitempty"`
	Lat      string `json:"lat,omitempty"`
	Lon      string `json:"lon,omitempty"`
	Image    string `json:"image,omitempty"`
	URL      string `json:"url,omitempty"`
	LookedUp string `json:"looked_up_at"`
}

type qrzCachedProfile struct {
	profile qrzProfile
	until   time.Time
}

type qrzLookupClient struct {
	mu          sync.Mutex
	credentials qrzCredentials
	key         string
	cache       map[string]qrzCachedProfile
}

type networkCounterSample struct {
	Interface string
	Packets   uint64
	Dropped   uint64
	Errors    uint64
	At        time.Time
}

type passiveNetworkQuality struct {
	mu          sync.RWMutex
	previous    networkCounterSample
	interfaceID string
	packets     uint64
	dropped     uint64
	errors      uint64
	lossPercent float64
	updated     time.Time
	hasDelta    bool
}

type dmrFlowQuality struct {
	Sequence uint8
	SeenAt   time.Time
}

type dmrQualityEvent struct {
	At       time.Time
	Received uint64
	Missing  uint64
	JitterMS float64
	Stutter  bool
}

type passiveDMRQuality struct {
	mu        sync.Mutex
	flows     map[string]dmrFlowQuality
	events    []dmrQualityEvent
	lastPrune time.Time
}

type vocoderQualitySample struct {
	At        time.Time
	LatencyMS float64
	Success   bool
}

type passiveVocoderQuality struct {
	mu        sync.Mutex
	samples   []vocoderQualitySample
	lastUse   time.Time
	lastPrune time.Time
}

type cachedVocoderProbe struct {
	Health  dv30HealthPayload
	RTT     float64
	Online  bool
	Checked time.Time
}

var (
	hostNetworkQuality = passiveNetworkQuality{}
	dmrMediaQuality    = passiveDMRQuality{flows: make(map[string]dmrFlowQuality)}
	dv30MediaQuality   = passiveVocoderQuality{}
	vocoderProbeMu     sync.RWMutex
	vocoderProbes      = make(map[string]cachedVocoderProbe)
)

var (
	udpPool           = sync.Pool{New: func() any { b := make([]byte, 2048); return &b }}
	gw                *Gateway
	appConfig         GatewayConfig
	dmrNetworkTargets = map[string]string{
		"FreeSTAR-SystemX-UK":  "dmr.freestar.network:62031",
		"BrandMeister-UK-2341": "2341.master.brandmeister.network:62031",
		"DMRPlus-FreeSTAR":     "ipsc2.freestar.network:62031",
		"TGIF":                 "tgif.network:62031",
		"FreeDMR-UK":           "hotspot.uk.freedmr.link:62031",
	}
	dmrNetworkHostNames = map[string]string{
		"DMRPlus-FreeSTAR": "DMR+_IPSC2-FreeSTAR",
	}
	networkTGURLs = map[string]string{
		"FreeSTAR-SystemX-UK":  "https://w0chp.radio/digital-radio-lists/system-x-talkgroups/download.csv",
		"BrandMeister-UK-2341": "https://w0chp.radio/digital-radio-lists/brandmeister-talkgroups/download.csv",
		"DMRPlus-FreeSTAR":     "https://w0chp.radio/digital-radio-lists/freestaripsc2-talkgroups/download.csv",
		"TGIF":                 "https://w0chp.radio/digital-radio-lists/tgif-talkgroups/download.csv",
		"FreeDMR-UK":           "https://w0chp.radio/digital-radio-lists/freedmr-talkgroups/download.csv",
	}
)

func main() {
	appConfig = loadGatewayConfig()
	gw = &Gateway{
		clients:       make(map[*WSClient]bool),
		idDB:          make(map[uint32]RadioIDInfo),
		tgCache:       make(map[string][]Talkgroup),
		tgTimes:       make(map[string]time.Time),
		rejectedDMR:   make(map[uint32]time.Time),
		masterClients: make(map[uint32]*DMRMasterClient),
		wsTickets:     make(map[string]wsTicket),
		qrz:           newQRZLookupClient(),
	}
	gw.startTrafficHistoryPersistence("/var/lib/dvgateway/traffic-history.json")
	go gw.updateRegistriesDaily()
	go gw.updateYSFRegistryHourly()
	go gw.broadcastYSFDashboardLoop()
	go gw.runLocalDMRMaster()
	go runPassiveNetworkMonitor()

	defaultDV30 := defaultVocoderTarget()
	for i := 0; i < MaxUsers; i++ {
		gw.sessions[i] = &UserSession{
			ID:         i + 1,
			Port:       BasePort + i,
			Mode:       "DMR",
			Callsign:   "M0ABC",
			DMRID:      2350000,
			RepeaterID: 2350000,
		}
		gw.sessions[i].DV30Addr.Store(defaultDV30)
		gw.sessions[i].DV30Addr2.Store((*net.UDPAddr)(nil))
		gw.sessions[i].DV30Count.Store(1)
		gw.sessions[i].UseHWVocoder.Store(true)
		go gw.runUDPListener(gw.sessions[i])
	}
	go gw.runLocalVocoderBroker("127.0.0.1:2461")
	go gw.runVocoderHealthMonitor()
	go gw.runYorkshireConferenceSupervisor()
	ai := newAIOperator(gw)
	ai.restoreSchedules()
	ai.registerHandlers()
	gw.clientAccess = newClientAccess(gw)
	gw.clientAccess.registerHandlers()
	if err := gw.clientAccess.startVoice(); err != nil {
		log.Printf("[CLIENT] Voice service unavailable: %v", err)
	} else {
		fmt.Printf("[CLIENT] Voice service listening on %s for private AllStar node 1997\n", clientVoiceListenAddr)
	}

	http.HandleFunc("/ws", gw.handleWS)
	http.HandleFunc("/api/ws_ticket", gw.handleWSTicket)
	http.HandleFunc("/api/public/dashboard", gw.handlePublicDashboard)
	http.HandleFunc("/api/state", gw.handleState)
	http.HandleFunc("/api/system", handleSystemStats)
	http.HandleFunc("/api/vocoder/health", gw.handleVocoderHealth)
	http.HandleFunc("/api/ysf_hosts", gw.handleYSFHosts)
	http.HandleFunc("/api/dmr_hosts", gw.handleDMRHosts)
	http.HandleFunc("/api/xlx_hosts", gw.handleXLXHosts)
	http.HandleFunc("/api/dmr_lookup", gw.handleDMRLookup)
	http.HandleFunc("/api/talkgroups", gw.handleTalkgroups)
	http.HandleFunc("/api/ysf_control", gw.handleYSFControl)
	http.HandleFunc("/api/mode_control", gw.handleModeControl)
	http.HandleFunc("/api/ysf_dashboard", gw.handleYSFDashboard)
	http.HandleFunc("/api/public/ysf_dashboard", gw.handlePublicYSFDashboard)
	http.HandleFunc("/api/ysf_identity", gw.handleYSFIdentity)
	http.HandleFunc("/api/brandmeister/status", gw.handleBrandMeisterStatus)
	http.HandleFunc("/api/yorkshire_conference", gw.handleYorkshireConference)
	http.HandleFunc("/api/local_master", gw.handleLocalMasterStatus)
	http.HandleFunc("/api/allstar_config", gw.handleAllStarConfig)
	http.HandleFunc("/api/echolink_config", gw.handleEchoLinkConfig)
	http.HandleFunc("/api/qrz/callsign", gw.handleQRZCallsign)
	http.HandleFunc("/talkgroups.js", gw.handleTalkgroupScript)
	http.Handle("/", gw.dashboardStaticHandler(http.FileServer(http.Dir("/var/www/dvhub"))))

	fmt.Println("[SYS] Yorkshire Link HUB v2.0 - hardware AMBE only")
	if runtime.GOOS == "windows" {
		fmt.Println("[SYS] Listening on 127.0.0.1:8080")
	} else {
		fmt.Printf("[SYS] Listening on %s\n", gatewaySocketPath)
	}
	server := &http.Server{
		Handler:           http.DefaultServeMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	listener, err := gatewayHTTPListener()
	if err != nil {
		log.Fatal(err)
	}
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	shutdownSignal := make(chan os.Signal, 1)
	signal.Notify(shutdownSignal, os.Interrupt, syscall.SIGTERM)
	select {
	case serveErr := <-serverErrors:
		if serveErr != nil && serveErr != http.ErrServerClosed {
			log.Fatal(serveErr)
		}
	case <-shutdownSignal:
		fmt.Println("[SYS] Graceful shutdown: logging out DMR master sessions")
		gw.logoutNetworkSessions()
		shutdownContext, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if shutdownErr := server.Shutdown(shutdownContext); shutdownErr != nil {
			log.Printf("[SYS] HTTP shutdown: %v", shutdownErr)
		}
	}
	if err := gw.persistTrafficHistory(); err != nil {
		log.Printf("[ACTIVITY] Final history save: %v", err)
	}
}

func gatewayHTTPListener() (net.Listener, error) {
	if runtime.GOOS == "windows" {
		return net.Listen("tcp", "127.0.0.1:8080")
	}
	_ = os.Remove(gatewaySocketPath)
	listener, err := net.Listen("unix", gatewaySocketPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(gatewaySocketPath, 0660); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func loadGatewayConfig() GatewayConfig {
	config := GatewayConfig{
		PublicURL: "http://localhost/", PublicHost: "127.0.0.1",
		OperatorCallsign: "N0CALL", Contact: "admin@localhost",
	}
	data, err := os.ReadFile(gatewayConfigPath)
	if err == nil {
		if decodeErr := json.Unmarshal(data, &config); decodeErr != nil {
			log.Printf("[CFG] ignoring invalid %s: %v", gatewayConfigPath, decodeErr)
		}
	}
	config.PublicURL = strings.TrimSpace(config.PublicURL)
	config.PublicHost = strings.TrimSpace(config.PublicHost)
	config.OperatorCallsign = strings.ToUpper(strings.TrimSpace(config.OperatorCallsign))
	config.Contact = strings.TrimSpace(config.Contact)
	return config
}

func loadQRZCredentials() qrzCredentials {
	credentials := qrzCredentials{
		Username: strings.TrimSpace(os.Getenv("QRZ_USERNAME")),
		Password: os.Getenv("QRZ_PASSWORD"),
	}
	if data, err := os.ReadFile(qrzSecretPath); err == nil {
		var fileCredentials qrzCredentials
		if json.Unmarshal(data, &fileCredentials) == nil {
			if strings.TrimSpace(fileCredentials.Username) != "" {
				credentials.Username = strings.TrimSpace(fileCredentials.Username)
			}
			if fileCredentials.Password != "" {
				credentials.Password = fileCredentials.Password
			}
		}
	}
	return credentials
}

func newQRZLookupClient() qrzLookupClient {
	return qrzLookupClient{credentials: loadQRZCredentials(), cache: make(map[string]qrzCachedProfile)}
}

func parseQRZResponse(data []byte) (qrzXMLDatabase, error) {
	var response qrzXMLDatabase
	if err := xml.Unmarshal(data, &response); err != nil {
		return response, err
	}
	return response, nil
}

func (c *qrzLookupClient) loginLocked(client *http.Client) error {
	if c.credentials.Username == "" || c.credentials.Password == "" {
		return fmt.Errorf("QRZ credentials are not configured")
	}
	values := url.Values{}
	values.Set("username", c.credentials.Username)
	values.Set("password", c.credentials.Password)
	values.Set("agent", "DVHub-Gateway/2.0")
	request, err := http.NewRequest(http.MethodGet, "https://xmldata.qrz.com/xml/current/?"+values.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "DVHub-Gateway/2.0")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("QRZ login returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	parsed, err := parseQRZResponse(data)
	if err != nil {
		return err
	}
	if parsed.Session.Key == "" {
		if parsed.Session.Error != "" {
			return fmt.Errorf("QRZ login failed: %s", parsed.Session.Error)
		}
		return fmt.Errorf("QRZ login returned no session key")
	}
	c.key = parsed.Session.Key
	return nil
}

func (c *qrzLookupClient) queryLocked(client *http.Client, callsign string) (qrzProfile, bool, error) {
	values := url.Values{}
	values.Set("s", c.key)
	values.Set("callsign", callsign)
	request, err := http.NewRequest(http.MethodGet, "https://xmldata.qrz.com/xml/current/?"+values.Encode(), nil)
	if err != nil {
		return qrzProfile{}, false, err
	}
	request.Header.Set("User-Agent", "DVHub-Gateway/2.0")
	response, err := client.Do(request)
	if err != nil {
		return qrzProfile{}, false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return qrzProfile{}, false, fmt.Errorf("QRZ lookup returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return qrzProfile{}, false, err
	}
	parsed, err := parseQRZResponse(data)
	if err != nil {
		return qrzProfile{}, false, err
	}
	if parsed.Session.Key == "" {
		c.key = ""
		if parsed.Session.Error == "" {
			return qrzProfile{}, true, fmt.Errorf("QRZ session expired")
		}
		return qrzProfile{}, true, fmt.Errorf("QRZ session error: %s", parsed.Session.Error)
	}
	if parsed.Callsign.Call == "" {
		if parsed.Session.Error != "" {
			return qrzProfile{}, false, fmt.Errorf("QRZ lookup failed: %s", parsed.Session.Error)
		}
		return qrzProfile{}, false, fmt.Errorf("callsign not found in QRZ")
	}
	name := strings.TrimSpace(parsed.Callsign.NameFmt)
	if name == "" {
		name = strings.TrimSpace(strings.TrimSpace(parsed.Callsign.FName) + " " + strings.TrimSpace(parsed.Callsign.Name))
	}
	locationParts := make([]string, 0, 2)
	if strings.TrimSpace(parsed.Callsign.Addr2) != "" {
		locationParts = append(locationParts, strings.TrimSpace(parsed.Callsign.Addr2))
	}
	if strings.TrimSpace(parsed.Callsign.State) != "" {
		locationParts = append(locationParts, strings.TrimSpace(parsed.Callsign.State))
	}
	profile := qrzProfile{
		Callsign: strings.ToUpper(strings.TrimSpace(parsed.Callsign.Call)),
		Name:     name, Nickname: strings.TrimSpace(parsed.Callsign.Nickname),
		Location: strings.Join(locationParts, ", "), State: strings.TrimSpace(parsed.Callsign.State),
		Country: strings.TrimSpace(parsed.Callsign.Country), Grid: strings.TrimSpace(parsed.Callsign.Grid),
		Lat: strings.TrimSpace(parsed.Callsign.Lat), Lon: strings.TrimSpace(parsed.Callsign.Lon),
		Image: safeQRZURL(parsed.Callsign.Image), URL: safeQRZURL(parsed.Callsign.URL),
		LookedUp: time.Now().UTC().Format(time.RFC3339),
	}
	return profile, false, nil
}

func safeQRZURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" {
		return ""
	}
	return parsed.String()
}

func normalizeQRZCallsign(value string) string {
	callsign := strings.ToUpper(strings.TrimSpace(value))
	if strings.HasSuffix(callsign, "-L") || strings.HasSuffix(callsign, "-R") {
		callsign = callsign[:len(callsign)-2]
	}
	return callsign
}

func (c *qrzLookupClient) lookup(callsign string) (qrzProfile, error) {
	callsign = normalizeQRZCallsign(callsign)
	if !validCallsign.MatchString(callsign) {
		return qrzProfile{}, fmt.Errorf("invalid callsign")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.cache[callsign]; ok && time.Now().Before(cached.until) {
		return cached.profile, nil
	}
	client := &http.Client{Timeout: 8 * time.Second}
	if c.key == "" {
		if err := c.loginLocked(client); err != nil {
			return qrzProfile{}, err
		}
	}
	profile, retry, err := c.queryLocked(client, callsign)
	if retry {
		if loginErr := c.loginLocked(client); loginErr != nil {
			return qrzProfile{}, loginErr
		}
		profile, _, err = c.queryLocked(client, callsign)
	}
	if err != nil {
		return qrzProfile{}, err
	}
	c.cache[callsign] = qrzCachedProfile{profile: profile, until: time.Now().Add(10 * time.Minute)}
	return profile, nil
}

func readCPUTimes() (idle, total uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}

	lines := strings.SplitN(string(data), "\n", 2)
	fields := strings.Fields(lines[0])
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, fmt.Errorf("unexpected /proc/stat format")
	}

	for i, field := range fields[1:] {
		value, parseErr := strconv.ParseUint(field, 10, 64)
		if parseErr != nil {
			return 0, 0, parseErr
		}
		total += value
		if i == 3 || i == 4 {
			idle += value
		}
	}
	return idle, total, nil
}

func readCPULoad() float64 {
	idle1, total1, err := readCPUTimes()
	if err != nil {
		return 0
	}
	time.Sleep(200 * time.Millisecond)
	idle2, total2, err := readCPUTimes()
	if err != nil || total2 <= total1 {
		return 0
	}

	totalDelta := total2 - total1
	idleDelta := idle2 - idle1
	return 100 * (1 - float64(idleDelta)/float64(totalDelta))
}

func readPlatform() string {
	platform := runtime.GOOS + " " + runtime.GOARCH
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return platform
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			name := strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), "\"")
			return name + " (" + runtime.GOARCH + ")"
		}
	}
	return platform
}

func readCPUTemperature() *float64 {
	patterns := []string{
		"/sys/class/thermal/thermal_zone*/temp",
		"/sys/class/hwmon/hwmon*/temp*_input",
	}
	for _, pattern := range patterns {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			value, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
			if err != nil {
				continue
			}
			if value > 1000 {
				value /= 1000
			}
			if value > -50 && value < 200 {
				return &value
			}
		}
	}
	return nil
}

func readNetworkCounterSample() (networkCounterSample, error) {
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return networkCounterSample{}, err
	}
	var best networkCounterSample
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		if name == "" || name == "lo" {
			continue
		}
		fields := strings.Fields(parts[1])
		if len(fields) < 4 {
			continue
		}
		packets, packetErr := strconv.ParseUint(fields[1], 10, 64)
		errors, errorsErr := strconv.ParseUint(fields[2], 10, 64)
		dropped, droppedErr := strconv.ParseUint(fields[3], 10, 64)
		if packetErr != nil || errorsErr != nil || droppedErr != nil {
			continue
		}
		if best.Interface == "" || packets > best.Packets {
			best = networkCounterSample{Interface: name, Packets: packets, Dropped: dropped, Errors: errors, At: time.Now()}
		}
	}
	if best.Interface == "" {
		return networkCounterSample{}, fmt.Errorf("no non-loopback network interface found")
	}
	return best, nil
}

func runPassiveNetworkMonitor() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if sample, err := readNetworkCounterSample(); err == nil {
			hostNetworkQuality.observe(sample)
		}
		<-ticker.C
	}
}

func (quality *passiveNetworkQuality) observe(sample networkCounterSample) {
	quality.mu.Lock()
	defer quality.mu.Unlock()
	previous := quality.previous
	quality.previous = sample
	quality.interfaceID = sample.Interface
	quality.updated = sample.At
	if previous.Interface != sample.Interface || previous.At.IsZero() || sample.Packets < previous.Packets || sample.Dropped < previous.Dropped || sample.Errors < previous.Errors {
		quality.hasDelta = false
		return
	}
	quality.packets = sample.Packets - previous.Packets
	quality.dropped = sample.Dropped - previous.Dropped
	quality.errors = sample.Errors - previous.Errors
	total := quality.packets + quality.dropped
	quality.lossPercent = 0
	quality.hasDelta = true
	if total > 0 {
		quality.lossPercent = 100 * float64(quality.dropped) / float64(total)
	}
}

func qualityLevel(lossPercent float64, errors uint64, available bool) string {
	if !available {
		return "idle"
	}
	// Five-second passive samples are deliberately tolerant of isolated drops.
	// A single lost packet or interface error should not turn the public status
	// red; reserve fault for sustained, voice-affecting degradation.
	if errors >= 5 || lossPercent >= 2 {
		return "fault"
	}
	if errors >= 3 || lossPercent >= 0.5 {
		return "warning"
	}
	return "good"
}

// Percentages alone make tiny samples look catastrophic. Keep isolated drops
// visible in the counters, but require several events before alerting.
func sampledLossLevel(lossPercent float64, errors, received, missing uint64, available bool) string {
	if !available || received+missing == 0 && errors == 0 {
		return "idle"
	}
	level := qualityLevel(lossPercent, errors, true)
	if level == "fault" && missing < 5 && errors < 5 {
		level = "warning"
	}
	if level == "warning" && missing < 3 && errors < 3 {
		level = "good"
	}
	return level
}

func (quality *passiveNetworkQuality) snapshot() map[string]any {
	quality.mu.RLock()
	defer quality.mu.RUnlock()
	available := quality.hasDelta && !quality.updated.IsZero() && time.Since(quality.updated) < 20*time.Second
	return map[string]any{
		"mode": "passive", "interface": quality.interfaceID, "available": available,
		"sample_seconds": 5, "received_packets": quality.packets, "dropped_packets": quality.dropped,
		"errors": quality.errors, "loss_percent": quality.lossPercent,
		"level": sampledLossLevel(quality.lossPercent, quality.errors, quality.packets, quality.dropped, available),
	}
}

func (quality *passiveDMRQuality) observe(route string, meta DMRTrafficMeta) {
	if meta.StreamID == 0 {
		return
	}
	now := time.Now()
	key := fmt.Sprintf("%s/%d/%d", route, meta.RepeaterID, meta.StreamID)
	quality.mu.Lock()
	defer quality.mu.Unlock()
	event := dmrQualityEvent{At: now, Received: 1}
	if previous, exists := quality.flows[key]; exists && now.Sub(previous.SeenAt) < 2*time.Second {
		delta := int(uint8(meta.Sequence - previous.Sequence))
		// Duplicates and reordered frames do not measure new playout gaps.
		if delta == 0 || delta >= 128 {
			return
		}
		if delta > 1 && delta < 128 {
			event.Missing = uint64(delta - 1)
		}
		intervalMS := float64(now.Sub(previous.SeenAt).Microseconds()) / 1000
		event.JitterMS = math.Abs(intervalMS - 60)
		event.Stutter = event.Missing > 0 || intervalMS > 120
	}
	quality.flows[key] = dmrFlowQuality{Sequence: meta.Sequence, SeenAt: now}
	quality.events = append(quality.events, event)
	if now.Sub(quality.lastPrune) >= 30*time.Second {
		quality.lastPrune = now
		cutoff := now.Add(-5 * time.Minute)
		first := 0
		for first < len(quality.events) && quality.events[first].At.Before(cutoff) {
			first++
		}
		if first > 0 {
			quality.events = append([]dmrQualityEvent(nil), quality.events[first:]...)
		}
		for flowKey, flow := range quality.flows {
			if now.Sub(flow.SeenAt) > 5*time.Minute {
				delete(quality.flows, flowKey)
			}
		}
	}
}

func (quality *passiveDMRQuality) snapshot() map[string]any {
	quality.mu.Lock()
	events := append([]dmrQualityEvent(nil), quality.events...)
	quality.mu.Unlock()
	cutoff := time.Now().Add(-30 * time.Second)
	var received, missing, stutters uint64
	jitters := make([]float64, 0, len(events))
	var lastSeen time.Time
	for _, event := range events {
		if event.At.Before(cutoff) {
			continue
		}
		received += event.Received
		missing += event.Missing
		if event.JitterMS > 0 {
			jitters = append(jitters, event.JitterMS)
		}
		if event.Stutter {
			stutters++
		}
		if event.At.After(lastSeen) {
			lastSeen = event.At
		}
	}
	lossPercent := 0.0
	if total := received + missing; total > 0 {
		lossPercent = 100 * float64(missing) / float64(total)
	}
	sort.Float64s(jitters)
	p95Jitter := percentile(jitters, 0.95)
	active := !lastSeen.IsZero() && time.Since(lastSeen) < 30*time.Second
	lossLevel := "idle"
	stutterLevel := "idle"
	if received > 0 {
		lossLevel = sampledLossLevel(lossPercent, 0, received, missing, true)
		stutterLevel = "good"
		stutterRate := 100 * float64(stutters) / float64(received)
		// Jitter is arrival variation, not latency or proof of audible stutter.
		// Require repeated actual gaps as well as a meaningful event rate.
		if stutters >= 5 && stutterRate >= 5 {
			stutterLevel = "fault"
		} else if stutters >= 3 && stutterRate >= 1 {
			stutterLevel = "warning"
		}
	}
	overallLevel := lossLevel
	if stutterLevel == "fault" || (stutterLevel == "warning" && overallLevel == "good") {
		overallLevel = stutterLevel
	}
	return map[string]any{
		"mode": "passive", "window_seconds": 30, "active": active, "received_packets": received,
		"missing_packets": missing, "loss_percent": lossPercent, "jitter_p95_ms": p95Jitter,
		"stutter_events": stutters, "loss_level": lossLevel, "stutter_level": stutterLevel, "level": overallLevel,
	}
}

func percentile(sortedValues []float64, percentileValue float64) float64 {
	if len(sortedValues) == 0 {
		return 0
	}
	index := int(math.Ceil(percentileValue*float64(len(sortedValues)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sortedValues) {
		index = len(sortedValues) - 1
	}
	return sortedValues[index]
}

func (quality *passiveVocoderQuality) observe(latency time.Duration, success bool) {
	now := time.Now()
	quality.mu.Lock()
	defer quality.mu.Unlock()
	quality.lastUse = now
	quality.samples = append(quality.samples, vocoderQualitySample{At: now, LatencyMS: float64(latency.Microseconds()) / 1000, Success: success})
	if now.Sub(quality.lastPrune) >= 30*time.Second {
		quality.lastPrune = now
		cutoff := now.Add(-5 * time.Minute)
		first := 0
		for first < len(quality.samples) && quality.samples[first].At.Before(cutoff) {
			first++
		}
		if first > 0 {
			quality.samples = append([]vocoderQualitySample(nil), quality.samples[first:]...)
		}
	}
}

func (quality *passiveVocoderQuality) recentlyActive(within time.Duration) bool {
	quality.mu.Lock()
	defer quality.mu.Unlock()
	return !quality.lastUse.IsZero() && time.Since(quality.lastUse) < within
}

func (quality *passiveVocoderQuality) snapshot() map[string]any {
	quality.mu.Lock()
	samples := append([]vocoderQualitySample(nil), quality.samples...)
	quality.mu.Unlock()
	cutoff := time.Now().Add(-30 * time.Second)
	latencies := make([]float64, 0, len(samples))
	var failures uint64
	for _, sample := range samples {
		if sample.At.Before(cutoff) {
			continue
		}
		if !sample.Success {
			failures++
		} else {
			latencies = append(latencies, sample.LatencyMS)
		}
	}
	sort.Float64s(latencies)
	p95 := percentile(latencies, 0.95)
	maxLatency := 0.0
	if len(latencies) > 0 {
		maxLatency = latencies[len(latencies)-1]
	}
	failurePercent := 0.0
	total := uint64(len(latencies)) + failures
	if total > 0 {
		failurePercent = 100 * float64(failures) / float64(total)
	}
	level := "idle"
	if total > 0 {
		level = "good"
		if failures >= 3 && failurePercent >= 2 || len(latencies) >= 20 && p95 >= 300 {
			level = "fault"
		} else if failures >= 2 && failurePercent >= 0.5 || failures > 0 && failurePercent >= 10 || len(latencies) >= 20 && p95 >= 150 {
			level = "warning"
		}
	}
	return map[string]any{
		"mode": "passive", "window_seconds": 30, "samples": total, "successful_samples": len(latencies), "failures": failures,
		"failure_percent": failurePercent, "latency_p95_ms": p95, "latency_max_ms": maxLatency,
		"level": level,
	}
}

func handleSystemStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	hostname, _ := os.Hostname()
	kernelData, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	allStar := readAllStarStatus()
	echoLink := readEchoLinkStatus()
	gitRevision := readSmallTextFile("/var/lib/dvgateway/deployed-sha", 128)
	timezone := readTimezone()
	_, conferenceConfigErr := loadYorkshireConferenceConfig()
	vocoderTargets := configuredVocoderTargets()
	json.NewEncoder(w).Encode(map[string]any{
		"hostname":         hostname,
		"kernel":           strings.TrimSpace(string(kernelData)),
		"platform":         readPlatform(),
		"cpu_load":         readCPULoad(),
		"temp_c":           readCPUTemperature(),
		"gateway_service":  serviceActive("dvhub-gateway.service"),
		"caddy_service":    serviceActive("caddy.service"),
		"gitops_timer":     serviceActive("dvhub-deploy.timer"),
		"gitops_revision":  gitRevision,
		"public_url":       appConfig.PublicURL,
		"timezone":         timezone,
		"timezone_correct": timezone == "Europe/London",
		"swap_active":      swapActive(),
		"config_access":    conferenceConfigErr == nil,
		"vocoder_config":   len(vocoderTargets) > 0,
		"ysf_reflector":    serviceActive("ysfreflector.service"),
		"ysf_bridge":       serviceActive("ysf2dmr.service"),
		"p25_reflector":    serviceActive("p25reflector.service"),
		"p25_bridge":       serviceActive("p252dmr.service"),
		"nxdn_reflector":   serviceActive("nxdnreflector.service"),
		"nxdn_bridge":      serviceActive("nxdn2dmr.service"),
		"m17_reflector":    serviceActive("mrefd.service"),
		"m17_bridge":       serviceActive("mrefd.service") && serviceActive("usrp2m17.service"),
		"xlxd_reflector":   serviceActive("xlxd.service"),
		"dvxcode_bridge":   serviceActive("dvxbridge.service"),
		"local_master":     serviceActive("dvhub-gateway.service"),
		"allstar_bridge":   allStar.Registered,
		"allstar_services": allStar.ServicesActive,
		"echolink_ready":   echoLink.Ready,
		"echolink_links":   len(echoLink.Connections),
		"quality": map[string]any{
			"monitoring":   map[string]any{"mode": "passive", "inline": false, "adds_media_load": false},
			"host_network": hostNetworkQuality.snapshot(),
			"dmr_media":    dmrMediaQuality.snapshot(),
			"vocoder":      dv30MediaQuality.snapshot(),
		},
	})
}

var publicDashboardCache struct {
	sync.Mutex
	updated    time.Time
	routes     []map[string]any
	conference map[string]any
	system     map[string]any
}

type systemdUnitState struct {
	LoadState   string
	ActiveState string
}

var publicDashboardUnits = []string{
	"dvhub-gateway.service", "caddy.service", "asterisk.service", "usrp2dmr.service",
	"ysfreflector.service", "ysf2dmr.service", "nxdnreflector.service", "nxdn2dmr.service",
	"p25reflector.service", "p252dmr.service", "mrefd.service", "usrp2m17.service",
	"xlxd.service", "dvxbridge.service", "dvhub-deploy.timer",
}

func parseSystemdUnitStates(output []byte, requested []string) map[string]systemdUnitState {
	states := make(map[string]systemdUnitState, len(requested))
	for _, unit := range requested {
		states[unit] = systemdUnitState{LoadState: "not-found", ActiveState: "inactive"}
	}
	normalized := strings.ReplaceAll(string(output), "\r\n", "\n")
	for _, block := range strings.Split(normalized, "\n\n") {
		properties := make(map[string]string, 3)
		for _, line := range strings.Split(block, "\n") {
			key, value, found := strings.Cut(strings.TrimSpace(line), "=")
			if found {
				properties[key] = value
			}
		}
		unit := properties["Id"]
		if _, known := states[unit]; !known {
			continue
		}
		state := states[unit]
		if properties["LoadState"] != "" {
			state.LoadState = properties["LoadState"]
		}
		if properties["ActiveState"] != "" {
			state.ActiveState = properties["ActiveState"]
		}
		states[unit] = state
	}
	return states
}

func readSystemdUnitStates(units []string) map[string]systemdUnitState {
	args := append([]string{"show", "--property=Id", "--property=LoadState", "--property=ActiveState"}, units...)
	output, _ := exec.Command("/usr/bin/systemctl", args...).CombinedOutput()
	return parseSystemdUnitStates(output, units)
}

func systemdUnitActive(state systemdUnitState) bool {
	return state.LoadState == "loaded" && state.ActiveState == "active"
}

func systemdUnitDetail(state systemdUnitState) string {
	if state.LoadState == "not-found" {
		return "Not installed"
	}
	switch state.ActiveState {
	case "active":
		return "Running"
	case "failed":
		return "Failed"
	case "activating":
		return "Starting"
	case "deactivating":
		return "Stopping"
	default:
		return "Stopped"
	}
}

// cachedPublicDashboardStatus prevents public polling from turning systemctl
// and the Asterisk status helpers into load-bearing request paths.
func (g *Gateway) cachedPublicDashboardStatus() ([]map[string]any, map[string]any, map[string]any) {
	publicDashboardCache.Lock()
	defer publicDashboardCache.Unlock()
	if time.Since(publicDashboardCache.updated) < 5*time.Second && publicDashboardCache.routes != nil {
		return publicDashboardCache.routes, publicDashboardCache.conference, publicDashboardCache.system
	}
	conference := g.yorkshireConferenceStatus()
	allStar := readAllStarStatus()
	echoLink := readEchoLinkStatus()
	unitStates := readSystemdUnitStates(publicDashboardUnits)
	service := func(name string) bool { return systemdUnitActive(unitStates[name]) }
	status := func(required ...bool) string {
		for _, ready := range required {
			if !ready {
				return "fault"
			}
		}
		return "good"
	}
	xlxdState, dvxcodeState := unitStates["xlxd.service"], unitStates["dvxbridge.service"]
	xlxdActive, dvxcodeActive := systemdUnitActive(xlxdState), systemdUnitActive(dvxcodeState)
	xlxdInstalled, dvxcodeInstalled := xlxdState.LoadState == "loaded", dvxcodeState.LoadState == "loaded"
	dmrDetail := "TG23530 · FreeSTAR · BrandMeister · TGIF"
	conferenceDetail := "Yorkshire conference"
	if conference["brandmeister"] == "rejected" {
		dmrDetail = fmt.Sprintf("Degraded · %v/3 legs · BrandMeister rejected", conference["connected_legs"])
		conferenceDetail = fmt.Sprintf("%v/3 connected · BrandMeister ID/password rejected", conference["connected_legs"])
	} else if conference["brandmeister"] != "connected" {
		dmrDetail = fmt.Sprintf("Degraded · %v/3 legs · BrandMeister disconnected", conference["connected_legs"])
		conferenceDetail = fmt.Sprintf("%v/3 connected · BrandMeister leg disconnected", conference["connected_legs"])
	}
	dmrStatus := status(conference["operational"] == true)
	conferenceStatus := status(conference["ready"] == true)
	if conference["operational"] == true && conference["ready"] != true {
		conferenceStatus = "warning"
	}
	dstarIdentity := xlxDisplayName
	if xlxProtocolID != xlxDisplayName {
		dstarIdentity += " (" + xlxProtocolID + ")"
	}
	dstarStatus, dstarDetail := "fault", dstarIdentity+" · XLXd and DVxCode are not installed"
	if xlxdActive && dvxcodeActive {
		if dvxBridgeHealthy() {
			dstarStatus, dstarDetail = "good", dstarIdentity+" module A · DVxCode DExtra + HBP linked"
		} else {
			dstarStatus, dstarDetail = "fault", dstarIdentity+" · services running but a DVxCode link is down"
		}
	} else if xlxdActive || dvxcodeActive {
		dstarStatus, dstarDetail = "fault", dstarIdentity+" · XLXd / DVxCode service mismatch"
	} else if dvxcodeInstalled && !xlxdInstalled {
		dstarDetail = dstarIdentity + " · DVxCode staged · XLXd not installed"
	} else if xlxdInstalled && !dvxcodeInstalled {
		dstarDetail = dstarIdentity + " · XLXd installed · DVxCode not installed"
	} else if xlxdInstalled && dvxcodeInstalled {
		dstarDetail = dstarIdentity + " · XLXd and DVxCode installed · stopped"
	}
	serviceRows := []struct {
		Label string
		Unit  string
	}{
		{"DVHub gateway", "dvhub-gateway.service"}, {"HTTPS proxy", "caddy.service"},
		{"AllStar / Asterisk", "asterisk.service"}, {"AllStar to DMR", "usrp2dmr.service"},
		{"YSF reflector", "ysfreflector.service"}, {"YSF to DMR", "ysf2dmr.service"},
		{"NXDN reflector", "nxdnreflector.service"}, {"NXDN to DMR", "nxdn2dmr.service"},
		{"P25 reflector", "p25reflector.service"}, {"P25 to DMR", "p252dmr.service"},
		{"M17 reflector", "mrefd.service"}, {"M17 to AllStar", "usrp2m17.service"},
		{xlxDisplayName + " reflector", "xlxd.service"}, {"DVxCode bridge", "dvxbridge.service"},
		{"Git deployment timer", "dvhub-deploy.timer"},
	}
	services := make([]map[string]any, 0, len(serviceRows))
	for _, row := range serviceRows {
		unitState := unitStates[row.Unit]
		active := systemdUnitActive(unitState)
		services = append(services, map[string]any{
			"label": row.Label, "unit": row.Unit, "active": active,
			"status": status(active), "detail": systemdUnitDetail(unitState),
		})
	}
	publicDashboardCache.routes = []map[string]any{
		{"id": "dmr", "label": "DMR", "status": dmrStatus, "detail": dmrDetail},
		{"id": "ysf", "label": "YSF", "status": status(service("ysfreflector.service"), service("ysf2dmr.service")), "detail": "Yorkshire Link reflector"},
		{"id": "nxdn", "label": "NXDN", "status": status(service("nxdnreflector.service"), service("nxdn2dmr.service")), "detail": "Local reflector · 23530"},
		{"id": "p25", "label": "P25", "status": status(service("p25reflector.service"), service("p252dmr.service")), "detail": "Local reflector · 23530"},
		{"id": "m17", "label": "M17", "status": status(service("mrefd.service"), service("usrp2m17.service")), "detail": "M17-23530 · ASL PCM bus"},
		{"id": "dstar", "label": "D-STAR", "status": dstarStatus, "detail": dstarDetail},
		{"id": "echolink", "label": "EchoLink", "status": status(echoLink.Ready), "detail": fmt.Sprintf("Via AllStar · %d linked", len(echoLink.Connections))},
		{"id": "allstar", "label": "AllStar", "status": status(allStar.Registered, allStar.ServicesActive), "detail": "Node 530471 · PCM bus"},
		{"id": "conference", "label": "TG23530", "status": conferenceStatus, "detail": conferenceDetail},
	}
	publicDashboardCache.conference = conference
	publicDashboardCache.system = map[string]any{
		"gateway": service("dvhub-gateway.service"), "proxy": service("caddy.service"),
		"deployment_timer": service("dvhub-deploy.timer"), "revision": readSmallTextFile("/var/lib/dvgateway/deployed-sha", 128),
		"services": services,
	}
	publicDashboardCache.updated = time.Now()
	return publicDashboardCache.routes, publicDashboardCache.conference, publicDashboardCache.system
}

// handlePublicDashboard exposes only operational health and passive media
// telemetry. It intentionally excludes credentials, contact details, peer
// addresses and every mutation surface used by the authenticated admin UI.
func (g *Gateway) handlePublicDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	routes, cachedConference, system := g.cachedPublicDashboardStatus()
	conference := make(map[string]any, len(cachedConference))
	for key, value := range cachedConference {
		conference[key] = value
	}
	g.bridgeMu.Lock()
	route := g.bridge
	g.bridgeMu.Unlock()
	conference["talker"] = g.bridgeTalker(route)

	_ = json.NewEncoder(w).Encode(map[string]any{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"routes":       routes,
		"conference":   conference,
		"activity":     g.trafficHistorySnapshot(),
		"capabilities": map[string]any{"web_comms": false, "web_comms_transport": "not_installed"},
		"quality": map[string]any{
			"monitoring":   map[string]any{"mode": "passive", "adds_media_load": false},
			"host_network": hostNetworkQuality.snapshot(),
			"dmr_media":    dmrMediaQuality.snapshot(),
			"vocoder":      dv30MediaQuality.snapshot(),
		},
		"system": system,
	})
}

func readSmallTextFile(path string, maximum int64) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maximum))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func readTimezone() string {
	if timezone := readSmallTextFile("/etc/timezone", 128); timezone != "" {
		return timezone
	}
	link, err := os.Readlink("/etc/localtime")
	if err != nil {
		return ""
	}
	return timezoneFromLink(link)
}

func timezoneFromLink(link string) string {
	const zoneinfo = "/usr/share/zoneinfo/"
	if strings.HasPrefix(link, zoneinfo) {
		return strings.TrimPrefix(link, zoneinfo)
	}
	const relativeZoneinfo = "../usr/share/zoneinfo/"
	if strings.HasPrefix(link, relativeZoneinfo) {
		return strings.TrimPrefix(link, relativeZoneinfo)
	}
	return ""
}

func swapActive() bool {
	data, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return len(lines) > 1
}

type allStarStatus struct {
	Node            int      `json:"node"`
	Configured      bool     `json:"configured"`
	Registered      bool     `json:"registered"`
	Connected       bool     `json:"connected"`
	ServicesActive  bool     `json:"services_active"`
	AsteriskService bool     `json:"asterisk_service"`
	USRPService     bool     `json:"usrp_service"`
	Links           []string `json:"links"`
	State           string   `json:"state"`
	Message         string   `json:"message"`
}

func readAllStarStatus() allStarStatus {
	status := allStarStatus{Node: 530471, Links: []string{}, State: "not_configured", Message: "Enter the AllStar node password to register node 530471"}
	status.AsteriskService = serviceActive("asterisk.service")
	status.USRPService = serviceActive("usrp2dmr.service")
	status.ServicesActive = status.AsteriskService && status.USRPService

	output, statusErr := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-allstar-status").CombinedOutput()
	statusText := string(output)
	status.Configured = strings.Contains(statusText, "CONFIGURED yes")
	if !status.Configured {
		return status
	}
	if !status.ServicesActive {
		status.State = "service_offline"
		status.Message = "Asterisk or the USRP cross-mode service is offline"
		return status
	}

	if statusErr != nil {
		status.State = "registering"
		status.Message = "Waiting for the AllStar registration status"
		return status
	}
	registrationSection := strings.SplitN(statusText, "LINKS", 2)[0]
	registeredLine := regexp.MustCompile(`(?im)^.*\b530471\b.*\bRegistered\b.*$`).FindString(registrationSection)
	status.Registered = registeredLine != "" && !strings.Contains(strings.ToLower(registeredLine), "unregistered")
	if parts := strings.SplitN(statusText, "LINKS", 2); len(parts) == 2 {
		linksSection := strings.SplitN(parts[1], "STATS", 2)[0]
		seen := make(map[string]bool)
		for _, node := range regexp.MustCompile(`\b[0-9]{4,7}\b`).FindAllString(linksSection, -1) {
			if node != "530471" && !seen[node] {
				seen[node] = true
				status.Links = append(status.Links, node)
			}
		}
	}
	status.Connected = len(status.Links) > 0
	if status.Registered {
		status.State = "registered"
		status.Message = "AllStar node 530471 is registered and ready"
		if status.Connected {
			status.Message = "AllStar node 530471 is linked to " + strings.Join(status.Links, ", ")
		}
		return status
	}
	status.State = "registering"
	status.Message = "AllStar node 530471 is waiting to register; verify its node password"
	return status
}

func (g *Gateway) handleAllStarConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(readAllStarStatus())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}

	var request struct {
		Password string `json:"password"`
		Action   string `json:"action"`
		Node     int    `json:"node"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	if request.Action != "" {
		if request.Action != "connect" && request.Action != "disconnect" {
			http.Error(w, `{"error":"Unsupported AllStar action"}`, http.StatusBadRequest)
			return
		}
		if request.Node < 2000 || request.Node > 9999999 || request.Node == 530471 {
			http.Error(w, `{"error":"Enter a valid remote AllStar node number"}`, http.StatusBadRequest)
			return
		}
		if output, err := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-allstar-control", request.Action, strconv.Itoa(request.Node)).CombinedOutput(); err != nil {
			log.Printf("[ALLSTAR] link control failed: %v: %s", err, strings.TrimSpace(string(output)))
			http.Error(w, `{"error":"AllStar link control failed"}`, http.StatusInternalServerError)
			return
		}
	} else {
		if len(request.Password) < 6 || len(request.Password) > 128 {
			http.Error(w, `{"error":"Password must be 6-128 letters, numbers or . _ - characters"}`, http.StatusBadRequest)
			return
		}
		for _, character := range request.Password {
			if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') && !strings.ContainsRune("._-", character) {
				http.Error(w, `{"error":"Password may contain only letters, numbers, dot, underscore and hyphen"}`, http.StatusBadRequest)
				return
			}
		}
		if err := writeAtomicFile(allStarSecretStagePath, []byte(request.Password+"\n"), 0600); err != nil {
			http.Error(w, `{"error":"Unable to stage the protected AllStar password"}`, http.StatusInternalServerError)
			return
		}
		defer os.Remove(allStarSecretStagePath)
		if output, err := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-configure-allstar-node").CombinedOutput(); err != nil {
			log.Printf("[ALLSTAR] password install failed: %v: %s", err, strings.TrimSpace(string(output)))
			http.Error(w, `{"error":"AllStar password could not be installed"}`, http.StatusInternalServerError)
			return
		}
	}
	time.Sleep(500 * time.Millisecond)
	_ = json.NewEncoder(w).Encode(readAllStarStatus())
}

type echoLinkStatus struct {
	AllStarNode    int      `json:"allstar_node"`
	EchoLinkNode   int      `json:"echolink_node"`
	Callsign       string   `json:"callsign"`
	Configured     bool     `json:"configured"`
	ModuleLoaded   bool     `json:"module_loaded"`
	AsteriskActive bool     `json:"asterisk_active"`
	Ready          bool     `json:"ready"`
	Connections    []string `json:"connections"`
	State          string   `json:"state"`
	Message        string   `json:"message"`
}

func readEchoLinkStatus() echoLinkStatus {
	status := echoLinkStatus{
		AllStarNode: 530471,
		Connections: []string{},
		State:       "not_configured",
		Message:     "Enter the validated EchoLink -L or -R account details",
	}
	status.AsteriskActive = serviceActive("asterisk.service")
	output, err := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-echolink-status").CombinedOutput()
	text := string(output)
	status.Configured = strings.Contains(text, "CONFIGURED yes")
	status.ModuleLoaded = strings.Contains(text, "MODULE yes")
	if match := regexp.MustCompile(`(?m)^CALL ([A-Z0-9]+-(?:L|R))$`).FindStringSubmatch(text); len(match) == 2 {
		status.Callsign = match[1]
	}
	if match := regexp.MustCompile(`(?m)^NODE ([0-9]{1,6})$`).FindStringSubmatch(text); len(match) == 2 {
		status.EchoLinkNode, _ = strconv.Atoi(match[1])
	}
	if parts := strings.SplitN(text, "NODES", 2); len(parts) == 2 {
		seen := make(map[string]bool)
		for _, callsign := range regexp.MustCompile(`\b[A-Z0-9]{1,9}-(?:L|R)\b`).FindAllString(strings.ToUpper(parts[1]), -1) {
			if callsign != status.Callsign && !seen[callsign] {
				seen[callsign] = true
				status.Connections = append(status.Connections, callsign)
			}
		}
	}
	if !status.Configured {
		return status
	}
	if err != nil || !status.AsteriskActive || !status.ModuleLoaded {
		status.State = "service_offline"
		status.Message = "EchoLink is configured but chan_echolink is not ready"
		return status
	}
	status.Ready = true
	status.State = "ready"
	status.Message = fmt.Sprintf("EchoLink %s node %d is attached to AllStar 530471", status.Callsign, status.EchoLinkNode)
	if len(status.Connections) > 0 {
		status.State = "linked"
		status.Message = "EchoLink connected stations: " + strings.Join(status.Connections, ", ")
	}
	return status
}

func validEchoLinkLabel(value string) bool {
	if value == "" || len(value) > 32 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') && !strings.ContainsRune(" .,'&()+-/", character) {
			return false
		}
	}
	return true
}

func (g *Gateway) handleEchoLinkConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(readEchoLinkStatus())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}

	var request struct {
		Callsign string `json:"callsign"`
		Password string `json:"password"`
		Email    string `json:"email"`
		Name     string `json:"name"`
		QTH      string `json:"qth"`
		Node     int    `json:"node"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	request.Callsign = strings.ToUpper(strings.TrimSpace(request.Callsign))
	request.Email = strings.TrimSpace(request.Email)
	request.Name = strings.TrimSpace(request.Name)
	request.QTH = strings.TrimSpace(request.QTH)
	authCallsign := authenticatedUser(r)
	if request.Callsign != authCallsign+"-L" && request.Callsign != authCallsign+"-R" {
		http.Error(w, `{"error":"EchoLink callsign must match the authenticated account with -L or -R"}`, http.StatusForbidden)
		return
	}
	if request.Node < 1 || request.Node > 999999 || len(request.Password) < 4 || len(request.Password) > 16 || !regexp.MustCompile(`^[A-Za-z0-9._-]+$`).MatchString(request.Password) {
		http.Error(w, `{"error":"Enter a valid EchoLink node number and 4-16 character password"}`, http.StatusBadRequest)
		return
	}
	if !regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_`+"`"+`{|}~-]+@[A-Za-z0-9.-]+$`).MatchString(request.Email) || len(request.Email) > 32 {
		http.Error(w, `{"error":"Enter the email address registered with EchoLink (maximum 32 characters)"}`, http.StatusBadRequest)
		return
	}
	if !validEchoLinkLabel(request.Name) || !validEchoLinkLabel(request.QTH) {
		http.Error(w, `{"error":"Name and location are required and limited to 32 characters"}`, http.StatusBadRequest)
		return
	}
	payload, _ := json.Marshal(request)
	if err := writeAtomicFile(echoLinkStagePath, append(payload, '\n'), 0600); err != nil {
		http.Error(w, `{"error":"Unable to stage the protected EchoLink configuration"}`, http.StatusInternalServerError)
		return
	}
	defer os.Remove(echoLinkStagePath)
	if output, err := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-configure-echolink").CombinedOutput(); err != nil {
		log.Printf("[ECHOLINK] configure failed: %v: %s", err, strings.TrimSpace(string(output)))
		http.Error(w, `{"error":"EchoLink configuration could not be installed"}`, http.StatusInternalServerError)
		return
	}
	time.Sleep(750 * time.Millisecond)
	_ = json.NewEncoder(w).Encode(readEchoLinkStatus())
}

type dv30HealthPayload struct {
	Status        string  `json:"status"`
	Product       string  `json:"product"`
	Version       string  `json:"version"`
	UptimeSeconds int64   `json:"uptime_seconds"`
	Encoded       int64   `json:"encoded"`
	Decoded       int64   `json:"decoded"`
	Errors        int64   `json:"errors"`
	LastLatencyMS float64 `json:"last_latency_ms"`
}

func (g *Gateway) handleVocoderHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	response := map[string]any{
		"online":             false,
		"state":              "offline",
		"hardware_enabled":   g.sessions[0].UseHWVocoder.Load(),
		"mode":               vocoderMode(g.sessions[0]),
		"probe_mode":         "idle-cached",
		"hardware_frames":    dv30HardwareFrames.Load(),
		"software_fallbacks": 0,
		"hardware_failures":  dv30HardwareFailures.Load(),
		"message":            "Waiting for the passive idle probe",
	}
	targets := sessionVocoderTargets(g.sessions[0])
	response["configured_devices"] = len(targets)
	if len(targets) == 0 {
		response["message"] = "AMBE device is not configured"
		_ = json.NewEncoder(w).Encode(response)
		return
	}
	devices := make([]map[string]any, 0, len(targets))
	onlineCount := 0
	checkedCount := 0
	vocoderProbeMu.RLock()
	defer vocoderProbeMu.RUnlock()
	for index, target := range targets {
		probe, checked := vocoderProbes[target.String()]
		device := map[string]any{"device": index + 1, "online": false, "state": "checking"}
		if checked {
			checkedCount++
			device["checked_at"] = probe.Checked.UTC().Format(time.RFC3339)
			device["probe_age_seconds"] = math.Round(time.Since(probe.Checked).Seconds()*10) / 10
			device["online"] = probe.Online
			device["state"] = "offline"
		}
		if checked && probe.Online {
			onlineCount++
			device["state"], device["product"], device["version"], device["round_trip_ms"] = "online", probe.Health.Product, probe.Health.Version, probe.RTT
			if onlineCount == 1 {
				response["product"], response["version"], response["round_trip_ms"] = probe.Health.Product, probe.Health.Version, probe.RTT
				response["uptime_seconds"], response["encoded"], response["decoded"] = probe.Health.UptimeSeconds, probe.Health.Encoded, probe.Health.Decoded
				response["errors"], response["last_latency_ms"] = probe.Health.Errors, probe.Health.LastLatencyMS
				response["probe_age_seconds"] = math.Round(time.Since(probe.Checked).Seconds()*10) / 10
			}
		}
		devices = append(devices, device)
	}
	response["devices"], response["online_devices"] = devices, onlineCount
	response["online"] = onlineCount > 0
	if onlineCount > 0 {
		response["state"], response["message"] = "online", fmt.Sprintf("%d of %d AMBE devices online", onlineCount, len(targets))
	} else if checkedCount > 0 {
		response["message"] = "No heartbeat reply from the last idle-only probe"
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (g *Gateway) runVocoderHealthMonitor() {
	for {
		// A health check must never compete with a live 20 ms media frame. The
		// browser reads this cache; only this worker probes, and only while idle.
		if !dv30MediaQuality.recentlyActive(3 * time.Second) {
			targets := sessionVocoderTargets(g.sessions[0])
			for _, target := range targets {
				health, rtt, online := probeDV30Health(target)
				vocoderProbeMu.Lock()
				vocoderProbes[target.String()] = cachedVocoderProbe{Health: health, RTT: rtt, Online: online, Checked: time.Now()}
				vocoderProbeMu.Unlock()
			}
		}
		time.Sleep(15 * time.Second)
	}
}

func probeDV30Health(target *net.UDPAddr) (dv30HealthPayload, float64, bool) {
	var health dv30HealthPayload
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return health, 0, false
	}
	defer conn.Close()
	started := time.Now()
	if _, err = conn.WriteToUDP([]byte{0x70}, target); err != nil {
		return health, 0, false
	}
	_ = conn.SetReadDeadline(time.Now().Add(750 * time.Millisecond))
	packet := make([]byte, 2048)
	n, peer, err := conn.ReadFromUDP(packet)
	if err != nil || peer == nil || !peer.IP.Equal(target.IP) || peer.Port != target.Port || n < 2 || packet[0] != 0x71 {
		return health, 0, false
	}
	if json.Unmarshal(packet[1:n], &health) != nil || health.Status != "ok" {
		return health, 0, false
	}
	rtt := math.Round(float64(time.Since(started).Microseconds())/10) / 100
	return health, rtt, true
}

func (g *Gateway) broadcastText(msg []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for client := range g.clients {
		client.enqueue(WSMessage{messageType: websocket.TextMessage, data: msg})
	}
}

func (g *Gateway) sendClientText(client *WSClient, event map[string]any) {
	data, _ := json.Marshal(event)
	client.enqueue(WSMessage{messageType: websocket.TextMessage, data: data})
}

func (client *WSClient) enqueue(message WSMessage) bool {
	select {
	case <-client.done:
		return false
	case client.send <- message:
		return true
	default:
		client.shutdown()
		return false
	}
}

func (client *WSClient) shutdown() {
	client.closeOnce.Do(func() {
		close(client.done)
		_ = client.conn.Close()
	})
}

func authenticatedUser(r *http.Request) string {
	if proxySecret != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-DVHub-Proxy-Secret")), []byte(proxySecret)) != 1 {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(r.Header.Get("X-DVHub-Authenticated-User")))
}

func (g *Gateway) issueWSTicket(user, key string) (string, error) {
	random := make([]byte, 32)
	if _, err := cryptorand.Read(random); err != nil {
		return "", err
	}
	token := fmt.Sprintf("%x", random)
	now := time.Now()
	g.wsTicketMu.Lock()
	defer g.wsTicketMu.Unlock()
	if g.wsTickets == nil {
		g.wsTickets = make(map[string]wsTicket)
	}
	authenticated, anonymous, perKey := 0, 0, 0
	for existing, ticket := range g.wsTickets {
		if !ticket.expiresAt.After(now) {
			delete(g.wsTickets, existing)
			continue
		}
		if ticket.user == "" {
			anonymous++
		} else {
			authenticated++
		}
		if key != "" && ticket.key == key {
			perKey++
		}
	}
	if perKey >= wsTicketMaxPerKey {
		return "", fmt.Errorf("too many pending WebSocket tickets for this client")
	}
	if (user == "" && anonymous >= wsTicketMaxAnonymous) || (user != "" && authenticated >= wsTicketMaxAuthenticated) {
		return "", fmt.Errorf("too many pending WebSocket connections")
	}
	g.wsTickets[token] = wsTicket{user: user, key: key, expiresAt: now.Add(wsTicketLifetime)}
	return token, nil
}

func (g *Gateway) dashboardStaticHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/dashboard.html" || r.URL.Path == "/admin" || r.URL.Path == "/admin/" {
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			user := authenticatedUser(r)
			page, err := g.dashboardPage("/var/www/dvhub/dashboard.html")
			if err != nil {
				http.Error(w, "dashboard unavailable", http.StatusInternalServerError)
				return
			}
			ticket, err := g.issueWSTicket(user, requestClientKey(r))
			if err != nil {
				http.Error(w, "WebSocket capacity unavailable", http.StatusServiceUnavailable)
				return
			}
			page = []byte(strings.Replace(string(page), `<meta name="dvhub-ws-ticket" content="">`, `<meta name="dvhub-ws-ticket" content="`+ticket+`">`, 1))
			page = []byte(strings.Replace(string(page), `<meta name="dvhub-auth-user" content="">`, `<meta name="dvhub-auth-user" content="`+template.HTMLEscapeString(user)+`">`, 1))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(page)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var dashboardCache struct {
	sync.Mutex
	path  string
	mtime time.Time
	size  int64
	data  []byte
}

// dashboardPage returns the dashboard template, re-reading only when the file changes.
func (g *Gateway) dashboardPage(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	dashboardCache.Lock()
	defer dashboardCache.Unlock()
	if dashboardCache.data != nil && dashboardCache.path == path && dashboardCache.mtime.Equal(info.ModTime()) && dashboardCache.size == info.Size() {
		return append([]byte(nil), dashboardCache.data...), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dashboardCache.path, dashboardCache.mtime, dashboardCache.size, dashboardCache.data = path, info.ModTime(), info.Size(), data
	return append([]byte(nil), data...), nil
}

func (g *Gateway) handleWSTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	user := authenticatedUser(r)
	token, err := g.issueWSTicket(user, requestClientKey(r))
	if err != nil {
		http.Error(w, `{"error":"Unable to create WebSocket ticket"}`, http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ticket": token, "expires_in_seconds": 30, "authenticated": user != ""})
}

func (g *Gateway) consumeWSTicket(token string) (string, bool) {
	if len(token) != 64 {
		return "", false
	}
	g.wsTicketMu.Lock()
	defer g.wsTicketMu.Unlock()
	ticket, ok := g.wsTickets[token]
	if !ok {
		return "", false
	}
	delete(g.wsTickets, token)
	if !ticket.expiresAt.After(time.Now()) {
		return "", false
	}
	return ticket.user, true
}

func requireControlAuth(w http.ResponseWriter, r *http.Request) bool {
	if authenticatedUser(r) == "" {
		http.Error(w, `{"error":"Authentication required"}`, http.StatusUnauthorized)
		return false
	}
	if r.Header.Get("X-DVHub-Control") != "1" {
		http.Error(w, `{"error":"Control request rejected"}`, http.StatusForbidden)
		return false
	}
	return true
}

func (g *Gateway) registeredIdentity(client *WSClient, session *UserSession) (RadioIDInfo, bool, string) {
	session.mu.RLock()
	dmrID := session.DMRID
	callsign := strings.ToUpper(strings.TrimSpace(session.Callsign))
	linked := session.LinkActive && (session.Mode != "DMR" || session.AuthStage == authRunning)
	session.mu.RUnlock()
	if !linked {
		return RadioIDInfo{}, false, "The selected network is not connected"
	}
	if client == nil || client.user == "" || !strings.EqualFold(client.user, callsign) {
		return RadioIDInfo{}, false, "The authenticated account is not authorised for this callsign"
	}
	g.dbMutex.RLock()
	info, found := g.idDB[dmrID]
	g.dbMutex.RUnlock()
	if !found {
		return RadioIDInfo{}, false, fmt.Sprintf("DMR ID %d is not in the RadioID database", dmrID)
	}
	if info.Callsign == "" || !strings.EqualFold(info.Callsign, callsign) {
		return info, false, fmt.Sprintf("DMR ID %d is registered to %s, not %s", dmrID, info.Callsign, callsign)
	}
	return info, true, ""
}

func (g *Gateway) acquireTX(client *WSClient, nodeID int) {
	session := g.sessionByID(nodeID)
	if session == nil {
		g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "reason": "Unknown gateway node"})
		return
	}
	_, valid, reason := g.registeredIdentity(client, session)
	if !valid {
		g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "node_id": nodeID, "reason": reason})
		return
	}
	g.bridgeMu.Lock()
	radioBusy := g.bridge.Active && g.bridge.ActiveNode != 0 && time.Now().Before(g.bridge.ActiveUntil)
	g.bridgeMu.Unlock()
	if radioBusy {
		g.sendClientText(client, map[string]any{"type": "tx_status", "state": "busy", "reason": "A registered DMR radio stream is active"})
		return
	}
	// Native browser-to-network framing is intentionally disabled. The previous
	// implementation emitted non-standard DMR/YSF bursts. Voice must traverse a
	// standards-compliant MMDVMHost/DMRGateway/YSF2DMR path instead.
	g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "node_id": nodeID, "reason": "Native browser TX is disabled; use the standards-compliant gateway path"})
}

func (g *Gateway) registeredDMRID(id uint32) bool {
	if id == 0 {
		return false
	}
	g.dbMutex.RLock()
	_, found := g.idDB[id]
	g.dbMutex.RUnlock()
	return found
}

func (g *Gateway) reportRejectedDMR(id uint32) {
	now := time.Now()
	g.rejectedMu.Lock()
	last := g.rejectedDMR[id]
	if now.Sub(last) < 10*time.Second {
		g.rejectedMu.Unlock()
		return
	}
	g.rejectedDMR[id] = now
	g.rejectedMu.Unlock()
	msg, _ := json.Marshal(map[string]any{"type": "tx_status", "state": "denied", "dmr_id": id, "reason": "Source DMR ID is not in the RadioID database"})
	g.broadcastText(msg)
}

func (g *Gateway) handleWS(w http.ResponseWriter, r *http.Request) {
	user, ticketOK := g.consumeWSTicket(r.URL.Query().Get("ticket"))
	if !ticketOK {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	conn.SetReadLimit(wsMaxMessageBytes)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	client := &WSClient{
		conn: conn,
		user: user,
		send: make(chan WSMessage, 64),
		done: make(chan struct{}),
	}

	g.mu.Lock()
	g.clients[client] = true
	g.mu.Unlock()

	go func() {
		defer client.shutdown()
		pinger := time.NewTicker(wsPingInterval)
		defer pinger.Stop()
		for {
			select {
			case <-client.done:
				return
			case <-pinger.C:
				if err := client.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(2*time.Second)); err != nil {
					return
				}
			case msg := <-client.send:
				_ = client.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := client.conn.WriteMessage(msg.messageType, msg.data); err != nil {
					return
				}
			}
		}
	}()

	for {
		msgType, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}

		if msgType == websocket.TextMessage {
			var req map[string]any
			if err := json.Unmarshal(msg, &req); err != nil {
				continue
			}
			if _, isCommand := req["cmd"]; isCommand && client.user == "" {
				g.sendClientText(client, map[string]any{"type": "control_status", "state": "denied", "reason": "Administrator authentication required"})
				continue
			}

			if req["cmd"] == "node_state" {
				nodeValue, nodeOK := jsonUint32(req["node_id"], MaxUsers)
				active, _ := req["active"].(bool)
				if !nodeOK {
					continue
				}
				nodeID := int(nodeValue)
				if g.conferencePermanent.Load() && (nodeID == 1 || nodeID == 2 || nodeID == 4) {
					if session := g.sessionByID(nodeID); session != nil {
						session.mu.RLock()
						state := "disconnected"
						if session.AuthStage == authRunning {
							state = "connected"
						} else if session.LinkActive {
							state = "connecting"
						} else if !session.LastRejected.IsZero() {
							state = "rejected"
						}
						session.mu.RUnlock()
						g.sendNetworkStatus(session, state, "This network leg is managed by the permanent TG23530 conference")
					}
					continue
				}
				if !active {
					if session := g.sessionByID(nodeID); session != nil {
						g.disconnectNetwork(session, "Disconnected")
					}
					continue
				}
				mode, modeOK := req["mode"].(string)
				target, targetOK := req["target"].(string)
				if !modeOK || !targetOK {
					continue
				}
				if mode != "DMR" {
					g.sendClientText(client, map[string]any{"type": "network_status", "node_id": nodeValue, "state": "error", "message": "Native YSF sessions are unavailable; use the managed YSFReflector/YSF2DMR service"})
					continue
				}
				for _, s := range g.sessions {
					if s.ID == nodeID {
						s.mu.Lock()
						s.Mode = mode
						s.Target = target
						if tg, ok := jsonUint32(req["tg"], 0xFFFFFF); ok {
							s.TG = tg
						}
						if pwd, ok := req["password"].(string); ok {
							s.UserPassword = pwd
						}
						if callsign, ok := req["callsign"].(string); ok {
							s.Callsign = strings.ToUpper(strings.TrimSpace(callsign))
						}
						if dmrID, ok := jsonUint32(req["dmr_id"], 999999999); ok {
							s.DMRID = dmrID
						}
						if repeaterID, ok := jsonUint32(req["repeater_id"], 999999999); ok {
							s.RepeaterID = repeaterID
						}
						if options, ok := req["options"].(string); ok {
							s.Options = strings.TrimSpace(options)
						}
						s.LinkActive = true
						s.mu.Unlock()

						if mode == "DMR" {
							g.beginDMRLogin(s)
						} else {
							remote := resolveNetworkTarget(target)
							s.mu.Lock()
							s.RemoteAddr = remote
							s.LinkActive = remote != nil
							s.mu.Unlock()
							if remote == nil {
								g.sendNetworkStatus(s, "error", "Unable to resolve YSF target")
							} else {
								g.sendNetworkStatus(s, "connected", "YSF target selected")
							}
						}
						fmt.Printf("[CFG] Node %d: %s -> %s TG/REF %d\n", nodeID, mode, target, s.TG)
						break
					}
				}
			} else if req["cmd"] == "bridge_state" {
				active, _ := req["active"].(bool)
				if !active {
					g.bridgeMu.Lock()
					g.bridge.Active = false
					g.bridgeMu.Unlock()
					g.sendBridgeStatus("disconnected", "Bridge disconnected")
					continue
				}
				aNode, aOK := jsonUint32(req["a_node"], MaxUsers)
				bNode, bOK := jsonUint32(req["b_node"], MaxUsers)
				aTG, aTGOK := jsonUint32(req["a_tg"], 0xFFFFFF)
				bTG, bTGOK := jsonUint32(req["b_tg"], 0xFFFFFF)
				cNodeValue, cNodeOK := jsonUint32(req["c_node"], MaxUsers)
				cTGValue, cTGOK := jsonUint32(req["c_tg"], 0xFFFFFF)
				cNode, cTG := 0, uint32(0)
				if cNodeOK && cNodeValue > 0 {
					cNode, cTG = int(cNodeValue), cTGValue
				}
				if !aOK || !bOK || !aTGOK || !bTGOK || aNode == bNode {
					g.sendBridgeStatus("error", "Choose two different DMR networks and valid talkgroups")
					continue
				}
				if cNode != 0 && (!cTGOK || cTG < 1 || cNode == int(aNode) || cNode == int(bNode)) {
					g.sendBridgeStatus("error", "Choose three different DMR networks and valid talkgroups")
					continue
				}
				g.bridgeMu.Lock()
				g.bridge = BridgeRoute{Active: true, ANode: int(aNode), ATG: aTG, BNode: int(bNode), BTG: bTG, CNode: cNode, CTG: cTG, Suppress: make(map[int]BridgeSuppression), Fingerprints: make(map[[32]byte]time.Time)}
				g.bridgeMu.Unlock()
				g.updateBridgeStatus()
			} else if req["cmd"] == "tx_start" {
				nodeValue, ok := jsonUint32(req["node_id"], MaxUsers)
				if !ok {
					g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "reason": "Invalid node"})
					continue
				}
				g.acquireTX(client, int(nodeValue))
			} else if req["cmd"] == "tx_stop" {
				g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "reason": "Native browser TX is disabled"})
			} else if req["cmd"] == "set_vocoder" {
				vocType, _ := req["type"].(string)
				if vocType != "hw" {
					g.sendClientText(client, map[string]any{"type": "vocoder_status", "state": "error", "reason": "Only hardware AMBE is available"})
					continue
				}
				for _, s := range g.sessions {
					s.UseHWVocoder.Store(true)
				}
				fmt.Printf("[VOC] Switched to hardware-only vocoder\n")
				g.sendClientText(client, map[string]any{"type": "vocoder_status", "state": "active", "mode": "hw"})
			} else if req["cmd"] == "set_dv30" {
				addr1, _ := req["addr1"].(string)
				if addr1 == "" {
					addr1, _ = req["addr"].(string)
				} // backwards compatibility
				addr2, _ := req["addr2"].(string)
				count := 1
				if value, ok := req["count"].(float64); ok && int(value) == 2 {
					count = 2
				}
				primary, primaryOK := allowedVocoderAddress(addr1)
				secondary, secondaryOK := allowedVocoderAddress(addr2)
				if !primaryOK || (count == 2 && !secondaryOK) {
					g.sendClientText(client, map[string]any{"type": "vocoder_status", "state": "error", "reason": "AMBE target is not in the server allowlist"})
					continue
				}
				if count == 1 {
					secondary = nil
				}
				for _, s := range g.sessions {
					s.DV30Addr.Store(primary)
					s.DV30Addr2.Store(secondary)
					s.DV30Count.Store(int32(count))
				}
				fmt.Printf("[VOC] AMBE hardware configured: count=%d primary=%s secondary=%s\n", count, safeVocoderAddress(primary), safeVocoderAddress(secondary))
			}

		} else if msgType == websocket.BinaryMessage {
			if client.user == "" {
				g.sendClientText(client, map[string]any{"type": "control_status", "state": "denied", "reason": "Administrator authentication required"})
				continue
			}
			g.sendClientText(client, map[string]any{"type": "tx_status", "state": "denied", "reason": "Native browser audio is unavailable"})
		}
	}
	g.mu.Lock()
	delete(g.clients, client)
	g.mu.Unlock()
	client.shutdown()
}

func (g *Gateway) sendNetworkStatus(s *UserSession, state, message string) {
	s.mu.RLock()
	event := map[string]any{
		"type":                   "network_status",
		"node_id":                s.ID,
		"state":                  state,
		"message":                message,
		"network":                s.Target,
		"dmr_id":                 s.DMRID,
		"repeater_id":            s.RepeaterID,
		"requires_user_password": s.RequiresUserPassword,
	}
	s.mu.RUnlock()
	data, _ := json.Marshal(event)
	g.broadcastText(data)
}

func loadBrandMeisterToken() (string, error) {
	data, err := os.ReadFile(brandMeisterTokenPath)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 100 || len(token) > 4096 || len(strings.Split(token, ".")) != 3 || strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("invalid BrandMeister API token")
	}
	return token, nil
}

func (g *Gateway) handleBrandMeisterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	token, err := loadBrandMeisterToken()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]any{"configured": false, "verified": false, "status": "not configured"})
		return
	}
	request, err := http.NewRequest(http.MethodGet, "https://api.brandmeister.network/v2/selfcare/byCall?callsign="+url.QueryEscape(appConfig.OperatorCallsign), nil)
	if err != nil {
		http.Error(w, `{"error":"Unable to prepare API verification"}`, http.StatusInternalServerError)
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]any{"configured": true, "verified": false, "status": "unavailable"})
		return
	}
	defer response.Body.Close()
	verified := response.StatusCode >= 200 && response.StatusCode < 300
	status := "rejected"
	if verified {
		status = "verified"
	}
	json.NewEncoder(w).Encode(map[string]any{"configured": true, "verified": verified, "status": status})
}

func loadDMRHost(target string) (DMRHostEntry, error) {
	return loadDMRHostFromFile(dmrHostsPath, target)
}

func loadDMRHostFromFile(path, target string) (DMRHostEntry, error) {
	configured, exists := dmrNetworkTargets[target]
	if !exists {
		return DMRHostEntry{}, fmt.Errorf("unknown DMR master")
	}
	configuredHost := configured
	if host, _, err := net.SplitHostPort(configured); err == nil {
		configuredHost = host
	}
	wantedName := dmrNetworkHostNames[target]
	file, err := os.Open(path)
	if err != nil {
		return DMRHostEntry{}, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if !strings.EqualFold(fields[2], configuredHost) && (wantedName == "" || !strings.EqualFold(fields[0], wantedName)) {
			continue
		}
		port, err := strconv.Atoi(fields[4])
		if err != nil || port < 1 || port > 65535 || fields[3] == "" {
			return DMRHostEntry{}, fmt.Errorf("invalid DMR host entry for %s", target)
		}
		return DMRHostEntry{Name: fields[0], Host: fields[2], Password: fields[3], Port: port}, nil
	}
	if err := scanner.Err(); err != nil {
		return DMRHostEntry{}, err
	}
	return DMRHostEntry{}, fmt.Errorf("DMR master %s is not present in DMR_Hosts.txt", target)
}

func dmrRequiresUserPassword(target string, entry DMRHostEntry) bool {
	return target == "BrandMeister-UK-2341" || target == "TGIF" || strings.EqualFold(entry.Password, "PASSWORD")
}

func (g *Gateway) sessionByID(id int) *UserSession {
	for _, session := range g.sessions {
		if session.ID == id {
			return session
		}
	}
	return nil
}

func (g *Gateway) sendBridgeStatus(state, message string) {
	g.bridgeMu.Lock()
	route := g.bridge
	g.bridgeMu.Unlock()
	data, _ := json.Marshal(map[string]any{
		"type": "bridge_status", "state": state, "message": message,
		"a_node": route.ANode, "a_tg": route.ATG, "b_node": route.BNode, "b_tg": route.BTG, "c_node": route.CNode, "c_tg": route.CTG,
		"talker": g.bridgeTalker(route),
	})
	g.broadcastText(data)
}

func (g *Gateway) bridgeTalker(route BridgeRoute) map[string]any {
	now := time.Now()
	busy := route.Active && route.ActiveNode != 0 && now.Before(route.ActiveUntil)
	holdMilliseconds := int64(0)
	if busy {
		holdMilliseconds = route.ActiveUntil.Sub(now).Milliseconds()
	}
	network := ""
	talkgroup := uint32(0)
	if route.ActiveNode == -1 {
		network = "Yorkshire Link local DMR master"
	} else if session := g.sessionByID(route.ActiveNode); session != nil {
		session.mu.RLock()
		network = session.Target
		talkgroup = session.TG
		session.mu.RUnlock()
	}
	return map[string]any{
		"busy": busy, "node": route.ActiveNode, "network": network,
		"talkgroup": talkgroup, "stream_id": route.ActiveStream,
		"hold_milliseconds": holdMilliseconds,
	}
}

func (g *Gateway) updateBridgeStatus() {
	g.bridgeMu.Lock()
	route := g.bridge
	g.bridgeMu.Unlock()
	if !route.Active {
		return
	}
	allReady := true
	for node := range bridgeEndpoints(route) {
		session := g.sessionByID(node)
		if session == nil {
			g.sendBridgeStatus("error", "Bridge endpoint is unavailable")
			return
		}
		session.mu.RLock()
		ready := session.LinkActive && session.AuthStage == authRunning
		session.mu.RUnlock()
		allReady = allReady && ready
	}
	if allReady {
		g.sendBridgeStatus("connected", "DMR conference bridge active")
	} else {
		g.sendBridgeStatus("connecting", "Waiting for DMR masters")
	}
}

func bridgeEndpoints(route BridgeRoute) map[int]uint32 {
	endpoints := map[int]uint32{route.ANode: route.ATG, route.BNode: route.BTG}
	if route.CNode > 0 && route.CTG > 0 {
		endpoints[route.CNode] = route.CTG
	}
	return endpoints
}

func baseRepeaterDMRID(repeaterID uint32) uint32 {
	if repeaterID > 99999999 {
		return repeaterID / 100
	}
	if repeaterID > 9999999 {
		return repeaterID / 10
	}
	return repeaterID
}

func localMasterSecret() string {
	data, err := os.ReadFile(localMasterSecretPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func sameUDPAddress(left, right *net.UDPAddr) bool {
	return left != nil && right != nil && left.Port == right.Port && left.IP.Equal(right.IP)
}

func (g *Gateway) writeMasterPacket(address *net.UDPAddr, packet []byte) {
	g.masterMu.RLock()
	conn := g.masterConn
	g.masterMu.RUnlock()
	if conn != nil && address != nil {
		_, _ = conn.WriteToUDP(packet, address)
	}
}

func masterControlID(data []byte) uint32 {
	if len(data) < 8 {
		return 0
	}
	return binary.BigEndian.Uint32(data[4:8])
}

func (g *Gateway) rejectMaster(address *net.UDPAddr, repeaterID uint32) {
	packet := append([]byte("MSTNAK"), writeUint32BE(repeaterID)...)
	g.writeMasterPacket(address, packet)
}

func (g *Gateway) handleMasterControl(data []byte, address *net.UDPAddr) bool {
	if len(data) < 4 || address == nil {
		return false
	}

	switch {
	case len(data) >= 8 && string(data[:4]) == "RPTL":
		repeaterID := masterControlID(data)
		baseID := baseRepeaterDMRID(repeaterID)
		if repeaterID == 0 || !g.registeredDMRID(baseID) || localMasterSecret() == "" {
			g.rejectMaster(address, repeaterID)
			return true
		}
		client := &DMRMasterClient{RepeaterID: repeaterID, BaseDMRID: baseID, Address: address, Stage: masterWaitingKey, Connected: time.Now(), LastSeen: time.Now()}
		if _, err := cryptorand.Read(client.Salt[:]); err != nil {
			g.rejectMaster(address, repeaterID)
			return true
		}
		g.masterMu.Lock()
		if len(g.masterClients) >= 32 {
			for id, existing := range g.masterClients {
				if time.Since(existing.LastSeen) > 90*time.Second {
					delete(g.masterClients, id)
				}
			}
		}
		if len(g.masterClients) >= 32 {
			g.masterMu.Unlock()
			g.rejectMaster(address, repeaterID)
			return true
		}
		g.masterClients[repeaterID] = client
		g.masterMu.Unlock()
		packet := append([]byte("RPTACK"), client.Salt[:]...)
		g.writeMasterPacket(address, packet)
		return true

	case len(data) >= 40 && string(data[:4]) == "RPTK":
		repeaterID := masterControlID(data)
		g.masterMu.Lock()
		client := g.masterClients[repeaterID]
		if client == nil || client.Stage != masterWaitingKey || !sameUDPAddress(client.Address, address) {
			g.masterMu.Unlock()
			g.rejectMaster(address, repeaterID)
			return true
		}
		payload := append(append([]byte{}, client.Salt[:]...), []byte(localMasterSecret())...)
		expected := sha256.Sum256(payload)
		if !equalBytes(expected[:], data[8:40]) {
			delete(g.masterClients, repeaterID)
			g.masterMu.Unlock()
			g.rejectMaster(address, repeaterID)
			return true
		}
		client.Stage = masterWaitingConfig
		client.LastSeen = time.Now()
		g.masterMu.Unlock()
		g.writeMasterPacket(address, []byte("RPTACK"))
		return true

	// RPTCL must be matched before RPTC: "RPTC" is a prefix of "RPTCL".
	case len(data) >= 9 && string(data[:5]) == "RPTCL":
		repeaterID := binary.BigEndian.Uint32(data[5:9])
		g.masterMu.Lock()
		// Only the address that owns the session may close it.
		if client := g.masterClients[repeaterID]; client != nil && sameUDPAddress(client.Address, address) {
			delete(g.masterClients, repeaterID)
		}
		g.masterMu.Unlock()
		return true

	case len(data) >= 8 && string(data[:4]) == "RPTC":
		repeaterID := masterControlID(data)
		g.masterMu.Lock()
		client := g.masterClients[repeaterID]
		if client == nil || client.Stage < masterWaitingConfig || !sameUDPAddress(client.Address, address) {
			g.masterMu.Unlock()
			g.rejectMaster(address, repeaterID)
			return true
		}
		if len(data) >= 16 {
			client.Callsign = strings.TrimSpace(string(data[8:16]))
		}
		client.Stage = masterRunning
		client.LastSeen = time.Now()
		g.masterMu.Unlock()
		g.writeMasterPacket(address, []byte("RPTACK"))
		return true

	case len(data) >= 8 && string(data[:4]) == "RPTO":
		repeaterID := masterControlID(data)
		g.masterMu.Lock()
		client := g.masterClients[repeaterID]
		// Options are only valid after the key exchange (RPTK) has succeeded;
		// RPTO must never promote a client that has not authenticated.
		valid := client != nil && client.Stage >= masterWaitingConfig && sameUDPAddress(client.Address, address)
		if valid {
			client.Stage = masterRunning
			client.LastSeen = time.Now()
		}
		g.masterMu.Unlock()
		if valid {
			g.writeMasterPacket(address, []byte("RPTACK"))
		} else {
			g.rejectMaster(address, repeaterID)
		}
		return true

	case len(data) >= 11 && string(data[:7]) == "RPTPING":
		repeaterID := binary.BigEndian.Uint32(data[7:11])
		g.masterMu.Lock()
		client := g.masterClients[repeaterID]
		valid := client != nil && client.Stage == masterRunning && sameUDPAddress(client.Address, address)
		if valid {
			client.LastSeen = time.Now()
		}
		g.masterMu.Unlock()
		if valid {
			g.writeMasterPacket(address, append([]byte("MSTPONG"), writeUint32BE(repeaterID)...))
		} else {
			g.rejectMaster(address, repeaterID)
		}
		return true

	}
	return false
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}

func (g *Gateway) authenticatedMasterClient(repeaterID uint32, address *net.UDPAddr) *DMRMasterClient {
	g.masterMu.RLock()
	defer g.masterMu.RUnlock()
	client := g.masterClients[repeaterID]
	if client == nil || client.Stage != masterRunning || !sameUDPAddress(client.Address, address) || time.Since(client.LastSeen) > 90*time.Second {
		return nil
	}
	copy := *client
	return &copy
}

func (g *Gateway) broadcastMasterFrame(data []byte, exceptRepeaterID uint32) {
	g.masterMu.RLock()
	clients := make([]*DMRMasterClient, 0, len(g.masterClients))
	for _, client := range g.masterClients {
		if client.Stage == masterRunning && client.RepeaterID != exceptRepeaterID && time.Since(client.LastSeen) <= 90*time.Second {
			copy := *client
			clients = append(clients, &copy)
		}
	}
	g.masterMu.RUnlock()
	for _, client := range clients {
		g.writeMasterPacket(client.Address, data)
	}
}

func (g *Gateway) runLocalDMRMaster() {
	address := &net.UDPAddr{IP: net.IPv4zero, Port: LocalMasterPort}
	conn, err := net.ListenUDP("udp", address)
	if err != nil {
		fmt.Printf("[MASTER] DMR listener failed: %v\n", err)
		return
	}
	g.masterMu.Lock()
	g.masterConn = conn
	g.masterMu.Unlock()
	fmt.Printf("[MASTER] Yorkshire Link DMR master listening on UDP %d\n", LocalMasterPort)

	buffer := make([]byte, 2048)
	for {
		n, remote, readErr := conn.ReadFromUDP(buffer)
		if readErr != nil {
			continue
		}
		packet := append([]byte(nil), buffer[:n]...)
		if g.handleMasterControl(packet, remote) {
			continue
		}
		if len(packet) < 55 || string(packet[:4]) != "DMRD" {
			continue
		}
		dmrMediaQuality.observe("local-master", parseDMRTrafficMeta(packet))
		repeaterID := binary.BigEndian.Uint32(packet[11:15])
		client := g.authenticatedMasterClient(repeaterID, remote)
		if client == nil {
			g.rejectMaster(remote, repeaterID)
			continue
		}
		sourceID := uint32(packet[5])<<16 | uint32(packet[6])<<8 | uint32(packet[7])
		if !g.registeredDMRID(sourceID) {
			g.reportRejectedDMR(sourceID)
			continue
		}
		g.masterMu.Lock()
		if current := g.masterClients[repeaterID]; current != nil {
			current.LastSeen = time.Now()
		}
		g.masterMu.Unlock()
		g.forwardBridgeFrameFrom(-1, dmrDestination(packet), repeaterID, packet)
	}
}

func (g *Gateway) handleLocalMasterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	g.masterMu.Lock()
	clients := make([]map[string]any, 0, len(g.masterClients))
	for id, client := range g.masterClients {
		if time.Since(client.LastSeen) > 90*time.Second {
			delete(g.masterClients, id)
			continue
		}
		state := "authenticating"
		if client.Stage == masterRunning {
			state = "connected"
		}
		clients = append(clients, map[string]any{
			"repeater_id":       client.RepeaterID,
			"dmr_id":            client.BaseDMRID,
			"callsign":          client.Callsign,
			"address":           client.Address.String(),
			"state":             state,
			"connected_seconds": int64(time.Since(client.Connected).Seconds()),
			"idle_seconds":      int64(time.Since(client.LastSeen).Seconds()),
		})
	}
	running := g.masterConn != nil && localMasterSecret() != ""
	g.masterMu.Unlock()
	sort.Slice(clients, func(i, j int) bool { return clients[i]["repeater_id"].(uint32) < clients[j]["repeater_id"].(uint32) })
	json.NewEncoder(w).Encode(map[string]any{"running": running, "port": LocalMasterPort, "talkgroup": LocalMasterTG, "clients": clients})
}

func dmrDestination(data []byte) uint32 {
	if len(data) < 20 || string(data[:4]) != "DMRD" {
		return 0
	}
	return uint32(data[8])<<16 | uint32(data[9])<<8 | uint32(data[10])
}

func dmrStreamID(data []byte) uint32 {
	if len(data) < 20 {
		return 0
	}
	return binary.BigEndian.Uint32(data[16:20])
}

func dmrFingerprint(data []byte) [32]byte {
	// Ignore destination, repeater and stream IDs because linked networks may
	// rewrite them. The source radio plus encoded voice/data payload remains
	// stable enough to recognise a frame returning through an external bridge.
	payload := make([]byte, 0, 3+len(data)-20)
	payload = append(payload, data[5:8]...)
	payload = append(payload, data[20:]...)
	return sha256.Sum256(payload)
}

func (g *Gateway) forwardBridgeFrame(source *UserSession, data []byte) {
	source.mu.RLock()
	sourceTG := source.TG
	source.mu.RUnlock()
	g.forwardBridgeFrameFrom(source.ID, sourceTG, 0, data)
}

func (g *Gateway) forwardBridgeFrameFrom(sourceNode int, sourceTG uint32, sourceRepeaterID uint32, data []byte) {
	if len(data) < 55 || string(data[:4]) != "DMRD" {
		return
	}
	g.bridgeMu.Lock()
	route := &g.bridge
	if !route.Active {
		g.bridgeMu.Unlock()
		return
	}
	if dmrDestination(data) == 0 {
		g.bridgeMu.Unlock()
		return
	}
	if sourceNode == -1 && dmrDestination(data) != LocalMasterTG {
		g.bridgeMu.Unlock()
		return
	}
	streamID := dmrStreamID(data)
	now := time.Now()
	endpoints := bridgeEndpoints(*route)
	if sourceNode > 0 {
		configuredTG, sourceOK := endpoints[sourceNode]
		if !sourceOK {
			g.bridgeMu.Unlock()
			return
		}
		sourceTG = configuredTG
	}
	if sourceTG == 0 {
		g.bridgeMu.Unlock()
		return
	}
	if suppression, ok := route.Suppress[sourceNode]; ok && suppression.Stream == streamID && now.Before(suppression.Until) {
		g.bridgeMu.Unlock()
		return
	}
	if dmrDestination(data) != sourceTG {
		g.bridgeMu.Unlock()
		return
	}
	if route.ActiveNode != 0 && route.ActiveNode != sourceNode && now.Before(route.ActiveUntil) {
		g.bridgeMu.Unlock()
		return
	}
	if route.ActiveNode == sourceNode && route.ActiveStream != 0 && route.ActiveStream != streamID && now.Before(route.ActiveUntil) {
		g.bridgeMu.Unlock()
		return
	}
	if route.Fingerprints == nil {
		route.Fingerprints = make(map[[32]byte]time.Time)
	}
	for fingerprint, expires := range route.Fingerprints {
		if !now.Before(expires) {
			delete(route.Fingerprints, fingerprint)
		}
	}
	fingerprint := dmrFingerprint(data)
	if expires, seen := route.Fingerprints[fingerprint]; seen && now.Before(expires) {
		g.bridgeMu.Unlock()
		return
	}
	route.Fingerprints[fingerprint] = now.Add(4 * time.Second)
	route.ActiveNode = sourceNode
	route.ActiveStream = streamID
	route.ActiveUntil = now.Add(2 * time.Second)
	targets := make(map[int]uint32, len(endpoints)-1)
	for targetNode, targetTG := range endpoints {
		if targetNode == sourceNode {
			continue
		}
		targets[targetNode] = targetTG
		route.Suppress[targetNode] = BridgeSuppression{Stream: streamID, Until: now.Add(5 * time.Second)}
	}
	g.bridgeMu.Unlock()
	g.broadcastMasterFrame(data, sourceRepeaterID)
	for targetNode, targetTG := range targets {
		target := g.sessionByID(targetNode)
		if target == nil {
			continue
		}
		target.mu.RLock()
		ready := target.LinkActive && target.AuthStage == authRunning
		repeaterID := target.RepeaterID
		target.mu.RUnlock()
		if !ready {
			continue
		}
		forwarded := append([]byte(nil), data...)
		forwarded[8], forwarded[9], forwarded[10] = byte(targetTG>>16), byte(targetTG>>8), byte(targetTG)
		binary.BigEndian.PutUint32(forwarded[11:15], repeaterID)
		_ = g.writeNetworkPacket(target, forwarded)
	}
}

func writeUint32BE(value uint32) []byte {
	data := make([]byte, 4)
	binary.BigEndian.PutUint32(data, value)
	return data
}

func (g *Gateway) writeNetworkPacket(s *UserSession, packet []byte) error {
	s.mu.RLock()
	conn := s.Conn
	remote := s.RemoteAddr
	s.mu.RUnlock()
	if conn == nil || remote == nil {
		return fmt.Errorf("network socket is not ready")
	}
	_, err := conn.WriteToUDP(packet, remote)
	if err == nil {
		s.mu.Lock()
		s.LastControl = time.Now()
		s.mu.Unlock()
	}
	return err
}

func (g *Gateway) beginDMRLogin(s *UserSession) {
	s.mu.RLock()
	target := s.Target
	userPassword := s.UserPassword
	dmrID := s.DMRID
	repeaterID := s.RepeaterID
	callsign := s.Callsign
	s.mu.RUnlock()

	entry, err := loadDMRHost(target)
	if err != nil {
		s.mu.Lock()
		s.LinkActive = false
		s.AuthStage = authDisconnected
		s.mu.Unlock()
		g.sendNetworkStatus(s, "error", "DMR master configuration is unavailable")
		return
	}
	requiresUserPassword := dmrRequiresUserPassword(target, entry)
	authPassword := entry.Password
	if requiresUserPassword {
		authPassword = userPassword
	}
	if dmrID < 1000000 || repeaterID < 1000000 || authPassword == "" || callsign == "" {
		s.mu.Lock()
		s.LinkActive = false
		s.AuthStage = authDisconnected
		s.mu.Unlock()
		g.sendNetworkStatus(s, "error", "Callsign, DMR ID and the required user credential are required")
		return
	}
	remote, err := net.ResolveUDPAddr("udp", net.JoinHostPort(entry.Host, strconv.Itoa(entry.Port)))
	if err != nil {
		s.mu.Lock()
		s.LinkActive = false
		s.AuthStage = authDisconnected
		s.mu.Unlock()
		g.sendNetworkStatus(s, "error", "Unable to resolve DMR master")
		return
	}
	s.mu.Lock()
	if s.Target != target || !s.LinkActive {
		s.mu.Unlock()
		return
	}
	s.MasterPassword = entry.Password
	s.RequiresUserPassword = requiresUserPassword
	s.AuthPassword = authPassword
	s.RemoteAddr = remote
	s.AuthStage = authWaitingLogin
	s.LastNetwork = time.Now()
	s.mu.Unlock()

	packet := append([]byte("RPTL"), writeUint32BE(repeaterID)...)
	if err := g.writeNetworkPacket(s, packet); err != nil {
		g.sendNetworkStatus(s, "error", "Unable to contact DMR master")
		return
	}
	g.sendNetworkStatus(s, "connecting", "Waiting for master authentication")
}

func (g *Gateway) disconnectNetwork(s *UserSession, message string) {
	s.mu.RLock()
	connected := s.AuthStage == authRunning
	repeaterID := s.RepeaterID
	mode := s.Mode
	s.mu.RUnlock()
	if connected && mode == "DMR" {
		packet := append([]byte("RPTCL"), writeUint32BE(repeaterID)...)
		_ = g.writeNetworkPacket(s, packet)
	}
	s.mu.Lock()
	s.LinkActive = false
	s.AuthStage = authDisconnected
	s.RemoteAddr = nil
	s.UserPassword = ""
	s.MasterPassword = ""
	s.AuthPassword = ""
	s.RequiresUserPassword = false
	s.mu.Unlock()
	g.sendNetworkStatus(s, "disconnected", message)
	g.updateBridgeStatus()
}

func (g *Gateway) logoutNetworkSessions() {
	for _, session := range g.sessions {
		if session == nil {
			continue
		}
		session.mu.RLock()
		connected := session.LinkActive && session.AuthStage == authRunning && session.Mode == "DMR"
		repeaterID := session.RepeaterID
		session.mu.RUnlock()
		if !connected {
			continue
		}
		packet := append([]byte("RPTCL"), writeUint32BE(repeaterID)...)
		if err := g.writeNetworkPacket(session, packet); err != nil {
			log.Printf("[NET] logout node %d: %v", session.ID, err)
		}
	}
}

func (g *Gateway) sendDMRAuthorisation(s *UserSession, salt []byte) {
	s.mu.RLock()
	password := s.AuthPassword
	repeaterID := s.RepeaterID
	s.mu.RUnlock()
	payload := append(append([]byte{}, salt...), []byte(password)...)
	digest := sha256.Sum256(payload)
	packet := append([]byte("RPTK"), writeUint32BE(repeaterID)...)
	packet = append(packet, digest[:]...)
	_ = g.writeNetworkPacket(s, packet)
}

func (g *Gateway) sendDMRConfig(s *UserSession) {
	s.mu.RLock()
	callsign := s.Callsign
	repeaterID := s.RepeaterID
	s.mu.RUnlock()
	config := fmt.Sprintf("%-8.8s%09d%09d%02d%02d%8.8s%9.9s%03d%-20.20s%-19.19s%c%-124.124s%-40.40s%-40.40s",
		callsign, 435000000, 435000000, 1, 1, "53.80000", "-1.500000", 0,
		"Yorkshire, UK", "Yorkshire Link HUB", '4', appConfig.PublicURL, "20260722", "MMDVM")
	packet := append([]byte("RPTC"), writeUint32BE(repeaterID)...)
	packet = append(packet, []byte(config)...)
	_ = g.writeNetworkPacket(s, packet)
}

func (g *Gateway) sendDMROptions(s *UserSession) {
	s.mu.RLock()
	repeaterID := s.RepeaterID
	options := s.Options
	s.mu.RUnlock()
	packet := append([]byte("RPTO"), writeUint32BE(repeaterID)...)
	packet = append(packet, []byte(options)...)
	_ = g.writeNetworkPacket(s, packet)
}

func (g *Gateway) markDMRConnected(s *UserSession) {
	s.mu.Lock()
	s.AuthStage = authRunning
	s.LastNetwork = time.Now()
	s.LastRejected = time.Time{}
	network := s.Target
	repeaterID := s.RepeaterID
	s.mu.Unlock()
	fmt.Printf("[NET] Node %d logged into %s as %d\n", s.ID, network, repeaterID)
	g.sendNetworkStatus(s, "connected", "Master login accepted")
	g.updateBridgeStatus()
}

func (g *Gateway) handleDMRControl(s *UserSession, data []byte, remote *net.UDPAddr) bool {
	s.mu.RLock()
	expected := s.RemoteAddr
	stage := s.AuthStage
	options := s.Options
	s.mu.RUnlock()
	if expected == nil || remote == nil || !expected.IP.Equal(remote.IP) || expected.Port != remote.Port {
		return false
	}

	if len(data) >= 6 && (string(data[:6]) == "RPTACK" || string(data[:6]) == "MSTACK") {
		s.mu.Lock()
		s.LastNetwork = time.Now()
		s.mu.Unlock()
		switch stage {
		case authWaitingLogin:
			if len(data) < 10 {
				return true
			}
			s.mu.Lock()
			s.AuthStage = authWaitingAuthorisation
			s.mu.Unlock()
			g.sendDMRAuthorisation(s, data[6:10])
		case authWaitingAuthorisation:
			s.mu.Lock()
			s.AuthStage = authWaitingConfig
			s.mu.Unlock()
			g.sendDMRConfig(s)
		case authWaitingConfig:
			if options == "" {
				g.markDMRConnected(s)
			} else {
				s.mu.Lock()
				s.AuthStage = authWaitingOptions
				s.mu.Unlock()
				g.sendDMROptions(s)
			}
		case authWaitingOptions:
			g.markDMRConnected(s)
		}
		return true
	}

	if len(data) >= 6 && string(data[:6]) == "MSTNAK" {
		s.mu.Lock()
		network := s.Target
		s.LinkActive = false
		s.AuthStage = authDisconnected
		s.LastRejected = time.Now()
		s.UserPassword = ""
		s.MasterPassword = ""
		s.AuthPassword = ""
		s.mu.Unlock()
		fmt.Printf("[NET] Node %d login rejected by %s\n", s.ID, network)
		g.sendNetworkStatus(s, "rejected", "Master rejected the DMR ID or password")
		g.updateBridgeStatus()
		return true
	}

	if len(data) >= 7 && string(data[:7]) == "MSTPONG" {
		s.mu.Lock()
		s.LastNetwork = time.Now()
		s.mu.Unlock()
		return true
	}
	if len(data) >= 5 && string(data[:5]) == "MSTCL" {
		g.disconnectNetwork(s, "Master closed the connection")
		return true
	}
	return len(data) >= 4 && (string(data[:4]) == "RPTP" || string(data[:4]) == "DMRB")
}

func (g *Gateway) maintainDMRConnection(s *UserSession) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		s.mu.RLock()
		active := s.LinkActive && s.Mode == "DMR"
		stage := s.AuthStage
		lastNetwork := s.LastNetwork
		lastControl := s.LastControl
		repeaterID := s.RepeaterID
		s.mu.RUnlock()
		if !active {
			continue
		}
		if stage == authRunning {
			if time.Since(lastNetwork) > 60*time.Second {
				g.sendNetworkStatus(s, "connecting", "Master timed out; reconnecting")
				g.beginDMRLogin(s)
				continue
			}
			if time.Since(lastControl) > 10*time.Second {
				packet := append([]byte("RPTPING"), writeUint32BE(repeaterID)...)
				_ = g.writeNetworkPacket(s, packet)
			}
		} else if stage != authDisconnected && time.Since(lastControl) > 10*time.Second {
			g.beginDMRLogin(s)
		}
	}
}

func (g *Gateway) runUDPListener(s *UserSession) {
	addr, _ := net.ResolveUDPAddr("udp", fmt.Sprintf(":%d", s.Port))
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		fmt.Printf("[NET] Node %d UDP listener failed: %v\n", s.ID, err)
		return
	}
	defer conn.Close()
	s.mu.Lock()
	s.Conn = conn
	s.mu.Unlock()
	go g.maintainDMRConnection(s)

	// Network control, traffic metadata and bridge forwarding. Browser audio is
	// deliberately unavailable; standards-compliant managed services carry voice.
	for {
		bufPtr := udpPool.Get().(*[]byte)
		buf := *bufPtr

		conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, remoteAddr, err := conn.ReadFromUDP(buf)

		if err == nil {
			s.mu.RLock()
			mode := s.Mode
			s.mu.RUnlock()
			if mode == "DMR" && g.handleDMRControl(s, buf[:n], remoteAddr) {
				udpPool.Put(bufPtr)
				continue
			}
		}

		if err == nil && n > 10 {
			// Parse protocol frame
			var sourceID uint32
			var dmrMeta DMRTrafficMeta

			s.mu.RLock()
			mode := s.Mode
			expected := s.RemoteAddr
			s.mu.RUnlock()
			if mode == "DMR" && (expected == nil || remoteAddr == nil || !expected.IP.Equal(remoteAddr.IP) || expected.Port != remoteAddr.Port) {
				udpPool.Put(bufPtr)
				continue
			}

			if mode == "DMR" {
				sourceID = parseDMRSource(buf[:n])
				if sourceID > 0 && !g.registeredDMRID(sourceID) {
					g.reportRejectedDMR(sourceID)
					udpPool.Put(bufPtr)
					continue
				}
				dmrMeta = parseDMRTrafficMeta(buf[:n])
				s.mu.RLock()
				selectedTG := s.TG
				s.mu.RUnlock()
				// Homebrew masters may send traffic for talkgroups other than the
				// one selected by this session. Do not play, log, or bridge it.
				if selectedTG > 0 && dmrMeta.DestinationID > 0 && dmrMeta.DestinationID != selectedTG {
					udpPool.Put(bufPtr)
					continue
				}
				g.forwardBridgeFrame(s, buf[:n])
			}

			// Traffic logging is independent of browser audio decode.
			if sourceID > 0 {
				s.mu.RLock()
				selectedTarget := s.Target
				s.mu.RUnlock()
				g.pushTrafficWS(s.ID, mode, selectedTarget, sourceID, "", dmrMeta)
			}

			_ = remoteAddr
		}
		udpPool.Put(bufPtr)
	}
}

// ============================================================================
// DV30 HARDWARE VOCODER CLIENT
// ============================================================================

var dv30HardwareSlots sync.Map // endpoint string -> chan struct{}
var dv30HardwareFrames atomic.Uint64
var dv30HardwareFailures atomic.Uint64
var dv30TargetCursor atomic.Uint64

// Includes the WAN round trip and bounded serial service time. This is a
// maximum wait, not a playout delay: a completed frame returns immediately.
const dv30ExchangeTimeout = 100 * time.Millisecond

func vocoderMode(session *UserSession) string {
	if !session.UseHWVocoder.Load() {
		return "disabled"
	}
	return "hardware"
}

func sessionVocoderTargets(session *UserSession) []*net.UDPAddr {
	count := int(session.DV30Count.Load())
	primary, _ := session.DV30Addr.Load().(*net.UDPAddr)
	secondary, _ := session.DV30Addr2.Load().(*net.UDPAddr)
	targets := make([]*net.UDPAddr, 0, 2)
	if primary != nil {
		targets = append(targets, primary)
	}
	if count > 1 && secondary != nil && (primary == nil || secondary.String() != primary.String()) {
		targets = append(targets, secondary)
	}
	return targets
}

func orderedVocoderTargets(targets []*net.UDPAddr) []*net.UDPAddr {
	if len(targets) < 2 {
		return targets
	}
	start := int(dv30TargetCursor.Add(1)-1) % len(targets)
	ordered := make([]*net.UDPAddr, 0, len(targets))
	ordered = append(ordered, targets[start:]...)
	ordered = append(ordered, targets[:start]...)
	return ordered
}

func acquireVocoderTarget(target *net.UDPAddr) (func(), bool) {
	value, _ := dv30HardwareSlots.LoadOrStore(target.String(), make(chan struct{}, 4))
	slot := value.(chan struct{})
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, true
	default:
		return nil, false
	}
}

// Every local cross-mode converter uses the same bounded endpoint slots. With
// two configured devices, frames are spread across both. The total hardware
// attempt is capped to one shared deadline and never falls back to fake AMBE.
func encodeVocoderFrame(pcm []byte, targets []*net.UDPAddr) []byte {
	deadline := time.Now().Add(dv30ExchangeTimeout)
	for _, target := range orderedVocoderTargets(targets) {
		release, acquired := acquireVocoderTarget(target)
		if !acquired {
			continue
		}
		encoded, ok := encodeDV30HardwareUntil(pcm, target, deadline)
		release()
		if ok {
			dv30HardwareFrames.Add(1)
			return encoded
		}
	}
	dv30HardwareFailures.Add(1)
	return nil
}

func decodeVocoderFrame(ambe []byte, targets []*net.UDPAddr) []byte {
	// MMDVM inserts this exact standard DMR silence frame during concealment.
	// Preserve its 20 ms duration without queueing a needless USB transaction.
	// Do not classify arbitrary quiet speech or other codec frames as silence.
	if bytes.Equal(ambe, []byte{0xb9, 0xe8, 0x81, 0x52, 0x61, 0x73, 0x00, 0x2a, 0x6b}) {
		return make([]byte, 320)
	}
	deadline := time.Now().Add(dv30ExchangeTimeout)
	for _, target := range orderedVocoderTargets(targets) {
		release, acquired := acquireVocoderTarget(target)
		if !acquired {
			continue
		}
		decoded, ok := decodeDV30HardwareUntil(ambe, target, deadline)
		release()
		if ok {
			dv30HardwareFrames.Add(1)
			return decoded
		}
	}
	dv30HardwareFailures.Add(1)
	return nil
}

func (g *Gateway) runLocalVocoderBroker(address string) {
	local, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		fmt.Printf("[VOC] Local broker address failed: %v\n", err)
		return
	}
	conn, err := net.ListenUDP("udp", local)
	if err != nil {
		fmt.Printf("[VOC] Local broker listener failed: %v\n", err)
		return
	}
	defer conn.Close()
	_ = conn.SetReadBuffer(1 << 20)
	_ = conn.SetWriteBuffer(1 << 20)
	fmt.Printf("[VOC] Shared hardware broker listening on udp://%s\n", address)
	type brokerJob struct {
		request []byte
		peer    *net.UDPAddr
	}
	jobs := make(chan brokerJob, 16)
	for worker := 0; worker < 4; worker++ {
		go func() {
			for job := range jobs {
				_, _ = conn.WriteToUDP(g.handleLocalVocoderRequest(job.request), job.peer)
			}
		}()
	}
	buffer := make([]byte, 2048)
	for {
		n, peer, readErr := conn.ReadFromUDP(buffer)
		if readErr != nil || peer == nil || n < 1 {
			continue
		}
		job := brokerJob{request: append([]byte(nil), buffer[:n]...), peer: peer}
		select {
		case jobs <- job:
		default:
			channel := byte(0)
			if n > 1 {
				channel = buffer[1]
			}
			_, _ = conn.WriteToUDP([]byte{0x7f, channel}, peer)
		}
	}
}

func (g *Gateway) handleLocalVocoderRequest(request []byte) []byte {
	var response []byte
	session := g.sessions[0]
	targets := sessionVocoderTargets(session)
	useHardware := session.UseHWVocoder.Load() && len(targets) > 0
	switch {
	case len(request) == 322 && request[0] == 0x61:
		if !useHardware {
			return []byte{0x7f, request[1]}
		}
		encoded := encodeVocoderFrame(request[2:], targets)
		if len(encoded) != 9 {
			return []byte{0x7f, request[1]}
		}
		response = append([]byte{0x62, request[1]}, encoded...)
	case len(request) == 11 && request[0] == 0x63:
		if !useHardware {
			return []byte{0x7f, request[1]}
		}
		decoded := decodeVocoderFrame(request[2:], targets)
		if len(decoded) != 320 {
			return []byte{0x7f, request[1]}
		}
		response = append([]byte{0x64, request[1]}, decoded...)
	case len(request) > 0 && request[0] == 0x70:
		health, _ := json.Marshal(map[string]any{
			"status": "ok", "product": "DVHub hardware broker", "version": "2.1",
			"encoded": dv30HardwareFrames.Load(), "decoded": dv30HardwareFrames.Load(),
			"errors": dv30HardwareFailures.Load(), "hardware_devices": len(targets), "software_fallbacks": 0,
		})
		response = append([]byte{0x71}, health...)
	default:
		channel := byte(0)
		if len(request) > 1 {
			channel = request[1]
		}
		response = []byte{0x7f, channel}
	}
	return response
}

func parseDV30Address(value string) *net.UDPAddr {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if parsed, err := url.Parse(value); err == nil && parsed.Host != "" {
		value = parsed.Host
	}
	if _, _, err := net.SplitHostPort(value); err != nil && !strings.Contains(value, ":") {
		value = net.JoinHostPort(value, "2468")
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return nil
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return nil
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(parsedPort)))
	if err != nil {
		return nil
	}
	return addr
}

func configuredVocoderTargets() []string {
	data, err := os.ReadFile(vocoderTargetsPath)
	if err != nil {
		return nil
	}
	var targets []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(line); err != nil {
			line = net.JoinHostPort(line, "2468")
		}
		targets = append(targets, strings.ToLower(line))
	}
	return targets
}

func defaultVocoderTarget() *net.UDPAddr {
	for _, target := range configuredVocoderTargets() {
		if parsed := parseDV30Address(target); parsed != nil {
			return parsed
		}
	}
	return nil
}

func allowedVocoderAddress(value string) (*net.UDPAddr, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	if parsed, err := url.Parse(value); err == nil && parsed.Host != "" {
		value = parsed.Host
	}
	if _, _, err := net.SplitHostPort(value); err != nil {
		value = net.JoinHostPort(value, "2468")
	}
	normalized := strings.ToLower(value)
	for _, allowed := range configuredVocoderTargets() {
		if normalized == allowed {
			parsed := parseDV30Address(value)
			return parsed, parsed != nil
		}
	}
	return nil, false
}

func safeVocoderAddress(addr *net.UDPAddr) string {
	if addr == nil {
		return "not-set"
	}
	return addr.String()
}

var (
	dv30Sockets     chan *net.UDPConn
	dv30SocketsOnce sync.Once
)

func acquireDV30Socket() *net.UDPConn {
	dv30SocketsOnce.Do(func() {
		dv30Sockets = make(chan *net.UDPConn, 4)
		for i := 0; i < cap(dv30Sockets); i++ {
			conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
			if err == nil {
				_ = conn.SetReadBuffer(1 << 20)
				_ = conn.SetWriteBuffer(1 << 20)
				dv30Sockets <- conn
			}
		}
	})
	select {
	case conn := <-dv30Sockets:
		return conn
	default:
		return nil
	}
}

var dv30RequestID atomic.Uint32

func nextDV30Channel() byte {
	return byte(dv30RequestID.Add(1))
}

func exchangeDV30(request []byte, target *net.UDPAddr, replyOpcode, channel byte, minimumSize int, deadline time.Time) []byte {
	started := time.Now()
	success := false
	defer func() { dv30MediaQuality.observe(time.Since(started), success) }()
	if time.Until(deadline) <= 0 {
		return nil
	}
	conn := acquireDV30Socket()
	if conn == nil {
		return nil
	}
	defer func() { dv30Sockets <- conn }()
	// A request that exceeded its deadline can leave a late datagram on a
	// pooled socket. Drain it before assigning that socket to a new channel.
	conn.SetReadDeadline(time.Now())
	stale := make([]byte, 512)
	for {
		if _, _, err := conn.ReadFromUDP(stale); err != nil {
			break
		}
	}
	if _, err := conn.WriteToUDP(request, target); err != nil {
		return nil
	}
	conn.SetReadDeadline(deadline)
	resp := make([]byte, 512)
	for {
		n, peer, err := conn.ReadFromUDP(resp)
		if err != nil {
			return nil
		}
		if peer != nil && peer.IP.Equal(target.IP) && peer.Port == target.Port && n >= minimumSize && resp[0] == replyOpcode && resp[1] == channel {
			success = true
			return resp[:n]
		}
		conn.SetReadDeadline(deadline)
	}
}

func encodeDV30(pcm []byte, target *net.UDPAddr, _ int) []byte {
	if encoded, ok := encodeDV30Hardware(pcm, target); ok {
		return encoded
	}
	return nil
}

func encodeDV30Hardware(pcm []byte, target *net.UDPAddr) ([]byte, bool) {
	return encodeDV30HardwareUntil(pcm, target, time.Now().Add(dv30ExchangeTimeout))
}

func encodeDV30HardwareUntil(pcm []byte, target *net.UDPAddr, deadline time.Time) ([]byte, bool) {
	if len(pcm) != 320 {
		return nil, false
	}
	channel := nextDV30Channel()
	request := make([]byte, 2+len(pcm))
	request[0], request[1] = 0x61, channel
	copy(request[2:], pcm)
	if response := exchangeDV30(request, target, 0x62, channel, 11, deadline); response != nil {
		return append([]byte(nil), response[2:11]...), true
	}
	return nil, false
}

func decodeDV30(ambe []byte, target *net.UDPAddr, _ int) []byte {
	if decoded, ok := decodeDV30Hardware(ambe, target); ok {
		return decoded
	}
	return nil
}

func decodeDV30Hardware(ambe []byte, target *net.UDPAddr) ([]byte, bool) {
	return decodeDV30HardwareUntil(ambe, target, time.Now().Add(dv30ExchangeTimeout))
}

func decodeDV30HardwareUntil(ambe []byte, target *net.UDPAddr, deadline time.Time) ([]byte, bool) {
	if len(ambe) != 9 {
		return nil, false
	}
	channel := nextDV30Channel()
	request := make([]byte, 2+len(ambe))
	request[0], request[1] = 0x63, channel
	copy(request[2:], ambe)
	if response := exchangeDV30(request, target, 0x64, channel, 322, deadline); response != nil {
		return append([]byte(nil), response[2:322]...), true
	}
	return nil, false
}

// ============================================================================
// DMR PROTOCOL FRAMER (ETSI TS 102 361)
// ============================================================================

func parseDMRSource(data []byte) uint32 {
	if len(data) < 55 || string(data[:4]) != "DMRD" {
		return 0
	}
	return uint32(data[5])<<16 | uint32(data[6])<<8 | uint32(data[7])
}

func parseDMRTrafficMeta(data []byte) DMRTrafficMeta {
	if len(data) < 53 || string(data[:4]) != "DMRD" {
		return DMRTrafficMeta{}
	}
	flags := data[15]
	meta := DMRTrafficMeta{
		DestinationID: uint32(data[8])<<16 | uint32(data[9])<<8 | uint32(data[10]),
		RepeaterID:    binary.BigEndian.Uint32(data[11:15]),
		StreamID:      binary.BigEndian.Uint32(data[16:20]),
		Sequence:      data[4],
		Slot:          1,
		CallType:      "group",
		FrameType:     "voice",
	}
	if flags&0x80 != 0 {
		meta.Slot = 2
	}
	if flags&0x40 != 0 {
		meta.CallType = "private"
	}
	switch (flags >> 4) & 0x03 {
	case 1:
		meta.FrameType = "voice sync"
	case 2:
		meta.FrameType = "data sync"
	}
	// BER/RSSI are optional Homebrew extensions. A zero byte is treated as
	// unavailable because network masters commonly pad absent metrics with 0.
	if len(data) >= 55 {
		if data[53] > 0 && data[53] <= 100 {
			meta.BER, meta.BERAvailable = int(data[53]), true
		}
		if data[54] > 0 {
			meta.RSSI, meta.RSSIAvailable = -int(data[54]), true
		}
	}
	return meta
}

// ============================================================================
// NETWORK TARGET RESOLUTION
// ============================================================================

func resolveNetworkTarget(target string) *net.UDPAddr {
	addrStr, exists := dmrNetworkTargets[target]
	if !exists {
		addrStr = target // Direct IP:Port
	}

	addr, err := net.ResolveUDPAddr("udp", addrStr)
	if err != nil {
		return nil
	}
	return addr
}

// ============================================================================
// TRAFFIC LOGGING
// ============================================================================

func (g *Gateway) pushTrafficWS(nodeID int, mode, network string, sourceID uint32, sourceName string, meta DMRTrafficMeta) {
	dmrMediaQuality.observe(fmt.Sprintf("node-%d/%s", nodeID, network), meta)
	now := time.Now()
	trafficKey := fmt.Sprintf("%d/%s/%d/%d", nodeID, network, sourceID, meta.StreamID)
	if !g.allowTrafficBroadcast(trafficKey, now) {
		return
	}
	g.dbMutex.RLock()
	info, exists := g.idDB[sourceID]
	g.dbMutex.RUnlock()

	callsign := fmt.Sprintf("%d", sourceID)
	if exists && info.Callsign != "" {
		callsign = info.Callsign
	} else if sourceName != "" {
		callsign = sourceName
	}
	locationParts := make([]string, 0, 3)
	for _, part := range []string{info.City, info.State, info.Country} {
		if part != "" && (len(locationParts) == 0 || !strings.EqualFold(locationParts[len(locationParts)-1], part)) {
			locationParts = append(locationParts, part)
		}
	}
	target := ""
	if meta.DestinationID > 0 {
		target = fmt.Sprintf("%s %d", strings.ToUpper(meta.CallType), meta.DestinationID)
	}

	timestamp := time.Now().UTC()
	data := map[string]any{
		"date":           timestamp.Format("2006-01-02"),
		"timestamp":      timestamp.Format(time.RFC3339),
		"time":           timestamp.Format("15:04:05"),
		"node":           nodeID,
		"mode":           mode,
		"raw_id":         sourceID,
		"id":             sourceID,
		"callsign":       callsign,
		"arrival":        network,
		"name":           info.Name,
		"city":           info.City,
		"state":          info.State,
		"country":        info.Country,
		"location":       strings.Join(locationParts, ", "),
		"network":        network,
		"target":         target,
		"slot":           meta.Slot,
		"call_type":      meta.CallType,
		"frame_type":     meta.FrameType,
		"stream_id":      meta.StreamID,
		"sequence":       meta.Sequence,
		"repeater_id":    meta.RepeaterID,
		"ber":            meta.BER,
		"ber_available":  meta.BERAvailable,
		"rssi":           meta.RSSI,
		"rssi_available": meta.RSSIAvailable,
	}
	// A master may stamp the receiving connection's ID onto routed packets.
	// Retain the raw field but never present our own login as the RF origin.
	data["origin_status"] = "unverified"
	if meta.RepeaterID == 0 {
		data["origin_status"] = "unknown"
	} else {
		for _, session := range g.sessions {
			if session == nil {
				continue
			}
			session.mu.RLock()
			ownID := session.RepeaterID
			session.mu.RUnlock()
			if ownID != 0 && ownID == meta.RepeaterID {
				data["origin_status"] = "receiving_connection"
				break
			}
		}
	}
	g.recordTrafficHistory(trafficKey, data)
	msg, _ := json.Marshal(map[string]any{"type": "traffic", "data": data})
	g.broadcastText(msg)
}

func (g *Gateway) recordTrafficHistory(key string, data map[string]any) {
	g.trafficMu.Lock()
	defer g.trafficMu.Unlock()
	defer g.requestTrafficHistorySave()
	for index := range g.trafficHistory {
		if g.trafficHistory[index].key == key {
			g.trafficHistory[index].data = data
			return
		}
	}
	g.trafficHistory = append([]trafficHistoryEntry{{key: key, data: data}}, g.trafficHistory...)
	if len(g.trafficHistory) > 50 {
		g.trafficHistory = g.trafficHistory[:50]
	}
}

func (g *Gateway) trafficHistorySnapshot() []map[string]any {
	g.trafficMu.Lock()
	defer g.trafficMu.Unlock()
	result := make([]map[string]any, 0, len(g.trafficHistory))
	for _, entry := range g.trafficHistory {
		copyOfData := make(map[string]any, len(entry.data))
		for key, value := range entry.data {
			copyOfData[key] = value
		}
		result = append(result, copyOfData)
	}
	return result
}

func (g *Gateway) allowTrafficBroadcast(key string, now time.Time) bool {
	g.trafficMu.Lock()
	defer g.trafficMu.Unlock()
	if g.trafficLast == nil {
		g.trafficLast = make(map[string]time.Time)
	}
	if last, exists := g.trafficLast[key]; exists && now.Sub(last) < time.Second {
		return false
	}
	g.trafficLast[key] = now
	if len(g.trafficLast) > 512 {
		cutoff := now.Add(-5 * time.Minute)
		for candidate, seenAt := range g.trafficLast {
			if seenAt.Before(cutoff) {
				delete(g.trafficLast, candidate)
			}
		}
	}
	return true
}

// ============================================================================
// REGISTRY MANAGEMENT
// ============================================================================

func (g *Gateway) updateRegistriesDaily() {
	g.downloadFile("https://radioid.net/static/dmrid.dat", "/var/lib/dvgateway/dmrid.dat")
	g.downloadFile("https://database.radioid.net/static/user.csv", "/var/lib/dvgateway/radioid-users.csv")
	g.downloadFile("https://www.pistar.uk/downloads/DMR_Hosts.txt", "/var/lib/dvgateway/DMR_Hosts.txt")
	g.downloadFile("https://www.pistar.uk/downloads/XLXHosts.txt", "/var/lib/dvgateway/XLXHosts.txt")
	g.loadLocalDBAsync()

	for {
		time.Sleep(24 * time.Hour)
		g.downloadFile("https://radioid.net/static/dmrid.dat", "/var/lib/dvgateway/dmrid.dat")
		g.downloadFile("https://database.radioid.net/static/user.csv", "/var/lib/dvgateway/radioid-users.csv")
		g.downloadFile("https://www.pistar.uk/downloads/DMR_Hosts.txt", "/var/lib/dvgateway/DMR_Hosts.txt")
		g.downloadFile("https://www.pistar.uk/downloads/XLXHosts.txt", "/var/lib/dvgateway/XLXHosts.txt")
		g.loadLocalDBAsync()
	}
}

func (g *Gateway) updateYSFRegistryHourly() {
	g.downloadYSFRegistry()
	ticker := time.NewTicker(65 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		g.downloadYSFRegistry()
	}
}

var ysfIDPattern = regexp.MustCompile(`^[0-9]{5}$`)

func writeAtomicFile(dest string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create destination directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return err
	}
	return nil
}

// downloadYSFRegistry prefers DVRef's authenticated v2 directory API, falls
// back to the RefCheck.Radio hostfile API, then uses Pi-Star as a final public
// fallback. Credentials remain server-side and are never exposed to browsers.
func (g *Gateway) downloadYSFRegistry() {
	type reflectorRecord struct {
		Designator  string `json:"designator"`
		Name        string `json:"name"`
		Description string `json:"description"`
		DNS         string `json:"dns"`
		IPv4        string `json:"ipv4"`
		Port        int    `json:"port"`
	}
	writeRegistry := func(reflectors []reflectorRecord, headers []string, source string) bool {
		if len(reflectors) < 100 {
			return false
		}
		sort.Slice(reflectors, func(i, j int) bool { return reflectors[i].Designator < reflectors[j].Designator })
		var output strings.Builder
		for _, header := range headers {
			header = strings.TrimSpace(strings.ReplaceAll(header, "\n", " "))
			if header != "" {
				fmt.Fprintf(&output, "# %s\n", header)
			}
		}
		for _, reflector := range reflectors {
			host := strings.TrimSpace(reflector.DNS)
			if host == "" {
				host = strings.TrimSpace(reflector.IPv4)
			}
			if host == "" || reflector.Port < 1 || reflector.Port > 65535 {
				continue
			}
			fmt.Fprintf(&output, "%s;%s;%s;%s;%d;000;\n", reflector.Designator, reflector.Name, reflector.Description, host, reflector.Port)
		}
		if writeAtomicFile("/var/lib/dvgateway/YSF_Hosts.txt", []byte(output.String()), 0644) != nil {
			return false
		}
		_ = writeAtomicFile("/var/lib/dvgateway/YSF_Hosts.source", []byte(source+"\n"), 0644)
		return true
	}
	attemptDue := func(path string) bool {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < 65*time.Minute {
			return false
		}
		_ = writeAtomicFile(path, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644)
		return true
	}
	client := &http.Client{Timeout: 30 * time.Second}

	if tokenBytes, err := os.ReadFile(dvrefTokenPath); err == nil {
		token := strings.TrimSpace(string(tokenBytes))
		if token != "" {
			if !attemptDue("/var/lib/dvgateway/YSF_Hosts.dvref.last_attempt") {
				return
			}
			const dvrefFetchScript = `import sys, urllib.request
token = open(sys.argv[1], encoding="utf-8").read().strip()
request = urllib.request.Request(
    "https://dvref.com/api/v2/ysf/reflectors/",
    headers={
        "Authorization": "Token " + token,
        "User-Agent": "DVHub-Gateway/2.0 (" + sys.argv[2] + "; " + sys.argv[3] + ")",
        "X-DVRef-Callsign": sys.argv[2],
        "X-DVRef-Contact": sys.argv[4],
    },
)
with urllib.request.urlopen(request, timeout=30) as response:
    sys.stdout.buffer.write(response.read(16777217))
`
			if body, requestErr := exec.Command("/usr/bin/python3", "-c", dvrefFetchScript, dvrefTokenPath, appConfig.OperatorCallsign, appConfig.PublicURL, appConfig.Contact).Output(); requestErr == nil {
				var payload struct {
					GeneratedAt string `json:"generated_at"`
					Metadata    struct {
						License struct {
							Name   string `json:"name"`
							SPDXID string `json:"spdx_id"`
							URL    string `json:"url"`
						} `json:"license"`
						Attribution string `json:"attribution"`
						AUPURL      string `json:"aup_url"`
					} `json:"_dvref_metadata"`
					Data struct {
						Reflectors []reflectorRecord `json:"reflectors"`
					} `json:"data"`
				}
				var decodeErr error
				if len(body) > 16<<20 {
					decodeErr = fmt.Errorf("response exceeds 16 MiB")
				} else {
					decodeErr = json.Unmarshal(body, &payload)
				}
				fmt.Printf("[REG] DVRef YSF records=%d decode=%v\n", len(payload.Data.Reflectors), decodeErr)
				if decodeErr == nil && writeRegistry(payload.Data.Reflectors, []string{
					"DVRef API v2: https://dvref.com/api/v2/",
					payload.Metadata.Attribution,
					"License: " + payload.Metadata.License.Name + " (" + payload.Metadata.License.SPDXID + ") " + payload.Metadata.License.URL,
					"AUP: " + payload.Metadata.AUPURL,
					"Generated: " + payload.GeneratedAt,
				}, "DVRef API v2") {
					return
				}
			} else {
				fmt.Printf("[REG] DVRef YSF request failed: %v\n", requestErr)
			}
		}
	}

	if tokenBytes, err := os.ReadFile(refCheckTokenPath); err == nil {
		token := strings.TrimSpace(string(tokenBytes))
		if token != "" && attemptDue("/var/lib/dvgateway/YSF_Hosts.refcheck.last_attempt") {
			req, _ := http.NewRequest(http.MethodGet, "https://refcheck.radio/api/hostfile-gate/fetch/json/ysf/", nil)
			req.Header.Set("Authorization", "Token "+token)
			req.Header.Set("User-Agent", fmt.Sprintf("DVHub-Gateway/2.0 (%s; %s)", appConfig.OperatorCallsign, appConfig.PublicURL))
			if resp, requestErr := client.Do(req); requestErr == nil {
				var payload struct {
					Metadata struct {
						Generated string `json:"generated"`
						License   string `json:"license"`
					} `json:"_refcheck_metadata"`
					Reflectors []reflectorRecord `json:"reflectors"`
				}
				decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&payload)
				resp.Body.Close()
				fmt.Printf("[REG] RefCheck YSF status=%d records=%d decode=%v\n", resp.StatusCode, len(payload.Reflectors), decodeErr)
				if resp.StatusCode == http.StatusOK && decodeErr == nil && writeRegistry(payload.Reflectors, []string{
					"RefCheck.Radio hostfile feed: https://hostfiles.refcheck.radio/",
					payload.Metadata.License,
					"Generated: " + payload.Metadata.Generated,
				}, "RefCheck.Radio API (DVRef data)") {
					return
				}
			} else {
				fmt.Printf("[REG] RefCheck YSF request failed: %v\n", requestErr)
			}
		}
	}

	g.downloadFile("https://www.pistar.uk/downloads/YSF_Hosts.txt", "/var/lib/dvgateway/YSF_Hosts.txt")
	_ = writeAtomicFile("/var/lib/dvgateway/YSF_Hosts.source", []byte("Pi-Star fallback (DVRef and RefCheck unavailable)\n"), 0644)
}

func (g *Gateway) downloadFile(url, dest string) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "DVHub-Gateway/2.0 (2E0LXY; amateur radio gateway)")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	defer resp.Body.Close()

	if err := os.MkdirAll("/var/lib/dvgateway", 0755); err != nil {
		fmt.Printf("[REG] create registry directory: %v\n", err)
		return
	}
	tmpDest := dest + ".tmp"

	out, err := os.Create(tmpDest)
	if err == nil {
		io.Copy(out, resp.Body)
		out.Close()
		os.Rename(tmpDest, dest)
	}
}

func parseYSFInfo() (id, name, description string) {
	data, err := os.ReadFile(ysfConfigPath)
	if err != nil {
		return "", ysfNetworkName, ysfDescription
	}
	inInfo := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inInfo = line == "[Info]"
			continue
		}
		if !inInfo {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		switch strings.TrimSpace(parts[0]) {
		case "Id":
			id = strings.TrimSpace(parts[1])
		case "Name":
			name = strings.TrimSpace(parts[1])
		case "Description":
			description = strings.TrimSpace(parts[1])
		}
	}
	return
}

func derivedYSFID(name string) string {
	padded := []byte(fmt.Sprintf("%-16.16s", name))
	var hash uint32
	for _, value := range padded {
		hash += uint32(value)
		hash += hash << 10
		hash ^= hash >> 6
	}
	hash += hash << 3
	hash ^= hash >> 11
	hash += hash << 15
	return fmt.Sprintf("%05d", hash%100000)
}

func ysfRegistrySource() string {
	data, err := os.ReadFile("/var/lib/dvgateway/YSF_Hosts.source")
	if err != nil {
		return "Pi-Star fallback"
	}
	return strings.TrimSpace(string(data))
}

func currentYSFIdentity() YSFIdentity {
	id, name, description := parseYSFInfo()
	suggested := id
	if suggested == "" {
		suggested = derivedYSFID(name)
	}
	_, lockErr := os.Stat(ysfIdentityLockPath)
	_, tokenErr := os.Stat(dvrefTokenPath)
	locked := lockErr == nil && regexp.MustCompile(`^[0-9]{5}$`).MatchString(id)
	registrationData, registrationErr := os.ReadFile(ysfDVRefRegisteredPath)
	registered := locked && registrationErr == nil && strings.TrimSpace(string(registrationData)) == id
	return YSFIdentity{
		ID: id, SuggestedID: suggested, Name: name, Description: description,
		Host: appConfig.PublicHost, Port: 42000, Country: "GB", Locked: locked,
		DVRefReady: locked, DVRefRegistered: registered, RegistrySource: ysfRegistrySource(),
		APITokenConfigured: tokenErr == nil, PublicDashboardPath: "/ysf-status.html",
	}
}

func ysfIDAlreadyListed(id string) bool {
	data, err := os.ReadFile("/var/lib/dvgateway/YSF_Hosts.txt")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), ";", 2)
		if len(fields) > 0 && fields[0] == id {
			return true
		}
	}
	return false
}

func (g *Gateway) handleYSFIdentity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		json.NewEncoder(w).Encode(currentYSFIdentity())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}
	if currentYSFIdentity().Locked {
		http.Error(w, `{"error":"Reflector identity is permanently locked"}`, http.StatusConflict)
		return
	}
	var request struct {
		ID string `json:"id"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request) != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	if !ysfIDPattern.MatchString(request.ID) || request.ID <= "00005" || request.ID == "99999" {
		http.Error(w, `{"error":"Choose five digits; 00000-00005 and 99999 are reserved"}`, http.StatusBadRequest)
		return
	}
	if ysfIDAlreadyListed(request.ID) {
		http.Error(w, `{"error":"That number appears in the current YSF registry"}`, http.StatusConflict)
		return
	}
	cmd := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-set-ysf-identity", request.ID, ysfNetworkName, ysfDescription)
	if output, err := cmd.CombinedOutput(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, strings.TrimSpace(string(output))), http.StatusInternalServerError)
		return
	}
	time.Sleep(300 * time.Millisecond)
	json.NewEncoder(w).Encode(currentYSFIdentity())
}

func (g *Gateway) handleYSFHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "text/plain")
	http.ServeFile(w, r, "/var/lib/dvgateway/YSF_Hosts.txt")
}

func (g *Gateway) handleDMRHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	http.ServeFile(w, r, "/var/lib/dvgateway/DMR_Hosts.txt")
}

func (g *Gateway) handleXLXHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	http.ServeFile(w, r, "/var/lib/dvgateway/XLXHosts.txt")
}

func (g *Gateway) handleYSFControl(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	status := func() string {
		if err := exec.Command("/usr/bin/systemctl", "is-active", "--quiet", "ysfreflector.service").Run(); err == nil {
			return "running"
		}
		return "stopped"
	}

	if r.Method == http.MethodGet {
		json.NewEncoder(w).Encode(map[string]string{"status": status(), "host": appConfig.PublicHost, "port": "42000"})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}
	var request struct {
		Action string `json:"action"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&request) != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	if request.Action != "start" && request.Action != "stop" && request.Action != "restart" {
		http.Error(w, `{"error":"Invalid action"}`, http.StatusBadRequest)
		return
	}
	command := exec.Command("/usr/bin/sudo", "-n", "/usr/bin/systemctl", request.Action, "ysfreflector.service")
	if output, err := command.CombinedOutput(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, strings.TrimSpace(string(output))), http.StatusInternalServerError)
		return
	}
	if request.Action != "stop" {
		time.Sleep(250 * time.Millisecond)
	}
	json.NewEncoder(w).Encode(map[string]string{"status": status(), "action": request.Action})
}

func serviceActive(name string) bool {
	return exec.Command("/usr/bin/systemctl", "is-active", "--quiet", name).Run() == nil
}

func dvxBridgeHealthy() bool {
	client := &http.Client{Timeout: 750 * time.Millisecond}
	response, err := client.Get("http://127.0.0.1:9180/healthz")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode == http.StatusOK
}

var modeServices = map[string]map[string]string{
	"ysf":   {"reflector": "ysfreflector.service", "bridge": "ysf2dmr.service"},
	"nxdn":  {"reflector": "nxdnreflector.service", "bridge": "nxdn2dmr.service"},
	"p25":   {"reflector": "p25reflector.service", "bridge": "p252dmr.service"},
	"m17":   {"reflector": "mrefd.service", "bridge": "usrp2m17.service"},
	"dstar": {"reflector": "xlxd.service", "bridge": "dvxbridge.service"},
}

func (g *Gateway) handleModeControl(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	status := func() map[string]any {
		result := make(map[string]any, len(modeServices))
		for mode, components := range modeServices {
			values := make(map[string]bool, len(components))
			for component, unit := range components {
				values[component] = serviceActive(unit)
			}
			result[mode] = values
		}
		return result
	}
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]any{"modes": status()})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}
	var request struct {
		Mode      string `json:"mode"`
		Component string `json:"component"`
		Action    string `json:"action"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request) != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	request.Mode = strings.ToLower(strings.TrimSpace(request.Mode))
	request.Component = strings.ToLower(strings.TrimSpace(request.Component))
	if request.Action != "start" && request.Action != "stop" && request.Action != "restart" {
		http.Error(w, `{"error":"Unsupported service action"}`, http.StatusBadRequest)
		return
	}
	components, ok := modeServices[request.Mode]
	if !ok {
		http.Error(w, `{"error":"Unsupported mode"}`, http.StatusBadRequest)
		return
	}
	unit, ok := components[request.Component]
	if !ok {
		http.Error(w, `{"error":"Unsupported component"}`, http.StatusBadRequest)
		return
	}
	command := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-service-control", request.Action, unit)
	if output, err := command.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = "Service control failed"
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, message), http.StatusInternalServerError)
		return
	}
	time.Sleep(250 * time.Millisecond)
	_ = json.NewEncoder(w).Encode(map[string]any{"mode": request.Mode, "component": request.Component, "action": request.Action, "active": serviceActive(unit), "modes": status()})
}

func (config YorkshireConferenceConfig) ysfEnabled() bool {
	return config.YSFEnabled == nil || *config.YSFEnabled
}

func loadYorkshireConferenceConfig() (YorkshireConferenceConfig, error) {
	data, err := os.ReadFile(yorkshireConfigPath)
	if err != nil {
		return YorkshireConferenceConfig{}, err
	}
	return parseYorkshireConferenceConfig(data)
}

func parseYorkshireConferenceConfig(data []byte) (YorkshireConferenceConfig, error) {
	var config YorkshireConferenceConfig
	if len(data) > 16*1024 || json.Unmarshal(data, &config) != nil {
		return config, fmt.Errorf("invalid Yorkshire conference configuration")
	}
	config.Callsign = strings.ToUpper(strings.TrimSpace(config.Callsign))
	ysfInvalid := config.ysfEnabled() && (config.YSFDMRID < 1000000 || config.YSFDMRID > 9999999 || config.YSFDMRID == config.BridgeDMRID)
	if !validCallsign.MatchString(config.Callsign) || ysfInvalid ||
		config.BridgeDMRID < 1000000 || config.BridgeDMRID > 9999999 ||
		config.BridgeESSID > 99 || strings.TrimSpace(config.BrandMeisterPassword) == "" || strings.TrimSpace(config.TGIFPassword) == "" {
		return config, fmt.Errorf("yorkshire conference configuration is incomplete")
	}
	return config, nil
}

func (g *Gateway) adoptBrandMeisterCredential(sourceID int) error {
	if sourceID < 1 || sourceID > MaxUsers || sourceID == 1 || sourceID == 2 || sourceID == 4 {
		return fmt.Errorf("select a connected manual BrandMeister session")
	}
	config, err := loadYorkshireConferenceConfig()
	if err != nil {
		return err
	}
	source := g.sessionByID(sourceID)
	if source == nil {
		return fmt.Errorf("source session is unavailable")
	}
	expectedRepeaterID := conferenceRepeaterID("BrandMeister-UK-2341", config.BridgeDMRID, config.BridgeESSID)
	source.mu.RLock()
	credential := source.UserPassword
	validSource := source.LinkActive && source.AuthStage == authRunning && source.Mode == "DMR" &&
		source.Target == "BrandMeister-UK-2341" && source.TG == 23530 &&
		source.DMRID == config.BridgeDMRID && source.RepeaterID == expectedRepeaterID && credential != ""
	source.mu.RUnlock()
	if !validSource {
		return fmt.Errorf("the selected session is not a matching connected BrandMeister TG23530 login")
	}
	payload, err := json.Marshal(map[string]string{"brandmeister_password": credential})
	if err != nil {
		return fmt.Errorf("unable to prepare protected credential update")
	}
	command := exec.Command("/usr/bin/sudo", "-n", "/usr/local/sbin/dvhub-set-conference-credential")
	command.Stdin = strings.NewReader(string(payload))
	if output, updateErr := command.CombinedOutput(); updateErr != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = "protected credential update failed"
		}
		return fmt.Errorf("%s", message)
	}

	// The manual and conference sessions use the same repeater identity, so
	// close the proven manual login before reconnecting the protected leg.
	g.disconnectNetwork(source, "Moved working BrandMeister login to conference Session 2")
	conferenceSession := g.sessionByID(2)
	if conferenceSession == nil {
		return fmt.Errorf("conference Session 2 is unavailable")
	}
	g.disconnectNetwork(conferenceSession, "Applying working BrandMeister credential")
	conferenceSession.mu.Lock()
	conferenceSession.LastRejected = time.Time{}
	conferenceSession.mu.Unlock()
	config.BrandMeisterPassword = credential
	return g.configureYorkshireSession(2, "BrandMeister-UK-2341", credential, config)
}

func writeYSF2DMRConfig(config YorkshireConferenceConfig) error {
	freeSTARHost, err := loadDMRHost("FreeSTAR-SystemX-UK")
	if err != nil {
		return fmt.Errorf("FreeSTAR master configuration is unavailable")
	}
	runtimeConfig := fmt.Sprintf(`[Info]
RXFrequency=435000000
TXFrequency=435000000
Power=1
Latitude=53.8
Longitude=-1.5
Height=0
Location=Yorkshire, United Kingdom
Description=Yorkshire Link HUB permanent TG23530 bridge
URL=%s

[YSF Network]
Callsign=%s
Suffix=ND
DstAddress=127.0.0.1
DstPort=42000
LocalAddress=127.0.0.1
LocalPort=42013
EnableWiresX=0
RemoteGateway=0
HangTime=1000
WiresXMakeUpper=1
Daemon=0

[DMR Network]
Id=%d
StartupDstId=23530
StartupPC=0
Address=dmr.freestar.network
Port=62031
Jitter=120
EnableUnlink=1
TGUnlink=4000
PCUnlink=0
Password=%s
TGListFile=/var/lib/dvgateway/TGList-DMR.txt
Debug=0

[DMR Id Lookup]
File=/var/lib/dvgateway/DMRIds.dat
Time=24
DropUnknown=0

[Log]
DisplayLevel=1
FileLevel=1
FilePath=/var/log/ysf2dmr
FileRoot=YSF2DMR

[aprs.fi]
Enable=0
`, appConfig.PublicURL, config.Callsign, config.YSFDMRID, freeSTARHost.Password)
	return os.WriteFile(ysf2dmrConfigPath, []byte(runtimeConfig), 0600)
}

func conferenceRepeaterID(target string, dmrID, essid uint32) uint32 {
	if target == "FreeSTAR-SystemX-UK" || target == "BrandMeister-UK-2341" {
		return dmrID*100 + essid
	}
	return dmrID
}

func conferenceDMROptions(target string) string {
	if target == "FreeSTAR-SystemX-UK" {
		// System X uses the HomeBrew/MMDVM options grammar. TS2_1 is the
		// separate IPSC2/DMR+ grammar and is ignored by this master.
		return "TS2=23530;"
	}
	return ""
}

func (g *Gateway) configureYorkshireSession(id int, target, password string, config YorkshireConferenceConfig) error {
	session := g.sessionByID(id)
	if session == nil {
		return fmt.Errorf("conference node %d is unavailable", id)
	}
	// FreeSTAR and BrandMeister identify hotspot instances using the
	// seven-digit DMR ID followed by the configured two-digit ESSID.
	expectedRepeaterID := conferenceRepeaterID(target, config.BridgeDMRID, config.BridgeESSID)
	expectedOptions := conferenceDMROptions(target)
	session.mu.RLock()
	ready := session.Conn != nil && session.LinkActive && session.Mode == "DMR" && session.Target == target &&
		session.TG == 23530 && session.DMRID == config.BridgeDMRID && session.RepeaterID == expectedRepeaterID && session.Options == expectedOptions
	recentRejection := !session.LinkActive && session.AuthStage == authDisconnected && !session.LastRejected.IsZero() && time.Since(session.LastRejected) < 5*time.Minute
	session.mu.RUnlock()
	if ready || recentRejection {
		return nil
	}
	session.mu.Lock()
	if session.Conn == nil {
		session.mu.Unlock()
		return fmt.Errorf("conference node %d socket is not ready", id)
	}
	session.Mode = "DMR"
	session.Target = target
	session.TG = 23530
	session.UserPassword = password
	session.Callsign = config.Callsign
	session.DMRID = config.BridgeDMRID
	session.RepeaterID = expectedRepeaterID
	session.Options = expectedOptions
	session.LinkActive = true
	session.mu.Unlock()
	g.beginDMRLogin(session)
	return nil
}

func (g *Gateway) ensurePermanentYorkshireConference() error {
	config, err := loadYorkshireConferenceConfig()
	if err != nil {
		return err
	}
	if !config.Enabled {
		return fmt.Errorf("permanent Yorkshire conference is disabled in server configuration")
	}
	if config.ysfEnabled() {
		if err := writeYSF2DMRConfig(config); err != nil {
			return err
		}
		if !serviceActive("ysf2dmr.service") {
			if output, startErr := exec.Command("/usr/bin/sudo", "-n", "/usr/bin/systemctl", "start", "ysf2dmr.service").CombinedOutput(); startErr != nil {
				return fmt.Errorf("YSF converter failed: %s", strings.TrimSpace(string(output)))
			}
		}
	}
	legs := []struct {
		id       int
		target   string
		password string
	}{
		{1, "FreeSTAR-SystemX-UK", ""},
		{2, "BrandMeister-UK-2341", config.BrandMeisterPassword},
		{4, "TGIF", config.TGIFPassword},
	}
	for _, leg := range legs {
		if err := g.configureYorkshireSession(leg.id, leg.target, leg.password, config); err != nil {
			return err
		}
	}
	g.bridgeMu.Lock()
	routeReady := g.bridge.Active && g.bridge.ANode == 1 && g.bridge.ATG == 23530 && g.bridge.BNode == 2 && g.bridge.BTG == 23530 && g.bridge.CNode == 4 && g.bridge.CTG == 23530
	if !routeReady {
		g.bridge = BridgeRoute{Active: true, ANode: 1, ATG: 23530, BNode: 2, BTG: 23530, CNode: 4, CTG: 23530, Suppress: make(map[int]BridgeSuppression), Fingerprints: make(map[[32]byte]time.Time)}
	}
	g.bridgeMu.Unlock()
	g.conferencePermanent.Store(true)
	g.conferenceMu.Lock()
	g.conferenceUntil = time.Time{}
	g.conferenceMu.Unlock()
	g.updateBridgeStatus()
	return nil
}

func (g *Gateway) runYorkshireConferenceSupervisor() {
	time.Sleep(time.Second)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		config, err := loadYorkshireConferenceConfig()
		_, pausedErr := os.Stat(yorkshirePausedPath)
		if err == nil && config.Enabled && os.IsNotExist(pausedErr) {
			if ensureErr := g.ensurePermanentYorkshireConference(); ensureErr != nil {
				fmt.Printf("[CONF] Permanent TG23530 bridge recovery failed: %v\n", ensureErr)
			}
		}
		<-ticker.C
	}
}

func (g *Gateway) yorkshireConferenceStatus() map[string]any {
	g.bridgeMu.Lock()
	route := g.bridge
	g.bridgeMu.Unlock()
	nodeStatus := func(id int) string {
		session := g.sessionByID(id)
		if session == nil {
			return "unavailable"
		}
		return dmrSessionState(session)
	}
	g.conferenceMu.Lock()
	until := g.conferenceUntil
	g.conferenceMu.Unlock()
	freeSTARStatus := nodeStatus(1)
	brandMeisterStatus := nodeStatus(2)
	tgifStatus := nodeStatus(4)
	connectedLegs := 0
	for _, state := range []string{freeSTARStatus, brandMeisterStatus, tgifStatus} {
		if state == "connected" {
			connectedLegs++
		}
	}
	converterActive := serviceActive("ysf2dmr.service")
	if conferenceConfig, configErr := loadYorkshireConferenceConfig(); configErr == nil && !conferenceConfig.ysfEnabled() {
		// DMR-only deployment: there is no YSF converter to wait for.
		converterActive = true
	}
	configured := route.Active && route.ANode == 1 && route.BNode == 2 && route.CNode == 4 && route.ATG == 23530 && route.BTG == 23530 && route.CTG == 23530
	return map[string]any{
		"active": configured, "operational": configured && converterActive && connectedLegs >= 2,
		"ready":          configured && converterActive && connectedLegs == 3,
		"connected_legs": connectedLegs, "total_legs": 3,
		"permanent":         g.conferencePermanent.Load(),
		"server_configured": func() bool { _, err := loadYorkshireConferenceConfig(); return err == nil }(),
		"ysf2dmr":           converterActive,
		"freestar":          freeSTARStatus, "brandmeister": brandMeisterStatus,
		"tgif": tgifStatus, "talkgroup": 23530,
		"talker": g.bridgeTalker(route),
		"expires_at": func() string {
			if until.IsZero() {
				return ""
			}
			return until.UTC().Format(time.RFC3339)
		}(),
	}
}

func dmrSessionState(session *UserSession) string {
	session.mu.RLock()
	defer session.mu.RUnlock()
	if session.Mode != "DMR" && session.LinkActive {
		return "connected"
	}
	if session.AuthStage == authRunning {
		return "connected"
	}
	if session.LinkActive {
		return "connecting"
	}
	if !session.LastRejected.IsZero() {
		return "rejected"
	}
	return "disconnected"
}

func (g *Gateway) stopYorkshireConference(reason string, pausePermanent bool) {
	g.conferencePermanent.Store(false)
	if pausePermanent {
		_ = os.WriteFile(yorkshirePausedPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0640)
	}
	g.conferenceMu.Lock()
	if g.conferenceTimer != nil {
		g.conferenceTimer.Stop()
		g.conferenceTimer = nil
	}
	g.conferenceUntil = time.Time{}
	g.conferenceMu.Unlock()

	g.bridgeMu.Lock()
	g.bridge = BridgeRoute{}
	g.bridgeMu.Unlock()
	for _, id := range []int{1, 2, 4} {
		if session := g.sessionByID(id); session != nil {
			g.disconnectNetwork(session, reason)
		}
	}
	_ = exec.Command("/usr/bin/sudo", "-n", "/usr/bin/systemctl", "stop", "ysf2dmr.service").Run()
	_ = os.Remove(ysf2dmrConfigPath)
	g.sendBridgeStatus("disconnected", reason)
}

func (g *Gateway) handleYorkshireConference(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		json.NewEncoder(w).Encode(g.yorkshireConferenceStatus())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !requireControlAuth(w, r) {
		return
	}
	var request struct {
		Action          string `json:"action"`
		Callsign        string `json:"callsign"`
		DMRID           uint32 `json:"dmr_id"`
		DurationSeconds int    `json:"duration_seconds"`
		SourceSession   int    `json:"source_session"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&request) != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}
	if request.Action == "stop" {
		g.stopYorkshireConference("Yorkshire conference disconnected by operator", true)
		json.NewEncoder(w).Encode(g.yorkshireConferenceStatus())
		return
	}
	if request.Action == "adopt_brandmeister" {
		if err := g.adoptBrandMeisterCredential(request.SourceSession); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusConflict)
			return
		}
		time.Sleep(300 * time.Millisecond)
		json.NewEncoder(w).Encode(g.yorkshireConferenceStatus())
		return
	}
	if request.Action == "permanent" {
		_ = os.Remove(yorkshirePausedPath)
		g.stopYorkshireConference("Starting permanent Yorkshire conference", false)
		if err := g.ensurePermanentYorkshireConference(); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(g.yorkshireConferenceStatus())
		return
	}
	if request.Action != "start" && request.Action != "test" {
		http.Error(w, `{"error":"Invalid action"}`, http.StatusBadRequest)
		return
	}
	request.Callsign = strings.ToUpper(strings.TrimSpace(request.Callsign))
	if !regexp.MustCompile(`^[A-Z0-9]{3,10}$`).MatchString(request.Callsign) || request.DMRID < 1000000 || request.DMRID > 9999999 {
		http.Error(w, `{"error":"Valid callsign and 7-digit DMR ID required"}`, http.StatusBadRequest)
		return
	}
	freeSTARHost, err := loadDMRHost("FreeSTAR-SystemX-UK")
	if err != nil {
		http.Error(w, `{"error":"FreeSTAR master configuration is unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	duration := request.DurationSeconds
	if request.Action == "test" {
		duration = 60
	}
	if duration < 30 {
		duration = 30
	}
	if duration > 900 {
		duration = 900
	}
	g.stopYorkshireConference("Replacing previous Yorkshire session", true)
	config := fmt.Sprintf(`[Info]
RXFrequency=435000000
TXFrequency=435000000
Power=1
Latitude=53.8
Longitude=-1.5
Height=0
Location=Yorkshire, United Kingdom
Description=Yorkshire Link HUB temporary TG23530 bridge
URL=%s

[YSF Network]
Callsign=%s
Suffix=ND
DstAddress=127.0.0.1
DstPort=42000
LocalAddress=127.0.0.1
LocalPort=42013
EnableWiresX=0
RemoteGateway=0
HangTime=1000
WiresXMakeUpper=1
Daemon=0

[DMR Network]
Id=%d
StartupDstId=23530
StartupPC=0
Address=dmr.freestar.network
Port=62031
Jitter=120
EnableUnlink=1
TGUnlink=4000
PCUnlink=0
Password=%s
TGListFile=/var/lib/dvgateway/TGList-DMR.txt
Debug=0

[DMR Id Lookup]
File=/var/lib/dvgateway/DMRIds.dat
Time=24
DropUnknown=0

[Log]
DisplayLevel=1
FileLevel=1
FilePath=/var/log/ysf2dmr
FileRoot=YSF2DMR

[aprs.fi]
Enable=0
`, appConfig.PublicURL, request.Callsign, request.DMRID, freeSTARHost.Password)
	if err := os.WriteFile(ysf2dmrConfigPath, []byte(config), 0600); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	if output, err := exec.Command("/usr/bin/sudo", "-n", "/usr/bin/systemctl", "start", "ysf2dmr.service").CombinedOutput(); err != nil {
		_ = os.Remove(ysf2dmrConfigPath)
		http.Error(w, fmt.Sprintf(`{"error":%q}`, strings.TrimSpace(string(output))), http.StatusInternalServerError)
		return
	}
	g.conferenceMu.Lock()
	g.conferenceUntil = time.Now().Add(time.Duration(duration) * time.Second)
	g.conferenceTimer = time.AfterFunc(time.Duration(duration)*time.Second, func() {
		g.stopYorkshireConference("Yorkshire conference safety timer expired", true)
	})
	g.conferenceMu.Unlock()
	time.Sleep(300 * time.Millisecond)
	json.NewEncoder(w).Encode(g.yorkshireConferenceStatus())
}

var (
	ysfLogLine  = regexp.MustCompile(`^.: (\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3}) (.*)$`)
	ysfAdding   = regexp.MustCompile(`^Adding\s+(\S+)\s+\(([^)]+)\)$`)
	ysfRemoving = regexp.MustCompile(`^Removing\s+(\S+)\s+\(([^)]+)\)\s+(.+)$`)
	ysfReceived = regexp.MustCompile(`^Received data from\s+(\S+)\s+to\s+(\S+)\s+at\s+(\S+)$`)
)

func ysfServiceUptime() int64 {
	startOutput, err := exec.Command("/usr/bin/systemctl", "show", "ysfreflector.service", "--property=ActiveEnterTimestampMonotonic", "--value").Output()
	if err != nil {
		return 0
	}
	startMicros, err := strconv.ParseInt(strings.TrimSpace(string(startOutput)), 10, 64)
	if err != nil || startMicros <= 0 {
		return 0
	}
	uptimeData, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(uptimeData))
	if len(fields) == 0 {
		return 0
	}
	bootSeconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	seconds := int64(bootSeconds - float64(startMicros)/1_000_000)
	if seconds < 0 {
		return 0
	}
	return seconds
}

func splitYSFEndpoint(address string) (string, int) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return address, 0
	}
	port, _ := strconv.Atoi(portText)
	return host, port
}

func nonNegativeSeconds(duration time.Duration) int64 {
	seconds := int64(duration.Seconds())
	if seconds < 0 {
		return 0
	}
	return seconds
}

func (g *Gateway) ysfGatewayIdentities(callsign string) []YSFGatewayIdentity {
	identities := make([]YSFGatewayIdentity, 0, 2)
	g.dbMutex.RLock()
	for id, info := range g.idDB {
		if strings.EqualFold(strings.TrimSpace(info.Callsign), strings.TrimSpace(callsign)) {
			identities = append(identities, YSFGatewayIdentity{
				DMRID: id, Name: info.Name, City: info.City, State: info.State, Country: info.Country,
			})
		}
	}
	g.dbMutex.RUnlock()
	sort.Slice(identities, func(i, j int) bool { return identities[i].DMRID < identities[j].DMRID })
	return identities
}

func (g *Gateway) collectYSFDashboard() map[string]any {
	type heardEntry struct {
		Time        string `json:"time"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
		Gateway     string `json:"gateway"`
		Duration    int64  `json:"duration_seconds"`
	}
	type activityEntry struct {
		Time    string `json:"time"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}

	connected := make(map[string]YSFGatewayEntry)
	heard := make([]heardEntry, 0, 50)
	activity := make([]activityEntry, 0, 100)
	uniqueCallsigns := make(map[string]bool)
	transmissionsToday := 0
	var current *heardEntry

	files, _ := filepath.Glob("/var/log/ysfreflector/YSFReflector-*.log")
	sort.Strings(files)
	for _, path := range files {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			parts := ysfLogLine.FindStringSubmatch(scanner.Text())
			if len(parts) != 3 {
				continue
			}
			timestamp, parseErr := time.ParseInLocation("2006-01-02 15:04:05.000", parts[1], time.UTC)
			if parseErr != nil {
				continue
			}
			message := parts[2]
			formattedTime := timestamp.Format(time.RFC3339)
			if strings.Contains(message, "YSFReflector-") && strings.HasSuffix(message, " is starting") {
				connected = make(map[string]YSFGatewayEntry)
				current = nil
				continue
			}
			if match := ysfAdding.FindStringSubmatch(message); len(match) == 3 {
				callsign := strings.TrimSpace(match[1])
				host, port := splitYSFEndpoint(match[2])
				connected[callsign] = YSFGatewayEntry{
					Callsign: callsign, Address: match[2], IP: host, Port: port, Protocol: "YSF",
					ConnectedAt: formattedTime, LastSeen: formattedTime, Status: "connected",
				}
				activity = append(activity, activityEntry{Time: formattedTime, Type: "connected", Message: callsign + " connected"})
				continue
			}
			if match := ysfRemoving.FindStringSubmatch(message); len(match) == 4 {
				callsign := strings.TrimSpace(match[1])
				delete(connected, callsign)
				activity = append(activity, activityEntry{Time: formattedTime, Type: "disconnected", Message: callsign + " disconnected (" + match[3] + ")"})
				continue
			}
			if match := ysfReceived.FindStringSubmatch(message); len(match) == 4 {
				entry := heardEntry{Time: formattedTime, Source: match[1], Destination: match[2], Gateway: match[3]}
				current = &entry
				uniqueCallsigns[entry.Source] = true
				if timestamp.Format("2006-01-02") == time.Now().UTC().Format("2006-01-02") {
					transmissionsToday++
				}
				if gateway, ok := connected[entry.Gateway]; ok {
					gateway.LastSeen = formattedTime
					gateway.TrafficSeen = true
					gateway.Status = "active"
					gateway.LastSource = entry.Source
					gateway.LastDestination = entry.Destination
					gateway.TransmissionCount++
					connected[entry.Gateway] = gateway
				}
				activity = append(activity, activityEntry{Time: formattedTime, Type: "transmission", Message: entry.Source + " → " + entry.Destination + " via " + entry.Gateway})
				continue
			}
			if message == "Received end of transmission" && current != nil {
				start, _ := time.Parse(time.RFC3339, current.Time)
				current.Duration = int64(timestamp.Sub(start).Seconds())
				if gateway, ok := connected[current.Gateway]; ok {
					gateway.TotalAirtimeSeconds += current.Duration
					connected[current.Gateway] = gateway
				}
				heard = append(heard, *current)
				current = nil
			}
		}
		file.Close()
	}
	if current != nil {
		heard = append(heard, *current)
	}
	if len(heard) > 50 {
		heard = heard[len(heard)-50:]
	}
	if len(activity) > 100 {
		activity = activity[len(activity)-100:]
	}
	for left, right := 0, len(heard)-1; left < right; left, right = left+1, right-1 {
		heard[left], heard[right] = heard[right], heard[left]
	}
	for left, right := 0, len(activity)-1; left < right; left, right = left+1, right-1 {
		activity[left], activity[right] = activity[right], activity[left]
	}
	gateways := make([]YSFGatewayEntry, 0, len(connected))
	now := time.Now().UTC()
	for _, gateway := range connected {
		connectedAt, _ := time.Parse(time.RFC3339, gateway.ConnectedAt)
		lastSeen, _ := time.Parse(time.RFC3339, gateway.LastSeen)
		gateway.ConnectedSeconds = nonNegativeSeconds(now.Sub(connectedAt))
		gateway.IdleSeconds = nonNegativeSeconds(now.Sub(lastSeen))
		if gateway.TrafficSeen && gateway.IdleSeconds > 30 {
			gateway.Status = "idle"
		}
		gateway.Identities = g.ysfGatewayIdentities(gateway.Callsign)
		gateways = append(gateways, gateway)
	}
	sort.Slice(gateways, func(i, j int) bool { return gateways[i].Callsign < gateways[j].Callsign })
	status := "stopped"
	if exec.Command("/usr/bin/systemctl", "is-active", "--quiet", "ysfreflector.service").Run() == nil {
		status = "running"
	}
	identity := currentYSFIdentity()
	return map[string]any{
		"status": status, "name": identity.Name, "reflector_id": identity.ID, "host": identity.Host, "port": identity.Port,
		"uptime_seconds": ysfServiceUptime(), "connected_count": len(gateways), "connected_gateways": gateways,
		"last_heard": heard, "activity": activity, "transmissions_today": transmissionsToday, "unique_callsigns": len(uniqueCallsigns),
		"bridge_online": serviceActive("ysf2dmr.service"), "bridge_talkgroup": 23530,
	}
}

func (g *Gateway) handleYSFDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(g.collectYSFDashboard())
}

func (g *Gateway) handlePublicYSFDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=5")
	data := g.collectYSFDashboard()
	public := map[string]any{
		"status": data["status"], "name": data["name"], "reflector_id": data["reflector_id"],
		"host": data["host"], "port": data["port"], "uptime_seconds": data["uptime_seconds"],
		"connected_count": data["connected_count"], "transmissions_today": data["transmissions_today"],
		"unique_callsigns": data["unique_callsigns"], "connected_gateways": data["connected_gateways"],
		"last_heard": data["last_heard"],
	}
	json.NewEncoder(w).Encode(public)
}

func (g *Gateway) broadcastYSFDashboardLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		payload := g.collectYSFDashboard()
		payload["type"] = "ysf_dashboard"
		data, err := json.Marshal(payload)
		if err == nil {
			g.broadcastText(data)
		}
	}
}

func (g *Gateway) handleTalkgroups(w http.ResponseWriter, r *http.Request) {
	network := r.URL.Query().Get("network")
	sourceURL, ok := networkTGURLs[network]
	if !ok {
		http.Error(w, `{"error":"Unknown network"}`, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=3600")

	g.tgMutex.RLock()
	cached, cacheTime := g.tgCache[network], g.tgTimes[network]
	g.tgMutex.RUnlock()
	if len(cached) > 0 && time.Since(cacheTime) < time.Hour {
		json.NewEncoder(w).Encode(map[string]any{"network": network, "source": "cache", "talkgroups": cached})
		return
	}

	var source io.ReadCloser
	sourceLabel := sourceURL
	localPath := filepath.Join("/var/lib/dvgateway/talkgroups", network+".csv")
	if file, err := os.Open(localPath); err == nil {
		source = file
		sourceLabel = "local W0CHP cache"
	} else {
		req, _ := http.NewRequest(http.MethodGet, sourceURL, nil)
		req.Header.Set("User-Agent", "DVHub-Gateway/2.0 2E0LXY")
		resp, fetchErr := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if fetchErr != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			// The dashboard ships a curated built-in list for every supported
			// network. Keep that list usable when the optional remote catalogue is
			// unavailable or rate-limited instead of turning a provider problem
			// into a browser-visible 502.
			json.NewEncoder(w).Encode(map[string]any{
				"network":    network,
				"source":     "built-in fallback",
				"talkgroups": []Talkgroup{},
				"degraded":   true,
			})
			return
		}
		source = resp.Body
	}
	defer source.Close()
	reader := csv.NewReader(io.LimitReader(source, 4<<20))
	_, _ = reader.Read()
	groups := make([]Talkgroup, 0, 512)
	for len(groups) < 5000 {
		record, readErr := reader.Read()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			break
		}
		if len(record) < 2 {
			continue
		}
		id, parseErr := strconv.ParseUint(strings.TrimSpace(record[0]), 10, 32)
		if parseErr == nil {
			groups = append(groups, Talkgroup{ID: uint32(id), Name: strings.TrimSpace(record[1])})
		}
	}
	g.tgMutex.Lock()
	g.tgCache[network], g.tgTimes[network] = groups, time.Now()
	g.tgMutex.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"network": network, "source": sourceLabel, "talkgroups": groups})
}

func readTalkgroupCSV(path string) ([]Talkgroup, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := csv.NewReader(io.LimitReader(file, 4<<20))
	_, _ = reader.Read()
	groups := make([]Talkgroup, 0, 512)
	for len(groups) < 5000 {
		record, readErr := reader.Read()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
		if len(record) < 2 {
			continue
		}
		id, parseErr := strconv.ParseUint(strings.TrimSpace(record[0]), 10, 32)
		if parseErr == nil {
			groups = append(groups, Talkgroup{ID: uint32(id), Name: strings.TrimSpace(record[1])})
		}
	}
	return groups, nil
}

func (g *Gateway) handleTalkgroupScript(w http.ResponseWriter, r *http.Request) {
	all := make(map[string][]Talkgroup, len(networkTGURLs))
	for network := range networkTGURLs {
		path := filepath.Join("/var/lib/dvgateway/talkgroups", network+".csv")
		groups, err := readTalkgroupCSV(path)
		if err == nil && len(groups) > 0 {
			all[network] = groups
		}
	}
	payload, err := json.Marshal(all)
	if err != nil {
		http.Error(w, "Unable to build talkgroup registry", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write([]byte("window.DVHUB_TALKGROUPS="))
	w.Write(payload)
	w.Write([]byte(";"))
}

var validCallsign = regexp.MustCompile(`^[A-Z0-9]{3,10}$`)

func (g *Gateway) handleDMRLookup(w http.ResponseWriter, r *http.Request) {
	callsign := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("callsign")))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !validCallsign.MatchString(callsign) {
		http.Error(w, `{"error":"Enter a valid callsign"}`, http.StatusBadRequest)
		return
	}

	type radioIDResult struct {
		RadioID  uint32 `json:"radio_id"`
		Callsign string `json:"callsign"`
		Name     string `json:"name"`
		City     string `json:"city"`
		State    string `json:"state"`
		Country  string `json:"country"`
	}
	var upstream struct {
		Results []radioIDResult `json:"results"`
	}

	lookupURL := "https://database.radioid.net/api/dmr/user/?callsign=" + url.QueryEscape(callsign)
	req, _ := http.NewRequest(http.MethodGet, lookupURL, nil)
	req.Header.Set("User-Agent", "DVHub-Gateway/2.0 2E0LXY")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&upstream)
		}
	}

	if err != nil || len(upstream.Results) == 0 {
		g.dbMutex.RLock()
		for id, info := range g.idDB {
			if strings.EqualFold(info.Callsign, callsign) {
				upstream.Results = append(upstream.Results, radioIDResult{
					RadioID: id, Callsign: info.Callsign, Name: info.Name, City: info.City, State: info.State, Country: info.Country,
				})
			}
		}
		g.dbMutex.RUnlock()
	}

	json.NewEncoder(w).Encode(map[string]any{
		"callsign": callsign,
		"count":    len(upstream.Results),
		"results":  upstream.Results,
	})
}

func (g *Gateway) trafficCallsignKnown(callsign string) bool {
	callsign = normalizeQRZCallsign(callsign)
	g.trafficMu.Lock()
	defer g.trafficMu.Unlock()
	for _, entry := range g.trafficHistory {
		value, _ := entry.data["callsign"].(string)
		if normalizeQRZCallsign(value) == callsign {
			return true
		}
	}
	return false
}

func (g *Gateway) handleQRZCallsign(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=600")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	callsign := normalizeQRZCallsign(r.URL.Query().Get("callsign"))
	if !validCallsign.MatchString(callsign) {
		http.Error(w, `{"error":"Enter a valid callsign"}`, http.StatusBadRequest)
		return
	}
	if !g.trafficCallsignKnown(callsign) {
		http.Error(w, `{"error":"Callsign is not in recent live activity"}`, http.StatusNotFound)
		return
	}
	profile, err := g.qrz.lookup(callsign)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(strings.ToLower(err.Error()), "not configured") {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), status)
		return
	}
	_ = json.NewEncoder(w).Encode(profile)
}

func (g *Gateway) loadLocalDBAsync() {
	newDB := make(map[uint32]RadioIDInfo)
	if file, err := os.Open("/var/lib/dvgateway/radioid-users.csv"); err == nil {
		newDB = parseRadioIDCSV(file)
		file.Close()
	}
	if file, err := os.Open("/var/lib/dvgateway/dmrid.dat"); err == nil {
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			parts := strings.Split(scanner.Text(), ";")
			if len(parts) < 2 {
				parts = strings.Split(scanner.Text(), "\t")
			}
			if len(parts) < 2 {
				continue
			}
			id, parseErr := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
			if parseErr != nil {
				continue
			}
			key := uint32(id)
			info := newDB[key]
			if info.Callsign == "" {
				info.Callsign = strings.TrimSpace(parts[1])
				newDB[key] = info
			}
		}
		file.Close()
	}
	g.dbMutex.Lock()
	g.idDB = newDB
	g.dbMutex.Unlock()
	fmt.Printf("[DB] Loaded %d DMR IDs\n", len(newDB))
}

func parseRadioIDCSV(reader io.Reader) map[uint32]RadioIDInfo {
	result := make(map[uint32]RadioIDInfo)
	csvReader := csv.NewReader(reader)
	csvReader.FieldsPerRecord = -1
	header, err := csvReader.Read()
	if err != nil {
		return result
	}
	columns := make(map[string]int, len(header))
	for index, name := range header {
		columns[strings.ToUpper(strings.TrimSpace(name))] = index
	}
	field := func(record []string, name string) string {
		index, ok := columns[name]
		if !ok || index >= len(record) {
			return ""
		}
		return strings.TrimSpace(record[index])
	}
	for {
		record, readErr := csvReader.Read()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			continue
		}
		id, parseErr := strconv.ParseUint(field(record, "RADIO_ID"), 10, 32)
		if parseErr != nil {
			continue
		}
		result[uint32(id)] = RadioIDInfo{
			Callsign: field(record, "CALLSIGN"),
			Name:     strings.TrimSpace(field(record, "FIRST_NAME") + " " + field(record, "LAST_NAME")),
			City:     field(record, "CITY"),
			State:    field(record, "STATE"),
			Country:  field(record, "COUNTRY"),
		}
	}
	return result
}

func (g *Gateway) handleState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	nodes := make([]map[string]any, 0, len(g.sessions))
	permanent := g.conferencePermanent.Load()
	g.bridgeMu.Lock()
	bridge := g.bridge
	g.bridgeMu.Unlock()
	for _, session := range g.sessions {
		state := dmrSessionState(session)
		session.mu.RLock()
		nodes = append(nodes, map[string]any{
			"id": session.ID, "state": state, "active": session.LinkActive,
			"mode": session.Mode, "network": session.Target, "talkgroup": session.TG,
			"dmr_id": session.DMRID, "repeater_id": session.RepeaterID,
			"conference_managed": permanent && (session.ID == 1 || session.ID == 2 || session.ID == 4),
		})
		session.mu.RUnlock()
	}
	json.NewEncoder(w).Encode(map[string]any{
		"nodes":                nodes,
		"conference_permanent": permanent, "ysf_reflector": serviceActive("ysfreflector.service"),
		"bridge": map[string]any{"active": bridge.Active, "talker": g.bridgeTalker(bridge)},
		"capabilities": map[string]any{
			"native_tx": false, "native_rx": false, "native_ysf_sessions": false,
			"hardware_vocoder": true, "vocoder_modes": []string{"hw"},
		},
	})
}

func jsonUint32(value any, maximum uint32) (uint32, bool) {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number < 1 || number != math.Trunc(number) || number > float64(maximum) {
		return 0, false
	}
	return uint32(number), true
}
