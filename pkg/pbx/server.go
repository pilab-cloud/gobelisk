package pbx

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpcreflect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1/gobeliskv1connect"

	"github.com/devopshaven/gobelisk/pkg/cdr"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"gopkg.in/yaml.v3"

	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/meeting"
	"github.com/devopshaven/gobelisk/pkg/recording"
	"github.com/devopshaven/gobelisk/pkg/ringgroup"
	"github.com/devopshaven/gobelisk/pkg/rooms"
	"github.com/devopshaven/gobelisk/pkg/rules"
	"github.com/devopshaven/gobelisk/pkg/sip"
	"github.com/devopshaven/gobelisk/pkg/sip/auth"
	"github.com/devopshaven/gobelisk/pkg/speech"
	"github.com/devopshaven/gobelisk/pkg/voicemail"
	"github.com/rs/zerolog"
)

// ReadBufferSize is the size of the read buffer.
const ReadBufferSize = 65535

// Server represents a SIP server.
type Server struct {
	conn *net.UDPConn

	// server identity
	host string
	port int

	// pluggable modules
	auth          auth.Authenticator
	dialPlan      *dialplan.DialPlan
	rooms         *rooms.Manager
	ivr           *ivr.Manager
	meetingClient *meeting.Client
	speech        speech.Engine
	rules         atomic.Pointer[rules.Engine]
	webhookSem    chan struct{}
	webhookWG     sync.WaitGroup
	uasWG         sync.WaitGroup

	// ringState tracks round-robin / least-recent scheduling for ring groups.
	ringState *ringgroup.State

	// agents tracks queue agent availability and wrap-up (GOBELISK-43/45).
	agents *agentRegistry
	// queueStats counts queue outcomes for reporting (GOBELISK-46).
	queueStats *queueStatsRegistry

	// cdrExporter persists call detail records when configured (GOBELISK-49).
	// cdrMu guards the exporter and cdrClosed: a call ending while the server
	// shuts down must not race the exporter close.
	cdrMu       sync.Mutex
	cdrExporter cdr.Exporter
	cdrClosed   bool

	// configuration and RPC
	cfgMu      sync.Mutex
	cfg        atomic.Pointer[config.Config]
	configPath string
	rpcPort    int

	// server logger
	log zerolog.Logger

	// registered endpoints: extension -> registration
	regs  map[string]*Registration
	regMu sync.Mutex

	// active calls: call-id -> call
	calls  map[string]*Call
	callMu sync.Mutex

	// pending in-dialog transactions (GOBELISK-10): server branch -> tx and
	// dialog key -> branch, so responses are relayed to the right leg.
	pendingMu       sync.Mutex
	pendingByBranch map[string]*pendingTx
	pendingByKey    map[string]string

	// runtime Do Not Disturb state: configuration seeds it, feature codes
	// toggle it until the next reload (GOBELISK-18).
	dndMu sync.Mutex
	dndOn map[string]bool

	// park orbit (GOBELISK-12): slot -> parked call and slot -> expiry timer.
	parkMu     sync.Mutex
	parks      map[int]*parkEntry
	parkTimers map[int]*time.Timer

	// voicemail storage (lazy-initialized from voicemail.dir)
	vmMu    sync.Mutex
	vmStore *voicemail.Store

	// live conference bridges (GOBELISK-37 .. GOBELISK-41)
	confMu sync.Mutex
	confs  map[string]*conferenceBridge

	// security hardening: brute-force auth tracking + JSON audit log lock (GOBELISK-62)
	secMu        sync.Mutex
	authFailures map[string][]time.Time
	bannedUntil  map[string]time.Time
	auditMu      sync.Mutex

	startTime time.Time

	// featureLast replays the answer to a retransmitted feature-code INVITE
	// instead of executing the action twice (GOBELISK-18).
	featureMu   sync.Mutex
	featureLast map[string]featureEntry

	// provisioned trunks and their registration/health loops (GOBELISK-24/25).
	trunkMu     sync.Mutex
	trunkStates map[string]*trunkState
	listening   bool
	// trunkWait routes responses of outbound trunk requests by branch.
	trunkWaitMu sync.Mutex
	trunkWait   map[string]chan *sip.RawMessage

	msgCh     chan sipMsg
	doneCh    chan struct{}
	closeOnce sync.Once
	listenWG  sync.WaitGroup
	reqWG     sync.WaitGroup

	// onListen, when set, is called once the UDP socket is bound. Tests use it
	// to wait for the listener without racing on the server fields.
	onListen func()
}

type sipMsg struct {
	msg          *sip.RawMessage
	addr         *net.UDPAddr
	raw          []byte
	conn         net.Conn
	respond      func(string)
	extraHeaders map[string]string
}

// Registration holds a registered contact.
type Registration struct {
	Ext        string
	ContactURI string
	Addr       *net.UDPAddr
	Expires    time.Time
}

// Call holds state for an in-progress call.
type Call struct {
	CallID     string
	CallerAddr *net.UDPAddr
	CalleeExt  string
	CalleeAddr *net.UDPAddr
	MeetingID  string
	SessionID  string

	// CDR facts (GOBELISK-49): filled at setup and answer time so the record
	// can be exported when the call ends.
	From       string
	To         string
	Trunk      string
	Inbound    bool
	StartTime  time.Time
	AnswerTime time.Time
	Peer       string // meeting bridge SIP peer, when the call went there
	Queue      string // queue the call waited in, for CDR (GOBELISK-42)

	// Dialog identity (GOBELISK-10): tags and Contacts let in-dialog
	// requests be matched to the leg that sent them, not just to the Call-ID.
	CallerExt     string
	CallerTag     string // From-tag of the caller (UAC)
	CalleeTag     string // To-tag assigned by the callee (UAS)
	CallerContact string
	CalleeContact string

	// Answered is true once the callee accepted the call (2xx). It marks the
	// callee extension as busy for call-waiting purposes.
	Answered bool
	// Canceled records that the caller cancelled before an answer, for CDR
	// status (GOBELISK-49).
	Canceled bool
	// removed guards one-time call teardown and CDR export when several paths
	// end the call concurrently (BYE, CANCEL, failure, shutdown).
	removed bool
	// Overflowed marks a queue call that ran out of wait and was redirected,
	// so the queue counters do not also count it as abandoned.
	Overflowed bool
	// Virtual calls are answered by the PBX itself (park slots): ACKs and
	// in-dialog requests never leave the server (GOBELISK-12).
	Virtual bool
	// Group is the ring group name while a group call is being set up.
	Group string
	// calleeFrom is the From header presented on the callee leg when caller
	// ID manipulation applies (GOBELISK-23): the inbound route's rewrite for
	// trunk-sourced calls, the outbound route/trunk callerid for calls that
	// leave on a trunk. Empty = the callee leg keeps the original From.
	// Only the user part ever changes — the dialog tag is preserved.
	calleeFrom   string
	extraHeaders map[string]string
	uasTag       string

	mu       sync.Mutex
	branches map[string]*ringBranch // top Via branch -> forked INVITE target
	ringCh   chan ringBranchResp
	cancelCh chan struct{}
	dtmfCh   chan string

	// holdOffer is an unanswered hold/resume offer; heldBy is the leg that
	// currently holds the call (GOBELISK-10).
	holdOffer *holdOffer
	heldBy    string

	// mediaRelay is the RTP path when media.relay is on (GOBELISK-52): the
	// SDP of both legs points at it, and it forwards packets both ways.
	mediaRelay *media.Relay
	mediaHost  string
	mediaPortA int
	mediaPortB int
	mediaOffer string // caller SDP, kept for codec selection
	recorder   *recording.Recorder
}

// holdOffer is a hold/resume SDP offer that has been forwarded but not yet
// answered by the far leg.
type holdOffer struct {
	Leg string // "caller" or "callee"
	Dir string // sendonly / recvonly / inactive / sendrecv
}

// ringBranch is one forked INVITE in a ring group call.
type ringBranch struct {
	Ext  string
	Addr *net.UDPAddr
	Via  string
}

// ringBranchResp is a response received for one forked INVITE.
type ringBranchResp struct {
	branch *ringBranch
	resp   *sip.RawMessage
}

func (c *Call) addBranch(b *ringBranch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.branches == nil {
		c.branches = make(map[string]*ringBranch)
	}
	c.branches[b.Via] = b
}

func (c *Call) branchForVia(via string) *ringBranch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.branches == nil {
		return nil
	}
	return c.branches[topViaBranch(via)]
}

func (c *Call) clearBranches() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.branches = nil
}

func (c *Call) branchesSnapshot() []*ringBranch {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*ringBranch, 0, len(c.branches))
	for _, b := range c.branches {
		out = append(out, b)
	}
	return out
}

// wasCanceled reports whether the call was explicitly canceled before answer.
func (c *Call) wasCanceled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Canceled
}

// canceled reports whether the call was cancelled by the caller.
func (c *Call) canceled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Canceled {
		return true
	}
	if c.cancelCh == nil {
		return false
	}
	select {
	case <-c.cancelCh:
		return true
	default:
		return false
	}
}

// cancel signals ring group / UAS workers to stop.
func (c *Call) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.Answered {
		c.Canceled = true
	}
	if c.cancelCh != nil {
		select {
		case <-c.cancelCh:
		default:
			close(c.cancelCh)
		}
	}
}

func (c *Call) closeCancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelCh != nil {
		select {
		case <-c.cancelCh:
		default:
			close(c.cancelCh)
		}
	}
}

// ServerOpts are options that can be passed to NewServer.
type ServerOpts = func(*Server)

// WithLogger sets the logger for the server.
func WithLogger(l zerolog.Logger) ServerOpts {
	return func(s *Server) {
		s.log = l
	}
}

// WithAuthenticator sets the authenticator module.
func WithAuthenticator(a auth.Authenticator) ServerOpts {
	return func(s *Server) {
		s.auth = a
	}
}

// WithDialPlan sets the dial plan module.
func WithDialPlan(d *dialplan.DialPlan) ServerOpts {
	return func(s *Server) {
		s.dialPlan = d
	}
}

// WithRooms sets the room manager module.
func WithRooms(r *rooms.Manager) ServerOpts {
	return func(s *Server) {
		s.rooms = r
	}
}

// WithIVR sets the IVR manager module.
func WithIVR(i *ivr.Manager) ServerOpts {
	return func(s *Server) {
		s.ivr = i
	}
}

func WithMeetingClient(c *meeting.Client) ServerOpts {
	return func(s *Server) {
		s.meetingClient = c
	}
}

// WithSpeechEngine sets the speech-to-text / text-to-speech engine.
func WithSpeechEngine(e speech.Engine) ServerOpts {
	return func(s *Server) {
		s.speech = e
	}
}

// WithConfig sets the server configuration.
func WithConfig(c *config.Config) ServerOpts {
	return func(s *Server) {
		s.cfg.Store(c)
	}
}

func (s *Server) config() *config.Config {
	return s.cfg.Load()
}

// WithRPCPort sets the RPC listen port.
func WithRPCPort(p int) ServerOpts {
	return func(s *Server) {
		s.rpcPort = p
	}
}

// WithCDRExporter sets where call detail records are written (GOBELISK-49).
func WithCDRExporter(e cdr.Exporter) ServerOpts {
	return func(s *Server) {
		s.cdrExporter = e
	}
}

// WithConfigPath sets the config file path for reload.
func WithConfigPath(p string) ServerOpts {
	return func(s *Server) {
		s.configPath = p
	}
}

// NewServer creates a new Server.
func NewServer(opts ...ServerOpts) *Server {
	s := &Server{
		host:            "127.0.0.1",
		regs:            make(map[string]*Registration),
		calls:           make(map[string]*Call),
		pendingByBranch: make(map[string]*pendingTx),
		pendingByKey:    make(map[string]string),
		dndOn:           make(map[string]bool),
		parks:           make(map[int]*parkEntry),
		parkTimers:      make(map[int]*time.Timer),
		featureLast:     make(map[string]featureEntry),
		trunkStates:     make(map[string]*trunkState),
		trunkWait:       make(map[string]chan *sip.RawMessage),
		ringState:       ringgroup.NewState(),
		agents:          newAgentRegistry(),
		queueStats:      newQueueStatsRegistry(),
		msgCh:           make(chan sipMsg, 256),
		doneCh:          make(chan struct{}),
		webhookSem:      make(chan struct{}, 16),
		startTime:       time.Now(),
		log:             zerolog.Nop(),
	}

	for _, o := range opts {
		o(s)
	}

	if s.auth == nil {
		s.auth = auth.NoneAuthenticator{}
	}
	if s.dialPlan == nil {
		s.dialPlan = dialplan.New()
	}
	if s.rooms == nil {
		s.rooms = rooms.NewManager()
	}
	if s.ivr == nil {
		s.ivr = ivr.NewManager()
	}
	cfg := s.config()
	if s.meetingClient == nil && cfg != nil && cfg.MeetingServiceURL != "" {
		s.meetingClient = meeting.New(cfg.MeetingServiceURL)
	}
	if cfg == nil {
		cfg = config.Default()
		s.cfg.Store(cfg)
	}
	if s.speech == nil {
		s.speech = speech.Noop{}
	}
	if s.cdrExporter == nil {
		s.cdrExporter = cdr.Noop{}
	}
	if s.rules.Load() == nil && cfg != nil {
		if eng, err := rules.Compile(cfg.Rules); err != nil {
			s.log.Error().Err(err).Msg("failed to compile SIP rules")
		} else {
			s.rules.Store(eng)
		}
	}
	s.seedDND()
	s.syncTrunks()
	if s.rpcPort == 0 {
		s.rpcPort = 8080
	}

	return s
}

// Start starts the server's event loop.
func (s *Server) Start() {
	s.log.Info().Msg("SIP server starting")
}

// Close closes the server.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		close(s.doneCh)
	})
	var connErr error
	if s.conn != nil {
		connErr = s.conn.Close()
	}
	s.listenWG.Wait()

	// Drop every call's media path so no relay outlives the server.
	s.callMu.Lock()
	calls := make([]*Call, 0, len(s.calls))
	for _, c := range s.calls {
		calls = append(calls, c)
	}
	s.calls = make(map[string]*Call)
	s.callMu.Unlock()
	for _, c := range calls {
		s.finishCall(c)
	}
	s.closeAllConferences()
	s.reqWG.Wait()
	s.uasWG.Wait()
	s.webhookWG.Wait()

	s.cdrMu.Lock()
	if s.cdrExporter != nil && !s.cdrClosed {
		s.cdrClosed = true
		if err := s.cdrExporter.Close(); err != nil {
			s.log.Warn().Err(err).Msg("cannot close CDR exporter")
		}
	}
	s.cdrMu.Unlock()
	return connErr
}

// ListenUDP starts a UDP server on the specified port.
func (s *Server) ListenUDP(port int) error {
	s.port = port
	if ip := localIP(); ip != "" {
		s.host = ip
	}
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return err
	}
	s.conn = conn
	s.startTrunkLoops()

	s.log.Info().Msgf("server listening on :%d", port)

	s.listenWG.Add(1)
	defer s.listenWG.Done()

	if s.onListen != nil {
		s.onListen()
	}

	go s.readLoop(conn)

	// main loop
	for {
		select {
		case m := <-s.msgCh:
			if m.msg.Method != "" {
				s.reqWG.Add(1)
				go func(msg sipMsg) {
					defer s.reqWG.Done()
					s.handleRequest(msg)
				}(m)
			} else {
				s.routeResponse(m)
			}
		case <-s.doneCh:
			return nil
		}
	}
}

// ListenTCP starts a TCP SIP listener.
func (s *Server) ListenTCP(port int) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	s.log.Info().Msgf("TCP server listening on :%d", port)
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.log.Error().Err(err).Msg("tcp accept error")
			continue
		}
		go s.handleTCPConn(conn, false)
	}
}

// ListenTLS starts a TLS SIP listener.
func (s *Server) ListenTLS(port int) error {
	cert, err := generateSelfSignedCert()
	if err != nil {
		return err
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	ln, err := tls.Listen("tcp", fmt.Sprintf(":%d", port), cfg)
	if err != nil {
		return err
	}
	s.log.Info().Msgf("TLS server listening on :%d", port)
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.log.Error().Err(err).Msg("tls accept error")
			continue
		}
		go s.handleTCPConn(conn, true)
	}
}

// APIHandler returns the HTTP mux combining Connect/gRPC/gRPC-Web, REST
// management endpoints (/api/v1/*), device provisioning (/provision/*), and
// recording downloads (/recordings/*).
func (s *Server) APIHandler() http.Handler {
	mux := http.NewServeMux()

	// Bearer-token auth for every management call. Connect shares one
	// interceptor across protocols, so gRPC and Connect clients authenticate
	// identically.
	auth := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if token := s.bearerToken(); token != "" {
				if req.Header().Get("Authorization") != "Bearer "+token {
					return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("unauthorized"))
				}
			}
			return next(ctx, req)
		}
	})

	path, handler := gobeliskv1connect.NewManagementHandler(s, connect.WithInterceptors(auth))
	mux.Handle(path, handler)
	s.registerHTTPRoutes(mux)

	// gRPC reflection so grpcurl and friends can discover the service.
	reflector := grpcreflect.NewStaticReflector(gobeliskv1connect.ManagementName)
	reflectPathV1, reflectHandlerV1 := grpcreflect.NewHandlerV1(reflector)
	mux.Handle(reflectPathV1, reflectHandlerV1)
	reflectPathV1Alpha, reflectHandlerV1Alpha := grpcreflect.NewHandlerV1Alpha(reflector)
	mux.Handle(reflectPathV1Alpha, reflectHandlerV1Alpha)

	// h2c lets gRPC clients use cleartext HTTP/2 (Connect and gRPC-Web work
	// over HTTP/1.1 without it). TLS serves HTTP/2 natively.
	return h2c.NewHandler(mux, &http2.Server{})
}

// StartAPI serves the management API over Connect (which also speaks gRPC and
// gRPC-Web on the same port), REST /api/v1/*, provisioning, and recordings.
func (s *Server) StartAPI() error {
	root := s.APIHandler()
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", s.rpcPort),
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.log.Info().Msgf("management API listening on :%d (Connect, gRPC, gRPC-Web)", s.rpcPort)

	cert, key, ca := "", "", ""
	if cfg := s.config(); cfg != nil {
		cert, key, ca = cfg.Server.GRPCTLSCert, cfg.Server.GRPCTLSKey, cfg.Server.GRPCCACert
	}
	if cert == "" || key == "" {
		return srv.ListenAndServe()
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("no certificates in %s", ca)
		}
		tlsCfg.ClientCAs = pool
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	srv.TLSConfig = tlsCfg
	return srv.ListenAndServeTLS(cert, key)
}

// bearerToken returns the configured management API token.
func (s *Server) bearerToken() string {
	cfg := s.config()
	if cfg == nil {
		return ""
	}
	return cfg.Server.GRPCBearerToken
}

func (s *Server) cfgFile() string {
	return s.configPath
}

// gRPC Management implementation
func (s *Server) Status(ctx context.Context, req *connect.Request[gobeliskv1.StatusRequest]) (*connect.Response[gobeliskv1.StatusResponse], error) {
	return connect.NewResponse(&gobeliskv1.StatusResponse{Host: s.host, Port: int32(s.port)}), nil
}

func (s *Server) GetConfig(ctx context.Context, req *connect.Request[gobeliskv1.GetConfigRequest]) (*connect.Response[gobeliskv1.GetConfigResponse], error) {
	data, err := yaml.Marshal(s.config())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&gobeliskv1.GetConfigResponse{Yaml: string(data)}), nil
}

func (s *Server) applyConfig(c *config.Config) error {
	eng, err := rules.Compile(c.Rules)
	if err != nil {
		return err
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.cfg.Store(c)
	s.rules.Store(eng)
	s.seedDND()
	s.syncTrunks()
	if s.dialPlan != nil && c.DialPlan != "" {
		dialplan.ApplyConfig(s.dialPlan, s.ivr, c.DialPlan)
	}
	return nil
}

func (s *Server) SetConfig(ctx context.Context, req *connect.Request[gobeliskv1.SetConfigRequest]) (*connect.Response[gobeliskv1.SetConfigResponse], error) {
	var c config.Config
	if err := yaml.Unmarshal([]byte(req.Msg.Yaml), &c); err != nil {
		return nil, err
	}
	if err := s.applyConfig(&c); err != nil {
		return nil, err
	}
	s.auditEvent("config_updated", "api", "", "")
	return connect.NewResponse(&gobeliskv1.SetConfigResponse{Message: "ok"}), nil
}

func (s *Server) ReloadConfig(ctx context.Context, req *connect.Request[gobeliskv1.ReloadConfigRequest]) (*connect.Response[gobeliskv1.ReloadConfigResponse], error) {
	c, err := config.Load(s.configPath)
	if err != nil {
		return nil, err
	}
	if err := s.applyConfig(c); err != nil {
		return nil, err
	}
	s.auditEvent("config_reloaded", "api", "", s.configPath)
	return connect.NewResponse(&gobeliskv1.ReloadConfigResponse{Message: "ok"}), nil
}

func (s *Server) ListUsers(ctx context.Context, req *connect.Request[gobeliskv1.ListUsersRequest]) (*connect.Response[gobeliskv1.ListUsersResponse], error) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	cfg := s.config()
	if cfg.Auth.Users == nil {
		cfg.Auth.Users = map[string]string{}
	}
	return connect.NewResponse(&gobeliskv1.ListUsersResponse{Users: cfg.Auth.Users}), nil
}

func (s *Server) AddUser(ctx context.Context, req *connect.Request[gobeliskv1.AddUserRequest]) (*connect.Response[gobeliskv1.AddUserResponse], error) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	cfg := s.config()
	if cfg.Auth.Users == nil {
		cfg.Auth.Users = map[string]string{}
	}
	cfg.Auth.Users[req.Msg.User] = req.Msg.Password
	return connect.NewResponse(&gobeliskv1.AddUserResponse{Message: "ok"}), nil
}

func (s *Server) RemoveUser(ctx context.Context, req *connect.Request[gobeliskv1.RemoveUserRequest]) (*connect.Response[gobeliskv1.RemoveUserResponse], error) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	delete(s.config().Auth.Users, req.Msg.User)
	return connect.NewResponse(&gobeliskv1.RemoveUserResponse{Message: "ok"}), nil
}

func (s *Server) GetDialPlan(ctx context.Context, req *connect.Request[gobeliskv1.GetDialPlanRequest]) (*connect.Response[gobeliskv1.GetDialPlanResponse], error) {
	return connect.NewResponse(&gobeliskv1.GetDialPlanResponse{Text: s.config().DialPlan}), nil
}

func (s *Server) SetDialPlan(ctx context.Context, req *connect.Request[gobeliskv1.SetDialPlanRequest]) (*connect.Response[gobeliskv1.SetDialPlanResponse], error) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.config().DialPlan = req.Msg.Text
	if s.dialPlan != nil {
		dialplan.ApplyConfig(s.dialPlan, s.ivr, req.Msg.Text)
	}
	return connect.NewResponse(&gobeliskv1.SetDialPlanResponse{Message: "ok"}), nil
}

func (s *Server) RemoveExtension(ctx context.Context, req *connect.Request[gobeliskv1.RemoveExtensionRequest]) (*connect.Response[gobeliskv1.RemoveExtensionResponse], error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	delete(s.regs, req.Msg.Extension)
	return connect.NewResponse(&gobeliskv1.RemoveExtensionResponse{Message: "ok"}), nil
}

func (s *Server) ListRooms(ctx context.Context, req *connect.Request[gobeliskv1.ListRoomsRequest]) (*connect.Response[gobeliskv1.ListRoomsResponse], error) {
	return connect.NewResponse(&gobeliskv1.ListRoomsResponse{Rooms: s.rooms.List()}), nil
}

func (s *Server) CreateRoom(ctx context.Context, req *connect.Request[gobeliskv1.CreateRoomRequest]) (*connect.Response[gobeliskv1.CreateRoomResponse], error) {
	s.rooms.Join(req.Msg.Name, "system")
	return connect.NewResponse(&gobeliskv1.CreateRoomResponse{Message: "ok"}), nil
}

func (s *Server) RemoveRoom(ctx context.Context, req *connect.Request[gobeliskv1.RemoveRoomRequest]) (*connect.Response[gobeliskv1.RemoveRoomResponse], error) {
	s.rooms.Remove(req.Msg.Name)
	return connect.NewResponse(&gobeliskv1.RemoveRoomResponse{Message: "ok"}), nil
}

func (s *Server) ListMeetings(ctx context.Context, req *connect.Request[gobeliskv1.ListMeetingsRequest]) (*connect.Response[gobeliskv1.ListMeetingsResponse], error) {
	out := make(map[string]string)
	for k, v := range s.dialPlan.Meetings {
		out[k] = v
	}
	return connect.NewResponse(&gobeliskv1.ListMeetingsResponse{Meetings: out}), nil
}

func (s *Server) CreateMeeting(ctx context.Context, req *connect.Request[gobeliskv1.CreateMeetingRequest]) (*connect.Response[gobeliskv1.CreateMeetingResponse], error) {
	s.dialPlan.Meetings[req.Msg.Name] = req.Msg.Extension
	return connect.NewResponse(&gobeliskv1.CreateMeetingResponse{Message: "ok"}), nil
}

func (s *Server) RemoveMeeting(ctx context.Context, req *connect.Request[gobeliskv1.RemoveMeetingRequest]) (*connect.Response[gobeliskv1.RemoveMeetingResponse], error) {
	delete(s.dialPlan.Meetings, req.Msg.Name)
	return connect.NewResponse(&gobeliskv1.RemoveMeetingResponse{Message: "ok"}), nil
}

func (s *Server) GetExtension(ctx context.Context, req *connect.Request[gobeliskv1.GetExtensionRequest]) (*connect.Response[gobeliskv1.GetExtensionResponse], error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	reg, ok := s.regs[req.Msg.Extension]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("not found"))
	}
	return connect.NewResponse(&gobeliskv1.GetExtensionResponse{Contact: reg.ContactURI}), nil
}

func (s *Server) CreateExtension(ctx context.Context, req *connect.Request[gobeliskv1.CreateExtensionRequest]) (*connect.Response[gobeliskv1.CreateExtensionResponse], error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	s.regs[req.Msg.Extension] = &Registration{Ext: req.Msg.Extension, ContactURI: req.Msg.Contact, Addr: nil, Expires: time.Now().Add(365 * 24 * time.Hour)}
	return connect.NewResponse(&gobeliskv1.CreateExtensionResponse{Message: "ok"}), nil
}

func (s *Server) UpdateExtension(ctx context.Context, req *connect.Request[gobeliskv1.UpdateExtensionRequest]) (*connect.Response[gobeliskv1.UpdateExtensionResponse], error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	if reg, ok := s.regs[req.Msg.Extension]; ok {
		reg.ContactURI = req.Msg.Contact
	} else {
		s.regs[req.Msg.Extension] = &Registration{Ext: req.Msg.Extension, ContactURI: req.Msg.Contact, Expires: time.Now().Add(365 * 24 * time.Hour)}
	}
	return connect.NewResponse(&gobeliskv1.UpdateExtensionResponse{Message: "ok"}), nil
}

func (s *Server) ListExtensions(ctx context.Context, req *connect.Request[gobeliskv1.ListExtensionsRequest]) (*connect.Response[gobeliskv1.ListExtensionsResponse], error) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	out := make(map[string]string)
	for ext, reg := range s.regs {
		out[ext] = reg.ContactURI
	}
	return connect.NewResponse(&gobeliskv1.ListExtensionsResponse{Extensions: out}), nil
}

func (s *Server) OriginateCall(ctx context.Context, req *connect.Request[gobeliskv1.OriginateCallRequest]) (*connect.Response[gobeliskv1.OriginateCallResponse], error) {
	reg := s.getReg(req.Msg.To)
	if reg == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("callee not registered"))
	}
	// build a minimal INVITE
	body := "v=0\r\no=server 1 1 IN IP4 " + s.host + "\r\ns=-\r\nc=IN IP4 " + s.host + "\r\nt=0 0\r\nm=audio 5004 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n"
	msg := fmt.Sprintf("INVITE sip:%s SIP/2.0\r\nVia: SIP/2.0/UDP %s:%d;branch=z9hG4bK%d\r\nFrom: <sip:%s@%s>;tag=server\r\nTo: <sip:%s@%s>\r\nCall-ID: %d@%s\r\nCSeq: 1 INVITE\r\nContact: <sip:server@%s:%d>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
		req.Msg.To, s.host, s.port, time.Now().UnixNano(), req.Msg.From, s.host, req.Msg.To, s.host, time.Now().UnixNano(), s.host, s.host, s.port, len(body), body)
	s.sendRaw(reg.Addr, msg)
	return connect.NewResponse(&gobeliskv1.OriginateCallResponse{Message: "ok"}), nil
}

func (s *Server) GeneratePrompt(ctx context.Context, req *connect.Request[gobeliskv1.GeneratePromptRequest]) (*connect.Response[gobeliskv1.GeneratePromptResponse], error) {
	voice := req.Msg.Voice
	if voice == "" {
		voice = "anna"
	}
	out := req.Msg.OutputPath
	if out == "" {
		out = "/tmp/prompt.wav"
	}
	if err := s.speech.Synthesize(req.Msg.Text, out, voice); err != nil {
		return nil, err
	}
	return connect.NewResponse(&gobeliskv1.GeneratePromptResponse{Path: out}), nil
}

func (s *Server) TranscribeAudio(ctx context.Context, req *connect.Request[gobeliskv1.TranscribeAudioRequest]) (*connect.Response[gobeliskv1.TranscribeAudioResponse], error) {
	// Convert to 16kHz if needed
	tmp := req.Msg.AudioPath + ".16k.wav"
	if err := exec.Command("ffmpeg", "-y", "-i", req.Msg.AudioPath, "-ar", "16000", "-ac", "1", tmp).Run(); err != nil {
		s.log.Warn().Err(err).Msg("ffmpeg conversion failed")
		tmp = req.Msg.AudioPath
	}
	text, err := s.speech.Transcribe(tmp)
	if err != nil {
		s.log.Warn().Err(err).Str("tmp", tmp).Msg("transcription failed")
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&gobeliskv1.TranscribeAudioResponse{Text: text}), nil
}

func (s *Server) ListCalls(ctx context.Context, req *connect.Request[gobeliskv1.ListCallsRequest]) (*connect.Response[gobeliskv1.ListCallsResponse], error) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	ids := make([]string, 0, len(s.calls))
	for id := range s.calls {
		ids = append(ids, id)
	}
	return connect.NewResponse(&gobeliskv1.ListCallsResponse{CallIds: ids}), nil
}

func (s *Server) handleTCPConn(conn net.Conn, tlsMode bool) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	var writeMu sync.Mutex
	for {
		raw, err := readSIPMessageFromReader(reader)
		if err != nil {
			return
		}
		var rm sip.RawMessage
		if err := sip.UnmarshalBytes(&rm, raw); err != nil {
			s.log.Error().Err(err).Msg("failed to unmarshal SIP message")
			continue
		}
		addr := &net.UDPAddr{IP: net.ParseIP("0.0.0.0"), Port: 0}
		if ra, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			addr = &net.UDPAddr{IP: ra.IP, Port: ra.Port}
		}
		m := sipMsg{msg: &rm, addr: addr, raw: raw, conn: conn, respond: func(msg string) {
			writeMu.Lock()
			_, _ = conn.Write([]byte(msg))
			writeMu.Unlock()
		}}
		if rm.Method != "" {
			go s.handleRequest(m)
		} else {
			s.routeResponse(m)
		}
	}
}

func readSIPMessageFromReader(r *bufio.Reader) ([]byte, error) {
	// Read headers until blank line
	var headerBytes []byte
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		headerBytes = append(headerBytes, line...)
		if string(line) == "\r\n" || string(line) == "\n" {
			break
		}
	}
	// Parse Content-Length
	cl := 0
	for _, line := range strings.Split(string(headerBytes), "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "content-length:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				fmt.Sscanf(strings.TrimSpace(parts[1]), "%d", &cl)
			}
		}
	}
	body := make([]byte, cl)
	if cl > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
	}
	return append(headerBytes, body...), nil
}

func generateSelfSignedCert() (tls.Certificate, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gobelisk"},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	return tls.X509KeyPair(certPEM, keyPEM)
}

func (s *Server) readLoop(conn *net.UDPConn) {
	buf := make([]byte, ReadBufferSize)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.doneCh:
				return
			default:
			}
			s.log.Error().Err(err).Msg("udp read error")
			continue
		}
		b := append([]byte{}, buf[:n]...)
		var rm sip.RawMessage
		if err := sip.UnmarshalBytes(&rm, b); err != nil {
			s.log.Error().Err(err).Msg("failed to unmarshal SIP message")
			continue
		}
		select {
		case s.msgCh <- sipMsg{msg: &rm, addr: addr, raw: b, respond: func(m string) {
			_, _ = conn.WriteToUDP([]byte(m), addr)
		}}:
		case <-s.doneCh:
			return
		}
	}
}

// ---- request handling ----

func (s *Server) handleRequest(m sipMsg) {
	req := m.msg
	if _, replied := s.evalRuleHook(&m, rules.HookOnRequest, "", false); replied {
		return
	}
	switch req.Method {
	case "REGISTER":
		s.handleRegister(m)
	case "INVITE":
		s.handleInvite(m)
	case "ACK":
		s.handleAck(m)
	case "BYE":
		s.handleBye(m)
	case "CANCEL":
		s.handleCancel(m)
	case "OPTIONS":
		s.handleOptions(m)
	case "PRACK":
		m.respond(buildResponse(req, 200, "OK", nil, ""))
	case "UPDATE":
		s.handleInDialogUpdate(m)
	case "INFO":
		s.handleInfo(m)
	case "MESSAGE":
		s.handleMessaging(m)
	case "SUBSCRIBE":
		m.respond(buildResponse(req, 202, "Accepted", nil, ""))
		if strings.Contains(strings.ToLower(getHeader(req, "Event")), "message-summary") {
			subExt := userFromURI(req.Target)
			if subExt == "" {
				subExt = userFromURI(getHeader(req, "From"))
			}
			if subExt != "" {
				go s.notifyMWI(subExt)
			}
		}
	case "NOTIFY":
		s.handleNotify(m)
	case "REFER":
		s.handleRefer(m)
	default:
		m.respond(buildResponse(req, 405, "Method Not Allowed", map[string]string{
			"Allow": "INVITE, ACK, OPTIONS, BYE, CANCEL, REGISTER, PRACK, UPDATE, INFO, MESSAGE, SUBSCRIBE, NOTIFY, REFER",
		}, ""))
	}
}

func (s *Server) handleRegister(m sipMsg) {
	req := m.msg
	if s.checkBanned(m) {
		return
	}

	ext := userFromURI(getHeader(req, "To"))
	if ext == "" {
		ext = userFromURI(req.Target)
	}

	// Pluggable authentication
	authHeader := getHeader(req, "Authorization")
	if _, isNone := s.auth.(auth.NoneAuthenticator); !isNone {
		if authHeader == "" {
			extra := map[string]string{}
			if h := s.auth.AuthHeader(); h != "" {
				extra["WWW-Authenticate"] = h
			}
			m.respond(buildResponse(req, 401, "Unauthorized", extra, ""))
			return
		}
		if err := s.auth.Authenticate(authHeader); err != nil {
			s.log.Warn().Err(err).Msg("registration auth failed")
			s.recordAuthFailure(m, "REGISTER", ext)
			m.respond(buildResponse(req, 403, "Forbidden", nil, ""))
			return
		}
		s.clearAuthFailures(m)
	}

	// Source ACL (GOBELISK-62): registration from a network the extension is
	// not allowed to use is rejected.
	if s.aclDenied(m, "register", ext, s.registrationNetworks(ext)) {
		return
	}

	if _, replied := s.evalRuleHook(&m, rules.HookOnRegister, ext, false); replied {
		return
	}

	contact := getHeader(req, "Contact")
	caddr := parseContactAddr(contact)
	if caddr == nil {
		caddr = m.addr
	}

	s.regMu.Lock()
	s.regs[ext] = &Registration{
		Ext:        ext,
		ContactURI: contact,
		Addr:       caddr,
		Expires:    time.Now().Add(3600 * time.Second),
	}
	s.regMu.Unlock()

	s.log.Info().Str("ext", ext).Str("contact", contact).Msg("registered")

	extra := map[string]string{}
	if contact != "" {
		extra["Contact"] = contact
	}
	extra["Expires"] = "3600"
	m.respond(buildResponse(req, 200, "OK", extra, ""))
	go s.notifyMWI(ext)
}

func (s *Server) handleMessaging(m sipMsg) {
	req := m.msg

	toExt := userFromURI(req.Target)
	if toExt == "" {
		toExt = userFromURI(getHeader(req, "To"))
	}

	reg := s.getReg(toExt)
	if reg == nil {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	// Acknowledge to sender
	m.respond(buildResponse(req, 200, "OK", nil, ""))

	// Forward MESSAGE to recipient
	branch := fmt.Sprintf("z9hG4bK%d", time.Now().UnixNano())
	serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
	hdrs := make(map[string]string, len(m.extraHeaders)+1)
	for k, v := range m.extraHeaders {
		hdrs[k] = v
	}
	hdrs["Via"] = serverVia
	msg := buildRequest("MESSAGE", req.Target, req, hdrs, req.Body)
	s.sendRaw(reg.Addr, msg)
}

func (s *Server) handleInfo(m sipMsg) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	// Parse DTMF from body: "Signal=1\r\nDuration=100"
	signal := ""
	for _, line := range strings.Split(req.Body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "signal=") {
			signal = strings.TrimSpace(line[len("signal="):])
		}
	}
	if signal == "" {
		// maybe body is just the digit
		signal = strings.TrimSpace(req.Body)
	}

	m.respond(buildResponse(req, 200, "OK", nil, ""))

	if signal == "" {
		return
	}

	if call := s.getCall(callID); call != nil {
		call.pushDTMF(signal)
	}

	complete, pin := s.ivr.HandleDigit(callID, signal)
	s.log.Info().Str("callID", callID).Str("digit", signal).Str("pin", pin).Bool("complete", complete).Msg("DTMF received")

	if complete {
		sess, ok := s.ivr.GetSession(callID)
		if ok && sess != nil {
			if sess.ValidPIN == "" || pin == sess.ValidPIN {
				s.log.Info().Str("callID", callID).Str("meeting", sess.Meeting).Str("pin", pin).Msg("PIN ok, resolving meeting")
				if s.meetingClient != nil {
					resolved, err := s.meetingClient.ResolveCallableMeeting(pin)
					if err != nil {
						s.log.Warn().Err(err).Str("callID", callID).Msg("meeting resolution failed")
					} else if resolved != nil {
						sess.MeetingID = resolved.MeetingID
						sess.SessionID = resolved.MeetingSessionID
						s.log.Info().Str("callID", callID).Str("meetingID", resolved.MeetingID).Str("sessionID", resolved.MeetingSessionID).Msg("meeting resolved")
					}
				}
			} else {
				s.log.Warn().Str("callID", callID).Msg("invalid PIN")
			}
			s.ivr.EndSession(callID)
		}
	}
}

func (s *Server) handleOptions(m sipMsg) {
	req := m.msg
	extra := map[string]string{
		"Allow": "INVITE, ACK, OPTIONS, BYE, CANCEL, REGISTER, PRACK, UPDATE, INFO, MESSAGE, SUBSCRIBE, NOTIFY, REFER",
	}
	m.respond(buildResponse(req, 200, "OK", extra, ""))
}

func (s *Server) handleInvite(m sipMsg) {
	req := m.msg
	callerAddr := m.addr

	callID := getHeader(req, "Call-ID")

	// In-dialog re-INVITE (hold/resume, codec change, session refresh):
	// relay it to the opposite leg with its response path (GOBELISK-10).
	if existing := s.getCall(callID); existing != nil {
		if inDialog(req) {
			s.forwardInDialog(m, existing, "INVITE")
			return
		}
		// The original out-of-dialog INVITE retransmitted: absorb it through
		// its pending transaction instead of routing the call a second time.
		key := pendingKey(callID, "caller", cseqNumber(req), "INVITE")
		if tx := s.lookupPendingKey(key); tx != nil {
			if tx.relayable(tx.lastResp) {
				m.respond(buildResponseFromRawBody(tx.lastResp, tx.orig, s.serverContact(), tx.lastRespBody))
			} else {
				m.respond(buildResponse(req, 100, "Trying", nil, ""))
			}
			return
		}
		// No transaction (mid no-answer switch or expired): still never
		// route the same Call-ID twice.
		m.respond(buildResponse(req, 100, "Trying", nil, ""))
		return
	} else if inDialog(req) {
		// An in-dialog request for a call we do not know: wrong dialog.
		m.respond(buildResponse(req, 481, "Call/Transaction Does Not Exist", nil, ""))
		return
	}

	dialed := userFromURI(req.Target)
	if dialed == "" {
		dialed = userFromURI(getHeader(req, "To"))
	}

	// Source ACL & Security Hardening (GOBELISK-62): brute-force ban, SRTP
	// policy, and trunk/extension ACLs decide whether this INVITE may enter.
	if s.checkBanned(m) {
		return
	}
	if !s.checkSRTP(m) {
		return
	}
	if s.aclDenied(m, "call", userFromURI(getHeader(req, "From")), s.callNetworks(m.addr)) {
		return
	}

	// Feature codes (GOBELISK-18): *78/*79 toggle DND, *70 parks the caller
	// by routing it into the next free orbit slot.
	if intercepted, route := s.featureCode(m, dialed); intercepted {
		if route == "" {
			return
		}
		dialed = route
	}

	// Inbound routes (GOBELISK-20): calls arriving on a trunk are routed
	// by DID instead of the dialed number itself. The matched route may
	// also rewrite the caller ID the destination sees (GOBELISK-23).
	inboundFrom := ""
	inbound := false
	if dest, route, ok := s.inboundDestination(m, dialed); ok {
		dialed = dest
		inboundFrom = inboundCIDFrom(getHeader(req, "From"), route)
		inbound = true
	}

	ruleFrom := ""
	if res, replied := s.evalRuleHook(&m, rules.HookOnRoute, dialed, inbound); replied {
		return
	} else {
		if res.Destination != "" {
			s.log.Info().
				Str("callID", callID).
				Str("from", dialed).
				Str("to", res.Destination).
				Strs("rules", res.MatchedRules).
				Msg("on_route destination")
			dialed = res.Destination
		}
		if res.CallerID != "" {
			ruleFrom = setFromUser(getHeader(req, "From"), res.CallerID)
		}
	}

	fromHeader := getHeader(req, "From")
	overall := time.After(60 * time.Second)
	hops := 0

routing:
	for {
		// Route through dialplan + DND + call forwarding; resolveCallee
		// sends the rejection responses itself (GOBELISK-14 / GOBELISK-15).
		res, ok := s.resolveCallee(&m, dialed, &hops)
		if !ok {
			return
		}

		// From presented on this attempt's callee leg (GOBELISK-23): the
		// inbound route's rewrite persists across forwarding hops; an
		// outbound route/trunk callerid applies to the trunk leg.
		calleeFrom := inboundFrom
		if res.trunk != nil && res.callerID != "" {
			calleeFrom = setFromUser(fromHeader, res.callerID)
		}
		if res.ruleCallerID != "" {
			calleeFrom = setFromUser(fromHeader, res.ruleCallerID)
		}
		if ruleFrom != "" {
			calleeFrom = ruleFrom
		}

		if res.ringGroup != "" {
			s.handleRingGroupInvite(m, res.ringGroup, calleeFrom)
			return
		}
		if res.queue != "" {
			s.handleQueueInvite(m, res.queue, calleeFrom)
			return
		}
		if res.announcement != "" {
			s.handleAnnouncementInvite(m, res.announcement)
			return
		}
		if res.menu != "" {
			s.handleIVRInvite(m, res.menu)
			return
		}
		if res.paging != "" {
			s.handlePagingInvite(m, res.paging)
			return
		}
		if res.disa {
			s.handleDISAInvite(m)
			return
		}
		if res.callback {
			s.handleCallbackInvite(m, res.callbackTarget)
			return
		}
		if res.voicemail != "" {
			s.handleVoicemailDeposit(m, res.voicemail)
			return
		}
		if res.conference != "" {
			s.handleConferenceInvite(m, res.conference)
			return
		}
		if res.monitorMode != "" {
			s.handleMonitorInvite(m, res.monitorMode, res.monitorTarget)
			return
		}
		if res.parkEmpty {
			// The server answers here and keeps the caller parked
			// (GOBELISK-12).
			s.answerParked(m, callID, res.parkSlot)
			return
		}

		// Address and Request-URI: a local leg rings its registration, a
		// meeting goes to its bridge peer, an outbound leg dials the selected
		// trunk (GOBELISK-21 / GOBELISK-53).
		addr, reqURI := (*net.UDPAddr)(nil), ""
		switch {
		case res.peer != nil:
			addr = res.peer.Addr()
			reqURI = res.peer.CallURI(res.dialNumber)
		case res.trunk != nil:
			addr = res.trunk.addr()
			reqURI = res.trunk.callURI(res.dialNumber)
		default:
			addr = res.reg.Addr
			reqURI = fmt.Sprintf("sip:%s@%s", res.calleeExt, res.reg.Addr.String())
		}

		// 100 Trying (one per attempt, like a proxy forking serially)
		m.respond(buildResponse(req, 100, "Trying", nil, ""))
		if addr == nil {
			s.log.Warn().Str("callee", res.calleeExt).Msg("cannot resolve outbound target")
			m.respond(buildResponse(req, 503, "Service Unavailable", nil, ""))
			s.removeCall(callID)
			return
		}

		// The first attempt creates the call; a no-answer forward retargets
		// the existing record so the caller's dialog stays intact.
		trunkName := ""
		if res.trunk != nil {
			trunkName = res.trunk.cfg.Name
		}
		peerName := ""
		if res.peer != nil {
			peerName = res.peer.String()
		}

		call := s.getCall(callID)
		if call == nil {
			call = &Call{
				CallID:        callID,
				CallerAddr:    callerAddr,
				CalleeExt:     res.calleeExt,
				CalleeAddr:    addr,
				CallerExt:     userFromURI(fromHeader),
				CallerTag:     tagOf(fromHeader),
				CallerContact: getHeader(req, "Contact"),
				calleeFrom:    calleeFrom,
				cancelCh:      make(chan struct{}),
				From:          fromHeader,
				To:            dialed,
				Trunk:         trunkName,
				Peer:          peerName,
				Inbound:       inbound,
				StartTime:     time.Now(),
			}
			s.callMu.Lock()
			s.calls[callID] = call
			s.callMu.Unlock()
		} else {
			call.CalleeExt = res.calleeExt
			call.CalleeAddr = addr
			call.calleeFrom = calleeFrom
			call.Trunk = trunkName
			call.Peer = peerName
			call.To = dialed
		}

		// Media relay (GOBELISK-52): with media.relay on, the callee's SDP
		// points at the relay instead of the caller so RTP can be bridged
		// (for example to an SFU peer that cannot reach the caller).
		calleeBody := s.startMediaRelay(call, req.Body)

		extraHeaders := make(map[string]string, len(m.extraHeaders)+4)
		for k, v := range m.extraHeaders {
			extraHeaders[k] = v
		}
		extraHeaders["Contact"] = s.serverContact()
		// Present the manipulated caller ID to the callee leg only;
		// responses back to the caller always mirror the caller's own
		// request (GOBELISK-23).
		if calleeFrom != "" {
			extraHeaders["From"] = calleeFrom
		}
		// RFC 3891: Replaces may arrive as a URI parameter; convert it into a
		// header for the next hop (GOBELISK-11).
		if v := replacesParam(req.Target); v != "" && getHeader(req, "Replaces") == "" {
			extraHeaders["Replaces"] = v
		}
		if res.callWaiting {
			// RFC 7462 call-waiting alert so the phone plays the special tone.
			extraHeaders["Alert-Info"] = "<urn:alert:service:call-waiting>"
		}

		// Register the transaction before sending so the callee's responses
		// are relayed back to the caller with the right Via path (GOBELISK-10).
		notify := make(chan *sip.RawMessage, 64)
		key := pendingKey(callID, "caller", cseqNumber(req), "INVITE")
		branch := ""
		sendInvite := func(auth string) {
			branch = newBranch()
			hdrs := make(map[string]string, len(extraHeaders)+2)
			for k, v := range extraHeaders {
				hdrs[k] = v
			}
			hdrs["Via"] = fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
			if auth != "" {
				hdrs["Authorization"] = auth
			}
			inviteMsg := buildRequest("INVITE", reqURI, req, hdrs, calleeBody)
			s.registerPending(branch, &pendingTx{
				key:             key,
				call:            call,
				leg:             "caller",
				method:          "INVITE",
				orig:            req,
				respond:         m.respond,
				notify:          notify,
				absorbChallenge: res.trunk != nil,
			})
			s.log.Info().Str("callID", callID).Str("callee", res.calleeExt).Msg("forwarding INVITE")
			s.log.Debug().Msg(inviteMsg)
			s.sendRaw(addr, inviteMsg)
		}
		sendInvite("")

		// Wait for the callee: an answer ends the setup, a configured
		// no-answer timeout cancels this leg and rings the forward target.
		var noAnswer <-chan time.Time
		if d := res.fwd.NoAnswerTimer(); d > 0 {
			noAnswer = time.After(d)
		}
		legTimer := time.After(legTimeout)
		authAttempts := 0

		for {
			select {
			case resp := <-notify:
				// An outbound trunk challenged us: retry with digest
				// credentials without bothering the caller (GOBELISK-21).
				if res.trunk != nil && (resp.StatusCode == 401 || resp.StatusCode == 407) {
					if authAttempts == 0 {
						challenge := getHeader(resp, "WWW-Authenticate")
						if challenge == "" {
							challenge = getHeader(resp, "Proxy-Authenticate")
						}
						auth, err := digestAuth(challenge, "INVITE", reqURI,
							res.trunk.user(), res.trunk.cfg.Password)
						if err == nil {
							authAttempts++
							s.removePending(branch)
							sendInvite(auth)
							continue
						}
					}
					// Second challenge (or unparsable): hand the real
					// status to the caller — it was absorbed until now.
					m.respond(s.relayedResponse(resp, req))
					s.removeCall(callID)
					s.removePending(branch)
					return
				}
				if resp.StatusCode >= 200 {
					// A successful pickup of a parked call releases the
					// parked dialog (GOBELISK-12).
					if resp.StatusCode < 300 && res.parked && !res.parkEmpty {
						s.releasePark(res.parkSlot, "picked up")
					}
					if resp.StatusCode >= 300 {
						s.removeCall(callID)
					}
					return
				}
				// 180/183: keep waiting — a provisional response must
				// never trigger a duplicate INVITE.
				continue
			case <-noAnswer:
				// An answer racing the timer wins (GOBELISK-15).
				select {
				case resp := <-notify:
					if resp.StatusCode >= 200 {
						if resp.StatusCode >= 300 {
							s.removeCall(callID)
						}
						return
					}
				default:
				}
				s.log.Info().
					Str("callID", callID).
					Str("callee", res.calleeExt).
					Str("to", res.fwd.NoAnswer).
					Msg("no answer, forwarding")
				s.cancelForwardedInvite(reqURI, addr, branch, req, calleeFrom)
				s.removePending(branch)
				dialed = res.fwd.NoAnswer
				hops++
				continue routing
			case <-call.cancelCh:
				// The caller cancelled: answer the INVITE with 487 and stop
				// waiting (GOBELISK-49 status / handler cleanup).
				m.respond(buildResponse(req, 487, "Request Terminated", nil, ""))
				s.removePending(branch)
				s.removeCall(callID)
				return
			case <-s.doneCh:
				s.removePending(branch)
				s.removeCall(callID)
				return
			case <-legTimer:
				m.respond(buildResponse(req, 408, "Request Timeout", nil, ""))
				s.removeCall(callID)
				s.removePending(branch)
				return
			case <-overall:
				m.respond(buildResponse(req, 408, "Request Timeout", nil, ""))
				s.removeCall(callID)
				s.removePending(branch)
				return
			}
		}
	}
}

// handleRingGroupInvite forks an incoming INVITE to the available members of a
// ring group and bridges the caller to the first member that answers.
func (s *Server) handleRingGroupInvite(m sipMsg, name, calleeFrom string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	group := s.dialPlan.RingGroups[name]
	if group == nil {
		s.log.Warn().Str("group", name).Msg("unknown ring group")
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	// Only registered members that are not already in a call and without DND
	// can ring (GOBELISK-14).
	var members []*Registration
	for _, ext := range group.Members {
		if s.dndEnabled(ext) {
			s.log.Debug().Str("ext", ext).Str("group", name).Msg("skipping DND ring group member")
			continue
		}
		if s.extBusy(ext) {
			s.log.Debug().Str("ext", ext).Str("group", name).Msg("skipping busy ring group member")
			continue
		}
		if reg := s.getReg(ext); reg != nil && reg.Addr != nil {
			members = append(members, reg)
		}
	}
	if len(members) == 0 {
		s.log.Info().Str("group", name).Msg("ring group has no available members")
		m.respond(buildResponse(req, 480, "Temporarily Unavailable", nil, ""))
		return
	}

	order := s.ringState.Order(name, group.Strategy, registrationExts(members))
	byExt := make(map[string]*Registration, len(members))
	for _, reg := range members {
		byExt[reg.Ext] = reg
	}
	ordered := make([]*Registration, 0, len(order))
	for _, ext := range order {
		if reg := byExt[ext]; reg != nil {
			ordered = append(ordered, reg)
		}
	}

	s.log.Info().Str("callID", callID).Str("group", name).Str("strategy", string(group.Strategy)).Int("members", len(ordered)).Msg("ring group call")

	m.respond(buildResponse(req, 100, "Trying", nil, ""))

	call := &Call{
		CallID:        callID,
		CallerAddr:    m.addr,
		Group:         name,
		CallerExt:     userFromURI(getHeader(req, "From")),
		CallerTag:     tagOf(getHeader(req, "From")),
		CallerContact: getHeader(req, "Contact"),
		calleeFrom:    calleeFrom,
		extraHeaders:  m.extraHeaders,
		ringCh:        make(chan ringBranchResp, 256),
		cancelCh:      make(chan struct{}),
	}
	s.callMu.Lock()
	s.calls[callID] = call
	s.callMu.Unlock()

	answered := false
	defer func() {
		if !answered {
			s.removeCall(callID)
		}
	}()

	var winner *ringBranch
	var winnerResp *sip.RawMessage
	switch group.Strategy {
	case dialplan.StrategyRoundRobin, dialplan.StrategyLeastRecent, dialplan.StrategyRandom:
		winner, winnerResp = s.ringSequential(m, call, ordered)
	default:
		winner, winnerResp = s.ringSimultaneous(m, call, ordered)
	}

	if winner == nil {
		s.cancelRingBranches(req, call, nil)
		if call.canceled() {
			// The caller hung up; the CANCEL exchange already answered it.
			return
		}
		s.log.Info().Str("callID", callID).Str("group", name).Msg("ring group call went unanswered")
		m.respond(buildResponse(req, 480, "Temporarily Unavailable", nil, ""))
		return
	}

	// Everyone else stops ringing; the caller is bridged to the winner.
	s.cancelRingBranches(req, call, winner)
	call.clearBranches()

	answered = true
	s.bridgeRingWinner(call, winner)
	s.ringState.MarkAnswered(name, winner.Ext)

	s.log.Info().Str("callID", callID).Str("group", name).Str("callee", winner.Ext).Msg("ring group answered")
	call.setCalleeIdentity(getHeader(winnerResp, "To"), getHeader(winnerResp, "Contact"))
	m.respond(s.relayedResponse(winnerResp, req))
}

// ringSimultaneous rings all members at once and returns the first to answer.
func (s *Server) ringSimultaneous(m sipMsg, call *Call, members []*Registration) (*ringBranch, *sip.RawMessage) {
	return s.ringSimultaneousFor(m, call, members, s.ringTimeout())
}

// ringSimultaneousFor is ringSimultaneous with an explicit ring timeout, used
// by queues that configure their own (GOBELISK-42).
func (s *Server) ringSimultaneousFor(m sipMsg, call *Call, members []*Registration, ringTimeout time.Duration) (*ringBranch, *sip.RawMessage) {
	req := m.msg

	pending := 0
	for _, reg := range members {
		s.sendRingInvite(req, call, reg)
		pending++
	}

	timeout := time.After(ringTimeout)
	ringing := false
	for pending > 0 {
		select {
		case r := <-call.ringCh:
			switch code := r.resp.StatusCode; {
			case code < 180:
				// 100 Trying, keep waiting.
			case code == 180 || code == 183:
				if !ringing {
					m.respond(buildResponse(req, 180, "Ringing", nil, ""))
					ringing = true
				}
			case code >= 200 && code < 300:
				return r.branch, r.resp
			case code >= 300:
				pending--
			}
		case <-call.cancelCh:
			return nil, nil
		case <-s.doneCh:
			return nil, nil
		case <-timeout:
			return nil, nil
		}
	}
	return nil, nil
}

// ringSequential rings one member at a time, in the order given by the
// strategy, and moves on when a member does not answer in time or rejects the
// call.
func (s *Server) ringSequential(m sipMsg, call *Call, members []*Registration) (*ringBranch, *sip.RawMessage) {
	return s.ringSequentialFor(m, call, members, s.ringTimeout())
}

// ringSequentialFor is ringSequential with an explicit ring timeout, used by
// queues that configure their own (GOBELISK-42).
func (s *Server) ringSequentialFor(m sipMsg, call *Call, members []*Registration, ringTimeout time.Duration) (*ringBranch, *sip.RawMessage) {
	req := m.msg
	ringing := false

	for _, reg := range members {
		br := s.sendRingInvite(req, call, reg)
		deadline := time.After(ringTimeout)
		next := false
		final := false

		for !next {
			select {
			case r := <-call.ringCh:
				if r.branch != br {
					continue
				}
				switch code := r.resp.StatusCode; {
				case code < 180:
					// 100 Trying, keep waiting.
				case code == 180 || code == 183:
					if !ringing {
						m.respond(buildResponse(req, 180, "Ringing", nil, ""))
						ringing = true
					}
				case code >= 200 && code < 300:
					return br, r.resp
				case code >= 300:
					final = true
					next = true
				}
			case <-call.cancelCh:
				return nil, nil
			case <-s.doneCh:
				return nil, nil
			case <-deadline:
				next = true
			}
		}
		// Only still-ringing branches need a CANCEL.
		if !final {
			s.cancelRingBranch(req, br, call.calleeFrom)
		}
	}
	return nil, nil
}

// sendRingInvite forks an INVITE to one ring group member.
func (s *Server) sendRingInvite(req *sip.RawMessage, call *Call, reg *Registration) *ringBranch {
	branch := fmt.Sprintf("z9hG4bK%d", time.Now().UnixNano())
	serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
	br := &ringBranch{Ext: reg.Ext, Addr: reg.Addr, Via: branch}
	call.addBranch(br)

	uri := fmt.Sprintf("sip:%s@%s", reg.Ext, reg.Addr.String())
	hdrs := make(map[string]string, len(call.extraHeaders)+3)
	for k, v := range call.extraHeaders {
		hdrs[k] = v
	}
	hdrs["Via"] = serverVia
	hdrs["Contact"] = fmt.Sprintf("<sip:server@%s:%d>", s.host, s.port)
	// Forked INVITEs are callee legs: they present the manipulated caller
	// ID like any other callee dialog (GOBELISK-23).
	if call.calleeFrom != "" {
		hdrs["From"] = call.calleeFrom
	}
	msg := buildRequest("INVITE", uri, req, hdrs, req.Body)

	s.log.Debug().Str("callID", call.CallID).Str("callee", reg.Ext).Msg("ringing group member")
	s.sendRaw(reg.Addr, msg)
	return br
}

// cancelRingBranch stops one ringing branch. from mirrors the From of the
// forked INVITE it cancels (GOBELISK-23).
func (s *Server) cancelRingBranch(req *sip.RawMessage, br *ringBranch, from string) {
	if br == nil || br.Addr == nil {
		return
	}
	serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, br.Via)
	uri := fmt.Sprintf("sip:%s@%s", br.Ext, br.Addr.String())
	hdrs := map[string]string{"Via": serverVia}
	if from != "" {
		hdrs["From"] = from
	}
	msg := buildRequest("CANCEL", uri, req, hdrs, "")
	s.sendRaw(br.Addr, msg)
}

// cancelRingBranches stops every ringing branch except keep.
func (s *Server) cancelRingBranches(req *sip.RawMessage, call *Call, keep *ringBranch) {
	for _, br := range call.branchesSnapshot() {
		if br == keep {
			continue
		}
		s.cancelRingBranch(req, br, call.calleeFrom)
	}
}

// bridgeRingWinner makes the winner of a ring group the callee of the call so
// that ACK, BYE and in-dialog requests are routed to it.
func (s *Server) bridgeRingWinner(call *Call, winner *ringBranch) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	call.CalleeExt = winner.Ext
	call.CalleeAddr = winner.Addr
	call.Answered = true
	if call.AnswerTime.IsZero() {
		call.AnswerTime = time.Now()
	}
}

func (s *Server) handleAck(m sipMsg) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	call := s.getCall(callID)
	if call == nil {
		// best effort: try to route by target? Just log.
		s.log.Debug().Str("callID", callID).Msg("ACK for unknown call")
		return
	}
	if call.Virtual {
		// The server is the only far side; the ACK ends the transaction
		// here and has nowhere to go (GOBELISK-12).
		return
	}
	// Route by dialog leg: the UAC that sent the INVITE (re-INVITE included)
	// sends the ACK, so it must reach the opposite leg (GOBELISK-10).
	leg := call.legOf(m)
	if leg == "" {
		s.log.Debug().Str("callID", callID).Msg("ACK from unknown party")
		return
	}
	other := call.otherAddr(leg)
	if other == nil {
		return
	}
	uri := call.remoteTarget(otherLeg(leg))
	if uri == "" {
		uri = req.Target
	}
	branch := newBranch()
	serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
	hdrs := map[string]string{"Via": serverVia}
	// Requests forwarded to the callee leg present the manipulated caller
	// ID, matching the INVITE that created that dialog (GOBELISK-23).
	if leg == "caller" && call.calleeFrom != "" {
		hdrs["From"] = call.calleeFrom
	}
	msg := buildRequest("ACK", uri, req, hdrs, "")
	s.sendRaw(other, msg)
}

func (s *Server) handleBye(m sipMsg) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	call := s.getCall(callID)
	// respond 200 to sender
	m.respond(buildResponse(req, 200, "OK", nil, ""))

	if call != nil {
		// The parked party hung up: free the slot instead of forwarding —
		// the server is the far side of this dialog (GOBELISK-12).
		if call.Virtual {
			if slot, ok := s.freeParkByCallID(callID); ok {
				s.log.Info().Str("callID", callID).Int("slot", slot).Msg("parked call hung up")
			}
			call.closeCancel()
			s.removeCall(callID)
			return
		}
		// Still ringing a group: stop the forks instead of forwarding.
		if call.CalleeAddr == nil {
			call.cancel()
			s.cancelRingBranches(req, call, nil)
			s.removeCall(callID)
			return
		}
		// Forward to the other party; the dialog tags identify the sender,
		// the source address is the fallback (GOBELISK-10).
		leg := call.legOf(m)
		var other *net.UDPAddr
		var targetLeg string
		switch leg {
		case "caller":
			other, targetLeg = call.CalleeAddr, "callee"
		case "callee":
			other, targetLeg = call.CallerAddr, "caller"
		default:
			if m.addr.String() == call.CallerAddr.String() {
				other, targetLeg = call.CalleeAddr, "callee"
			} else {
				other, targetLeg = call.CallerAddr, "caller"
			}
		}
		if other != nil {
			uri := call.remoteTarget(targetLeg)
			if uri == "" {
				uri = req.Target
			}
			if uri == "" {
				uri = getHeader(req, "Request-URI")
			}
			branch := newBranch()
			serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
			hdrs := map[string]string{"Via": serverVia}
			// A BYE toward the callee leg keeps the caller ID the callee
			// saw when the dialog was created (GOBELISK-23).
			if targetLeg == "callee" && call.calleeFrom != "" {
				hdrs["From"] = call.calleeFrom
			}
			msg := buildRequest("BYE", uri, req, hdrs, "")
			s.sendRaw(other, msg)
		}
		s.removeCall(callID)
	}
}

func (s *Server) handleCancel(m sipMsg) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	m.respond(buildResponse(req, 200, "OK", nil, ""))

	call := s.getCall(callID)
	if call != nil {
		// Still ringing a group: stop every fork.
		if call.CalleeAddr == nil {
			call.cancel()
			s.cancelRingBranches(req, call, nil)
			s.removeCall(callID)
			return
		}
		// forward CANCEL to callee
		branch := fmt.Sprintf("z9hG4bK%d", time.Now().UnixNano())
		serverVia := fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
		uri := fmt.Sprintf("sip:%s@%s", call.CalleeExt, call.CalleeAddr.String())
		hdrs := map[string]string{"Via": serverVia}
		if call.calleeFrom != "" {
			hdrs["From"] = call.calleeFrom
		}
		msg := buildRequest("CANCEL", uri, req, hdrs, "")
		s.sendRaw(call.CalleeAddr, msg)

		// Mark the call cancelled so the CDR shows the caller's intent, not a
		// timeout (GOBELISK-49).
		call.cancel()
		s.removeCall(callID)
	}
}

func (s *Server) routeResponse(m sipMsg) {
	resp := m.msg

	// Responses to outbound trunk requests (REGISTER, OPTIONS) are routed
	// by their branch (GOBELISK-25).
	if s.routeTrunkResponse(resp) {
		return
	}

	// Responses to requests we forwarded (initial INVITE, re-INVITE, UPDATE)
	// go back to the leg that asked for them (GOBELISK-10).
	if tx := s.lookupPendingBranch(topViaBranch(getHeader(resp, "Via"))); tx != nil {
		s.relayPending(tx, resp)
		return
	}

	callID := getHeader(resp, "Call-ID")
	call := s.getCall(callID)
	if call == nil {
		s.log.Debug().Str("callID", callID).Int("code", resp.StatusCode).Msg("unmatched response")
		return
	}

	// Ring group responses are matched to the forked INVITE via its branch.
	if br := call.branchForVia(getHeader(resp, "Via")); br != nil {
		select {
		case call.ringCh <- ringBranchResp{branch: br, resp: resp}:
		default:
			s.log.Debug().Str("callID", callID).Str("ext", br.Ext).Int("code", resp.StatusCode).Msg("ring branch response dropped")
		}
		return
	}

	s.log.Debug().Str("callID", callID).Int("code", resp.StatusCode).Msg("response with no pending transaction")
}

// ---- helpers ----

func (s *Server) getReg(ext string) *Registration {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	r, ok := s.regs[ext]
	if !ok {
		return nil
	}
	if time.Now().After(r.Expires) {
		delete(s.regs, ext)
		return nil
	}
	return r
}

func (s *Server) getCall(id string) *Call {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	return s.calls[id]
}

// extBusy reports whether an extension is currently in an established call.
func (s *Server) extBusy(ext string) bool {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	for _, c := range s.calls {
		if c.Answered && c.CalleeExt == ext {
			return true
		}
	}
	return false
}

// markAnswered marks a call as established.
func (s *Server) markAnswered(call *Call) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	call.Answered = true
	if call.AnswerTime.IsZero() {
		call.AnswerTime = time.Now()
	}
}

// callWaitingEnabled reports whether ext accepts a second call.
func (s *Server) callWaitingEnabled(ext string) bool {
	cfg := s.config()
	return cfg != nil && cfg.CallWaitingEnabled(ext)
}

// ringTimeout is how long a ring group member rings.
func (s *Server) ringTimeout() time.Duration {
	if cfg := s.config(); cfg != nil {
		return cfg.RingTimeout()
	}
	return 20 * time.Second
}

// finishCall tears down a call exactly once: the media path and the CDR.
func (s *Server) finishCall(c *Call) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.removed {
		c.mu.Unlock()
		return
	}
	c.removed = true
	overflowed := c.Overflowed
	c.mu.Unlock()

	c.closeMediaRelay()
	rec := callSummary(c)
	c.closeCancel()
	s.exportCDRRecord(c.CallID, rec)
	s.evalCallEndRule(c, rec)

	// Queue bookkeeping: an unanswered queue call that did not overflow was
	// abandoned by the caller; an answered one starts the agent's wrap-up
	// (GOBELISK-45/46).
	if c.Queue != "" {
		if !c.Answered && !overflowed {
			s.queueStats.abandoned(c.Queue, time.Since(c.StartTime))
		}
		if c.Answered {
			if cfg := s.config(); cfg != nil {
				if q := cfg.Queue(c.Queue); q != nil {
					s.agents.startWrapUp(c.CalleeExt, q.WrapUp())
				}
			}
		}
	}

	// Only the goroutine that finished the call removes it, and only after
	// the CDR is written: seeing the call gone means its record exists.
	s.callMu.Lock()
	if s.calls[c.CallID] == c {
		delete(s.calls, c.CallID)
	}
	s.callMu.Unlock()
}

func (s *Server) removeCall(id string) {
	s.callMu.Lock()
	call := s.calls[id]
	s.callMu.Unlock()
	s.finishCall(call)
}

func (s *Server) sendRaw(addr *net.UDPAddr, msg string) {
	if s.conn == nil || addr == nil {
		s.log.Error().Msg("cannot send: no conn/addr")
		return
	}
	_, err := s.conn.WriteToUDP([]byte(msg), addr)
	if err != nil {
		s.log.Error().Err(err).Msg("send failed")
	}
}

func (s *Server) sendResponse(addr *net.UDPAddr, msg string) {
	s.sendRaw(addr, msg)
}

// ---- message builders ----

func getHeader(rm *sip.RawMessage, name string) string {
	if rm == nil {
		return ""
	}
	for k, v := range rm.Headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// topViaBranch extracts the branch parameter from the topmost Via header.
func topViaBranch(via string) string {
	if i := strings.Index(via, ","); i >= 0 {
		via = via[:i]
	}
	for _, part := range strings.Split(via, ";") {
		part = strings.TrimSpace(part)
		if len(part) >= 7 && strings.EqualFold(part[:7], "branch=") {
			return strings.TrimSpace(part[7:])
		}
	}
	return ""
}

// registrationExts returns the extension numbers of the given registrations.
func registrationExts(regs []*Registration) []string {
	out := make([]string, 0, len(regs))
	for _, reg := range regs {
		out = append(out, reg.Ext)
	}
	return out
}

func userFromURI(uri string) string {
	uri = strings.TrimSpace(uri)
	uri = strings.Trim(uri, "<>")
	if !strings.Contains(uri, "@") {
		return ""
	}
	if i := strings.Index(strings.ToLower(uri), "sip:"); i >= 0 {
		uri = uri[i+4:]
	}
	if i := strings.Index(uri, "@"); i >= 0 {
		uri = uri[:i]
	}
	if i := strings.Index(uri, ";"); i >= 0 {
		uri = uri[:i]
	}
	if i := strings.Index(uri, ">"); i >= 0 {
		uri = uri[:i]
	}
	return strings.TrimSpace(uri)
}

func parseContactAddr(contact string) *net.UDPAddr {
	re := regexp.MustCompile(`sip:[^@]+@([^;>]+)`)
	m := re.FindStringSubmatch(contact)
	hostport := ""
	if len(m) > 1 {
		hostport = strings.TrimSpace(m[1])
	}
	if hostport == "" {
		// maybe no sip:
		hostport = strings.TrimSpace(contact)
	}
	if hostport == "" {
		return nil
	}
	if !strings.Contains(hostport, ":") {
		hostport += ":5060"
	}
	addr, err := net.ResolveUDPAddr("udp", hostport)
	if err != nil {
		return nil
	}
	return addr
}

func buildResponse(req *sip.RawMessage, code int, reason string, extra map[string]string, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", code, reason)
	if v := getHeader(req, "Via"); v != "" {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	}
	if v := getHeader(req, "From"); v != "" {
		fmt.Fprintf(&b, "From: %s\r\n", v)
	}
	to := getHeader(req, "To")
	if v, ok := extra["To"]; ok {
		fmt.Fprintf(&b, "To: %s\r\n", v)
	} else if to != "" {
		fmt.Fprintf(&b, "To: %s\r\n", to)
	}
	if v := getHeader(req, "Call-ID"); v != "" {
		fmt.Fprintf(&b, "Call-ID: %s\r\n", v)
	}
	if v := getHeader(req, "CSeq"); v != "" {
		fmt.Fprintf(&b, "CSeq: %s\r\n", v)
	}
	for k, v := range extra {
		if k == "To" {
			continue // already written above
		}
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if body != "" {
		ct := "application/sdp"
		fmt.Fprintf(&b, "Content-Type: %s\r\n", ct)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	b.WriteString("\r\n")
	if body != "" {
		b.WriteString(body)
	}
	return b.String()
}

// buildResponseFromRaw relays resp to the sender of req, rebuilding the Via
// path from req. contactOverride, when non-empty and resp is a 2xx, replaces
// the Contact so both dialog legs keep addressing this server (GOBELISK-10).
func buildResponseFromRaw(resp *sip.RawMessage, req *sip.RawMessage, contactOverride string) string {
	return buildResponseFromRawBody(resp, req, contactOverride, resp.Body)
}

// buildResponseFromRawBody is buildResponseFromRaw with a replacement body,
// used when the media relay rewrites SDP on the way back (GOBELISK-52).
func buildResponseFromRawBody(resp *sip.RawMessage, req *sip.RawMessage, contactOverride, body string) string {
	return buildResponseFromRawExtra(resp, req, contactOverride, body, nil)
}

// buildResponseFromRawExtra relays resp to req's sender while applying any
// custom headers produced by on_response rules.
func buildResponseFromRawExtra(resp *sip.RawMessage, req *sip.RawMessage, contactOverride, body string, extraHeaders map[string]string) string {
	code := resp.StatusCode
	reason := resp.StatusDesc

	var b strings.Builder
	fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", code, reason)

	if v := getHeader(req, "Via"); v != "" {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	}

	// The response goes back to the sender of req, so it must carry req's
	// From verbatim (RFC 3261 §8.2.6.2) — resp's copy only matters when req
	// has none. This keeps caller ID manipulation on the callee leg from
	// leaking into responses to the caller (GOBELISK-23).
	from := getHeader(req, "From")
	if from == "" {
		from = getHeader(resp, "From")
	}
	fmt.Fprintf(&b, "From: %s\r\n", from)

	to := getHeader(resp, "To")
	if to == "" {
		to = getHeader(req, "To")
	}
	fmt.Fprintf(&b, "To: %s\r\n", to)

	callid := getHeader(resp, "Call-ID")
	if callid == "" {
		callid = getHeader(req, "Call-ID")
	}
	fmt.Fprintf(&b, "Call-ID: %s\r\n", callid)

	cseq := getHeader(resp, "CSeq")
	if cseq == "" {
		cseq = getHeader(req, "CSeq")
	}
	fmt.Fprintf(&b, "CSeq: %s\r\n", cseq)

	if v := getHeaderRawMap(extraHeaders, "Contact"); v != "" {
		fmt.Fprintf(&b, "Contact: %s\r\n", v)
	} else if contactOverride != "" && code >= 200 && code < 300 {
		fmt.Fprintf(&b, "Contact: %s\r\n", contactOverride)
	} else if v := getHeader(resp, "Contact"); v != "" {
		fmt.Fprintf(&b, "Contact: %s\r\n", v)
	}
	if v := getHeaderRawMap(extraHeaders, "Record-Route"); v != "" {
		fmt.Fprintf(&b, "Record-Route: %s\r\n", v)
	} else if v := getHeader(resp, "Record-Route"); v != "" {
		fmt.Fprintf(&b, "Record-Route: %s\r\n", v)
	}
	for k, v := range extraHeaders {
		switch strings.ToLower(k) {
		case "via", "from", "to", "call-id", "cseq", "contact", "record-route", "content-length":
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}

	if body != "" {
		ct := getHeader(resp, "Content-Type")
		if ct == "" {
			ct = "application/sdp"
		}
		fmt.Fprintf(&b, "Content-Type: %s\r\n", ct)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	b.WriteString("\r\n")
	if body != "" {
		b.WriteString(body)
	}
	return b.String()
}

// localIP returns a non-loopback IPv4 address for this machine, if available.
func localIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	localAddr := conn.LocalAddr().(*net.UDPAddr)
	if localAddr.IP.IsLoopback() {
		return "127.0.0.1"
	}
	return localAddr.IP.String()
}

func buildRequest(method, uri string, orig *sip.RawMessage, overrides map[string]string, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s SIP/2.0\r\n", method, uri)

	if v, ok := overrides["Via"]; ok {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	} else if v := getHeader(orig, "Via"); v != "" {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	}

	if v, ok := overrides["Max-Forwards"]; ok {
		fmt.Fprintf(&b, "Max-Forwards: %s\r\n", v)
	} else {
		fmt.Fprintf(&b, "Max-Forwards: 70\r\n")
	}

	if v, ok := overrides["From"]; ok && v != "" {
		fmt.Fprintf(&b, "From: %s\r\n", v)
	} else if v := getHeader(orig, "From"); v != "" {
		fmt.Fprintf(&b, "From: %s\r\n", v)
	}
	if v := getHeader(orig, "To"); v != "" {
		fmt.Fprintf(&b, "To: %s\r\n", v)
	}
	if v := getHeader(orig, "Call-ID"); v != "" {
		fmt.Fprintf(&b, "Call-ID: %s\r\n", v)
	}

	cseq := getHeader(orig, "CSeq")
	parts := strings.Fields(cseq)
	if len(parts) >= 1 {
		cseq = parts[0] + " " + method
	} else {
		cseq = "1 " + method
	}
	fmt.Fprintf(&b, "CSeq: %s\r\n", cseq)

	if v, ok := overrides["Contact"]; ok {
		fmt.Fprintf(&b, "Contact: %s\r\n", v)
	}

	// Any other supplied header (for example Alert-Info) is passed through.
	for k, v := range overrides {
		switch k {
		case "Via", "Max-Forwards", "Contact", "From":
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}

	// End-to-end headers that must survive forwarding: transfers (RFC 5589 /
	// 3891), event packages (NOTIFY) and extension negotiation (GOBELISK-11).
	for _, name := range []string{"Refer-To", "Referred-By", "Replaces", "Event",
		"Subscription-State", "Allow-Events", "Require"} {
		if _, ok := overrides[name]; ok {
			continue
		}
		if v := getHeader(orig, name); v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", name, v)
		}
	}

	if body != "" {
		if ct := getHeader(orig, "Content-Type"); ct != "" {
			// Carry the original content type (application/sipfrag, text/plain...)
			fmt.Fprintf(&b, "Content-Type: %s\r\n", ct)
		} else {
			fmt.Fprintf(&b, "Content-Type: application/sdp\r\n")
		}
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	b.WriteString("\r\n")
	if body != "" {
		b.WriteString(body)
	}
	return b.String()
}
