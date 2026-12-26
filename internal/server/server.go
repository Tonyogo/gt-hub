package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/agent"
	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/terminal"
	"github.com/Tonyogo/gt-hub/internal/version"
	"github.com/Tonyogo/gt-hub/internal/web"
)

type Option func(*serverOptions)

type serverOptions struct {
	cronDir         string
	scriptsDir      string
	releaseCacheDir string
	localAgentStore *config.Store
}

func WithCronDir(dir string) Option {
	return func(o *serverOptions) { o.cronDir = dir }
}

func WithScriptsDir(dir string) Option {
	return func(o *serverOptions) { o.scriptsDir = dir }
}

func WithReleaseCacheDir(dir string) Option {
	return func(o *serverOptions) { o.releaseCacheDir = dir }
}

func WithLocalAgentStore(store *config.Store) Option {
	return func(o *serverOptions) { o.localAgentStore = store }
}

type Server struct {
	cfg       config.HubConfig
	startTime time.Time

	hm           *terminal.HostManager
	logSvc       *terminal.LogService
	execBridge   *terminal.ExecBridge
	callbackSvc  *terminal.ExecCallbackService
	execSvc      *terminal.ExecService
	fileSvc      *terminal.FileService
	cronSvc      *terminal.CronService
	proxyBridge  *terminal.ProxyBridge
	forwardProxy *terminal.HTTPForwardProxy
	mcpAdapter   *terminal.DirectMCPAdapter

	rateLimiter *AuthRateLimiter
	tickets     *TicketManager
	auth        *AuthModule
	scripts     *ScriptService
	releases    *ReleaseService
	downloads   *DownloadHandler
	wsHub       *wsHub

	handler         http.Handler
	localAgentStore *config.Store

	mu               sync.Mutex
	httpSrv          *http.Server
	localAgentCancel context.CancelFunc
	localAgentDone   chan struct{}
	shuttingDown     bool
}

func New(cfg config.HubConfig, opts ...Option) *Server {
	var o serverOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	if cfg.Host == "" {
		cfg.Host = "0.0.0.0"
	}
	if cfg.TimeZone == "" {
		cfg.TimeZone = config.DefaultTimezone
	}

	hm := terminal.NewHostManager(nil)
	logSvc := terminal.NewLogService()
	execBridge := terminal.NewExecBridge(hm)
	callbackSvc := terminal.NewExecCallbackService(hm)
	callbackSvc.SetLogService(logSvc)
	scripts := NewScriptService(o.scriptsDir)
	scriptLoader := func(name string) (string, error) {
		detail, err := scripts.Get(name)
		if err != nil {
			return "", err
		}
		return detail.Content, nil
	}
	execSvc := terminal.NewExecService(hm, logSvc, callbackSvc, scriptLoader)
	fileSvc := terminal.NewFileService(hm)
	cronSvc := terminal.NewCronService(o.cronDir, cfg.TimeZone, hm)
	proxyBridge := terminal.NewProxyBridge(hm)
	proxyBridge.SetHubSecretKey(cfg.AdminSecretKey)
	mcpAdapter := terminal.NewDirectMCPAdapter(hm, execSvc, fileSvc, cronSvc)

	trustProxy, trustProxyHops := ParseTrustProxyConfig(os.Getenv("TRUST_PROXY"))
	rateLimiter := NewAuthRateLimiter(AuthRateLimiterOptions{
		Window:      time.Minute,
		MaxFailures: 15,
		MaxEntries:  10000,
	})
	tickets := NewTicketManager(30*time.Second, time.Minute)
	authMod := NewAuthModule(AuthConfig{
		SecretKey:      cfg.AdminSecretKey,
		TrustProxy:     trustProxy,
		TrustProxyHops: trustProxyHops,
		RateLimiter:    rateLimiter,
		Tickets:        tickets,
	})

	forwardProxy := terminal.NewHTTPForwardProxy(cfg.ForwardProxyEnabled, cfg.ForwardProxyLanNoAuth, cfg.AdminSecretKey, hm, proxyBridge)
	forwardProxy.SetRateLimiter(rateLimiter)

	releases := NewReleaseService(ReleaseOptions{CacheDir: o.releaseCacheDir})
	downloads := NewDownloadHandler(DownloadHandlerOptions{ReleaseService: releases})

	s := &Server{
		cfg:          cfg,
		startTime:    time.Now(),
		hm:           hm,
		logSvc:       logSvc,
		execBridge:   execBridge,
		callbackSvc:  callbackSvc,
		execSvc:      execSvc,
		fileSvc:      fileSvc,
		cronSvc:      cronSvc,
		proxyBridge:  proxyBridge,
		forwardProxy: forwardProxy,
		mcpAdapter:   mcpAdapter,
		rateLimiter:  rateLimiter,
		tickets:      tickets,
		auth:         authMod,
		scripts:         scripts,
		releases:        releases,
		downloads:       downloads,
		localAgentStore: o.localAgentStore,
	}
	s.wsHub = newWSHub(s)

	mux := http.NewServeMux()
	downloads.RegisterRoutes(mux)
	authMod.RegisterRoutes(mux)
	RegisterScriptRoutes(mux, scripts, authMod.AdminAuthMiddleware)
	RegisterProxyRoutes(mux, s)
	RegisterTerminalRoutes(mux, s)
	s.wsHub.RegisterRoutes(mux)

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		info := version.Get()
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"version": info.Version,
		})
	})

	webHandler := web.DefaultHandler(cfg.EnableUI)
	mux.Handle("/", webHandler)

	var h http.Handler = mux
	h = securityHeadersMiddleware(h)
	h = forwardProxy.WrapHandler(h)
	s.handler = h
	return s
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")

		rawAncestors := strings.TrimSpace(os.Getenv("GT_FRAME_ANCESTORS"))
		isStrict := os.Getenv("GT_STRICT_FRAME_ANCESTORS") == "true"
		if rawAncestors != "" {
			tokens := strings.FieldsFunc(rawAncestors, func(c rune) bool {
				return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ','
			})
			if len(tokens) > 0 {
				w.Header().Set("Content-Security-Policy", "frame-ancestors 'self' "+strings.Join(tokens, " "))
			} else {
				w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
			}
		} else if isStrict {
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) listenPort() int {
	if s.cfg.Port > 0 {
		return s.cfg.Port
	}
	return 8000
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) HostManager() *terminal.HostManager {
	return s.hm
}

func ValidateSecurityConfig(secretKey string) error {
	isProd := os.Getenv("NODE_ENV") == "production" || os.Getenv("GT_ENV") == "production"
	allowInsecure := os.Getenv("GT_ALLOW_INSECURE_NO_AUTH") == "true"
	trimmed := strings.TrimSpace(secretKey)
	if isProd && (trimmed == "" || trimmed == config.DefaultAdminSecretKey) {
		if allowInsecure {
			log.Printf("[Security] WARNING: Default or empty GT_KEY in production! Insecure access explicitly enabled via GT_ALLOW_INSECURE_NO_AUTH=true.")
			return nil
		}
		return fmt.Errorf("default or empty GT_KEY (%q) is not allowed in production mode; set GT_KEY to a strong secret or set GT_ALLOW_INSECURE_NO_AUTH=true to explicitly allow insecure access", config.DefaultAdminSecretKey)
	}
	if trimmed == "" || trimmed == config.DefaultAdminSecretKey {
		log.Printf("[Security] Notice: Using default GT_KEY (%q). Set GT_KEY for production deployments.", config.DefaultAdminSecretKey)
	}
	return nil
}

func localLanIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				if v4 := ipnet.IP.To4(); v4 != nil {
					return v4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

func localAgentServerURL(ln net.Listener, configuredHost string) string {
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return ""
	}
	port := strconv.Itoa(tcpAddr.Port)
	host := strings.Trim(strings.TrimSpace(configuredHost), "[]")
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsUnspecified() {
			return "http://" + net.JoinHostPort(ip.String(), port)
		}
		if ip.To4() == nil {
			return "http://" + net.JoinHostPort("::1", port)
		}
		return "http://" + net.JoinHostPort("127.0.0.1", port)
	}
	if tcpAddr.IP != nil && !tcpAddr.IP.IsUnspecified() {
		return "http://" + net.JoinHostPort(tcpAddr.IP.String(), port)
	}
	if tcpAddr.IP != nil && tcpAddr.IP.To4() == nil {
		return "http://" + net.JoinHostPort("::1", port)
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port)
}

func (s *Server) startLocalAgent(parentCtx context.Context, serverURL string) {
	if !s.cfg.LocalAgentEnabled || serverURL == "" {
		return
	}
	store := s.localAgentStore
	if store == nil {
		store = config.NewStore(filepath.Join(config.DefaultStore().ConfigDir(), "local-agent"))
	}
	agentCtx, agentCancel := context.WithCancel(parentCtx)
	done := make(chan struct{})

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		agentCancel()
		return
	}
	s.localAgentCancel = agentCancel
	s.localAgentDone = done
	s.mu.Unlock()

	log.Printf("[LocalAgent] Starting embedded local agent connecting to %s", serverURL)
	go func() {
		defer close(done)
		err := agent.RunDaemon(agentCtx, agent.DaemonStartOpts{
			Server:   serverURL,
			Key:      s.cfg.AdminSecretKey,
			Embedded: true,
			Store:    store,
			Stdout:   os.Stdout,
			Stderr:   os.Stderr,
		})
		if err != nil && agentCtx.Err() == nil {
			log.Printf("[LocalAgent] Embedded local agent exited with error: %v", err)
		}
	}()
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ValidateSecurityConfig(s.cfg.AdminSecretKey); err != nil {
		return err
	}

	addr := fmt.Sprintf("%s:%d", s.cfg.Host, s.listenPort())
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 30 * time.Second,
	}

	s.mu.Lock()
	s.httpSrv = srv
	s.mu.Unlock()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	lanIP := localLanIP()
	log.Printf("gt-hub server is running on http://%s", addr)
	log.Printf("[Server] Local:   http://127.0.0.1:%d", s.listenPort())
	log.Printf("[Server] Network: http://%s:%d", lanIP, s.listenPort())
	log.Printf("[Config] Server timezone configured as: %s", s.cfg.TimeZone)
	log.Printf("WebSocket endpoints enabled: /api/terminal/ws, /api/terminal/agent-ws, /api/terminal/exec-ws")
	log.Printf("HTTP/HTTPS forward proxy enabled=%v (LAN no-auth=%v)", s.cfg.ForwardProxyEnabled, s.cfg.ForwardProxyLanNoAuth)
	log.Printf("[LocalAgent] Embedded local agent enabled=%v", s.cfg.LocalAgentEnabled)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	s.startLocalAgent(sigCtx, localAgentServerURL(ln, s.cfg.Host))

	select {
	case serveErr := <-errCh:
		_ = s.Shutdown(5 * time.Second)
		return serveErr
	case <-sigCtx.Done():
		_ = s.Shutdown(5 * time.Second)
		<-errCh
		return nil
	}
}

func (s *Server) Shutdown(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	s.mu.Lock()
	s.shuttingDown = true
	cancelAgent := s.localAgentCancel
	agentDone := s.localAgentDone
	s.localAgentCancel = nil
	s.localAgentDone = nil
	s.mu.Unlock()

	if cancelAgent != nil {
		cancelAgent()
	}

	s.forwardProxy.CloseAll()
	s.wsHub.CloseAllClients(websocket.StatusGoingAway, "Server shutting down")
	s.tickets.Close()
	s.callbackSvc.ClearAll()

	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()

	var srvErr error
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		srvErr = srv.Shutdown(ctx)
		cancel()
	}

	if agentDone != nil {
		timer := time.NewTimer(timeout)
		select {
		case <-agentDone:
			timer.Stop()
		case <-timer.C:
			log.Printf("[LocalAgent] Timed out waiting for embedded local agent shutdown after %s", timeout)
		}
	}

	s.hm.Close()
	return srvErr
}
