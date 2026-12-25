package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/server"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

var loginTmpl = template.Must(template.New("login").Parse(loginHTML))
var indexTmpl = template.Must(template.New("index").Parse(indexHTML))
var faviconTmpl = template.Must(template.New("favicon").Parse(faviconSVG))

type loginData struct {
	Error       bool
	Expired     bool
	CSRFToken   string
	Version     string
	Year        int
	StationName string
	PrimaryCSS  template.CSS
}

type indexData struct {
	CSRFToken   string
	Year        int
	StationName string
	PrimaryCSS  template.CSS
}

// Server handles HTTP requests and WebSocket connections.
type Server struct {
	config     *config.Config
	encoder    *encoder.Encoder
	sessions   *server.SessionManager
	version    *VersionChecker
	httpServer *http.Server

	// WebSocket broadcast channels
	wsClients       map[chan []byte]struct{}
	wsClientsMu     sync.RWMutex
	wsBroadcastOnce sync.Once
}

// NewServer creates a Server with the given configuration and encoder.
func NewServer(cfg *config.Config, enc *encoder.Encoder) *Server {
	return &Server{
		config:    cfg,
		encoder:   enc,
		sessions:  server.NewSessionManager(),
		version:   NewVersionChecker(),
		wsClients: make(map[chan []byte]struct{}),
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// The default origin check applies: Origin must match Host, including the port.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		// The error repeats request headers, so cap it.
		slog.Error("WebSocket upgrade failed", "error", fmt.Sprintf("%.200s", err))
		return
	}

	// Create buffered send channel for thread-safe writes.
	// Only the writer goroutine writes to the connection, preventing race conditions.
	send := make(chan []byte, 16)

	// Register this client for broadcasts, with its status and the whole
	// waveform queued first.
	// Cleanup: unregister before closing so the channel is removed from the map
	// while broadcastShared holds RLock during sends, preventing send-on-closed-channel.
	s.registerWSClient(send)
	defer func() {
		s.unregisterWSClient(send)
		close(send)
	}()

	// Writer goroutine - sole writer to the connection
	go s.runWebSocketWriter(conn, r, send)

	// One process-wide broadcaster feeds all clients; started on first use.
	s.wsBroadcastOnce.Do(func() { go s.runWSBroadcaster() })

	// Read until the client disconnects; the broadcaster delivers all further
	// periodic updates.
	s.runWebSocketReader(conn)
}

// registerWSClient adds send to the broadcast list with the status, the whole
// waveform and a config_changed queued first. The status is built before the
// lock because it reads the upload backlog; a broadcast built meanwhile can
// still follow it with an older verdict until the next status. The waveform
// is built under the lock, so no broadcast comes before it (the browser
// ignores waveform points older than the newest it has). The config_changed
// makes the client reload a configuration that changed before it was
// registered; later changes reach it as broadcasts. The channel has room.
func (s *Server) registerWSClient(send chan []byte) {
	status, statusErr := json.Marshal(s.buildWSRuntime())
	s.wsClientsMu.Lock()
	defer s.wsClientsMu.Unlock()
	levels, levelsErr := json.Marshal(s.levelsMessage(0))
	if err := errors.Join(statusErr, levelsErr); err != nil {
		slog.Error("failed to marshal WebSocket payload", "error", err)
	}
	for _, data := range [][]byte{status, levels, []byte(`{"type":"config_changed"}`)} {
		if data != nil {
			send <- data
		}
	}
	s.wsClients[send] = struct{}{}
}

func (s *Server) unregisterWSClient(send chan []byte) {
	s.wsClientsMu.Lock()
	delete(s.wsClients, send)
	s.wsClientsMu.Unlock()
}

// broadcastConfigChanged notifies all connected WebSocket clients that config has changed.
func (s *Server) broadcastConfigChanged() {
	s.broadcastShared(func() any { return map[string]string{"type": "config_changed"} })
}

// wsWriteTimeout bounds one write, so a client that stops reading cannot keep
// the writer from its next session check.
var wsWriteTimeout = 10 * time.Second

// runWebSocketWriter is the sole writer goroutine for a WebSocket connection.
func (s *Server) runWebSocketWriter(conn *websocket.Conn, r *http.Request, send <-chan []byte) {
	defer func() { _ = conn.CloseNow() }()
	for msg := range send {
		// The upgrade checked the session once; stop when it is logged out or expired.
		if s.sessions.CSRFToken(r) == "" {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), wsWriteTimeout)
		err := conn.Write(ctx, websocket.MessageText, msg)
		cancel()
		if err != nil {
			return
		}
	}
}

func (s *Server) runWebSocketReader(conn *websocket.Conn) {
	for {
		// Read messages to keep connection alive and detect disconnects.
		// Not CloseRead: it closes the connection on any data message, and may
		// then wait on the client without a deadline.
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
	}
}

// runWSBroadcaster builds each periodic WebSocket payload once and fans the
// marshaled bytes out to every connected client, instead of every client
// assembling and marshaling its own identical copy. Started lazily on the
// first WebSocket connection and runs for the process lifetime; it idles
// cheaply while no clients are connected.
func (s *Server) runWSBroadcaster() {
	levelsTicker := time.NewTicker(100 * time.Millisecond) // 10 fps for VU meters
	statusTicker := time.NewTicker(3 * time.Second)        // Status updates every 3s
	defer levelsTicker.Stop()
	defer statusTicker.Stop()

	// Each levels message carries the waveform points since the end of the
	// message three before it, so a client that missed two in a row still gets
	// every point, also after a burst of audio.
	var waveformEnds [3]int // ends of the last three messages, oldest first
	for {
		select {
		case <-levelsTicker.C:
			s.broadcastShared(func() any {
				msg := s.levelsMessage(waveformEnds[0])
				waveformEnds = [3]int{waveformEnds[1], waveformEnds[2], msg.End}
				return msg
			})
		case <-statusTicker.C:
			s.broadcastShared(func() any { return s.buildWSRuntime() })
		}
	}
}

// broadcastShared marshals the payload once and queues the bytes on every
// client channel. The payload is only built when at least one client is
// connected. Full client channels are skipped.
func (s *Server) broadcastShared(build func() any) {
	s.wsClientsMu.RLock()
	clientCount := len(s.wsClients)
	s.wsClientsMu.RUnlock()
	if clientCount == 0 {
		return
	}

	data, err := json.Marshal(build())
	if err != nil {
		slog.Error("failed to marshal WebSocket payload", "error", err)
		return
	}

	s.wsClientsMu.RLock()
	defer s.wsClientsMu.RUnlock()
	for ch := range s.wsClients {
		select {
		case ch <- data:
		default:
			// Channel full, skip this client
		}
	}
}

// levelsMessage returns the audio levels and the waveform points from
// sequence number from on.
func (s *Server) levelsMessage(from int) types.WSLevelsResponse {
	end, points := s.encoder.Waveform(from)
	return types.WSLevelsResponse{Type: "levels", Levels: s.encoder.AudioLevels(), End: end, Points: points}
}

func (s *Server) buildWSRuntime() types.WSRuntimeStatus {
	in := s.observe()
	ready, _ := buildReadyResponse(&in)
	status := in.encoderStatus
	status.StreamCount = len(in.streams)

	return types.WSRuntimeStatus{
		Type:               "status",
		MP3Available:       s.encoder.MP3Available(),
		RecordingAvailable: in.recordingAvailable,
		Encoder:            status,
		StreamStatus:       in.streamStatuses,
		RecorderStatuses:   in.recorderStatuses,
		GraphSecretExpiry:  s.encoder.GraphSecretExpiry(),
		Version:            s.version.Info(),
		EventSeq:           s.encoder.EventSeq(),
		Ready:              ready,
	}
}

// SetupRoutes configures and returns the HTTP handler with all routes.
func (s *Server) SetupRoutes() http.Handler {
	mux := http.NewServeMux()
	auth := s.sessions.AuthMiddleware()
	// Connection tests can wait on a remote endpoint longer than WriteTimeout.
	// Lift the write deadline so the result still reaches the page; each test
	// has its own timeouts.
	connectionTest := func(next http.HandlerFunc) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
			next(w, r)
		})
	}

	// Public routes (no auth required)
	mux.HandleFunc("/login", s.handleLogin)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /ready", s.handleReady)

	// Logout needs the session and its CSRF token like any other mutation.
	mux.HandleFunc("POST /logout", auth(s.handleLogout))

	// Public static assets (login page styling, licence notices)
	mux.HandleFunc("/style.css", s.handlePublicStatic)
	mux.HandleFunc("/icons.js", s.handlePublicStatic)
	mux.HandleFunc("/notices.txt", s.handlePublicStatic)
	mux.HandleFunc("/favicon.svg", s.handleFavicon)

	// Recording API routes (API key auth)
	mux.HandleFunc("POST /api/recordings/start", s.apiKeyAuth(s.handleExternalRecordingAction))
	mux.HandleFunc("POST /api/recordings/stop", s.apiKeyAuth(s.handleExternalRecordingAction))

	// REST API routes (session auth)
	mux.HandleFunc("GET /api/config", auth(s.handleAPIConfig))
	mux.HandleFunc("GET /api/devices", auth(s.handleAPIDevices))
	mux.HandleFunc("POST /api/settings", auth(s.handleAPISettings))

	// Stream CRUD routes
	mux.HandleFunc("GET /api/streams", auth(s.handleListStreams))
	mux.HandleFunc("POST /api/streams", auth(s.handleCreateStream))
	mux.HandleFunc("GET /api/streams/{id}", auth(s.handleGetStream))
	mux.HandleFunc("PUT /api/streams/{id}", auth(s.handleUpdateStream))
	mux.HandleFunc("DELETE /api/streams/{id}", auth(s.handleDeleteStream))

	// Recorder CRUD routes
	mux.HandleFunc("GET /api/recorders", auth(s.handleListRecorders))
	mux.HandleFunc("POST /api/recorders", auth(s.handleCreateRecorder))
	mux.HandleFunc("POST /api/recorders/test-s3", connectionTest(s.handleTestS3))
	mux.HandleFunc("GET /api/recorders/{id}", auth(s.handleGetRecorder))
	mux.HandleFunc("PUT /api/recorders/{id}", auth(s.handleUpdateRecorder))
	mux.HandleFunc("DELETE /api/recorders/{id}", auth(s.handleDeleteRecorder))
	mux.HandleFunc("POST /api/recorders/{id}/{action}", auth(s.handleRecorderAction))

	// Notification test routes
	mux.HandleFunc("POST /api/notifications/test/webhook", connectionTest(s.handleAPITestWebhook))
	mux.HandleFunc("POST /api/notifications/test/email", connectionTest(s.handleAPITestEmail))
	mux.HandleFunc("POST /api/notifications/test/zabbix", connectionTest(s.handleAPITestZabbix))

	// Recording API key management
	mux.HandleFunc("POST /api/recording/regenerate-key", auth(s.handleAPIRegenerateKey))

	// Event log
	mux.HandleFunc("GET /api/events", auth(s.handleAPIEvents))

	// Protected routes
	mux.HandleFunc("/ws", auth(s.handleWebSocket))
	mux.HandleFunc("/", auth(s.handleStatic))

	return securityHeaders(http.NewCrossOriginProtection().Handler(mux))
}

// securityHeaders wraps a handler to add security headers to responses.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// handlePublicStatic serves style.css and icons.js without authentication.
func (s *Server) handlePublicStatic(w http.ResponseWriter, r *http.Request) {
	if !serveStaticFile(w, r, r.URL.Path) {
		http.NotFound(w, r)
	}
}

// handleFavicon generates an SVG favicon with the configured station color.
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Snapshot()
	w.Header().Set("Content-Type", "image/svg+xml")
	if err := faviconTmpl.Execute(w, struct{ Color string }{Color: cfg.StationColorLight}); err != nil {
		slog.Error("failed to render favicon", "error", err)
	}
}

// serveStaticFile reports whether the path was found and served. The ETag is the
// version, because the files only change with a new binary. Dev builds share one
// version string, so they skip caching entirely.
func serveStaticFile(w http.ResponseWriter, r *http.Request, path string) bool {
	file, ok := staticFiles[path]
	if !ok {
		return false
	}
	content, tag := file.content, Version
	if acceptsGzip(r.Header) {
		// Not "-gzip": Caddy's encode handler strips that suffix from
		// If-None-Match.
		content, tag = file.gzipped(), Version+"-gz"
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Type", file.contentType)
	w.Header().Set("Vary", "Accept-Encoding")
	if Version != "dev" {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `"`+tag+`"`)
	}
	// ServeContent would answer a range with a slice of the gzip bytes.
	r.Header.Del("Range")
	http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(content))
	return true
}

// acceptsGzip reports whether the Accept-Encoding header names gzip with a
// weight above 0. A client that only sends "*" gets the plain version.
func acceptsGzip(h http.Header) bool {
	for entry := range strings.SplitSeq(strings.Join(h.Values("Accept-Encoding"), ","), ",") {
		coding, params, err := mime.ParseMediaType(entry)
		if err != nil || coding != "gzip" {
			continue
		}
		q, ok := params["q"]
		weight, _ := strconv.ParseFloat(q, 64) // 0 if q is not a number.
		return !ok || weight > 0
	}
	return false
}

// handleLogin serves the login page and processes form submissions.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if cookie, err := r.Cookie("encoder_session"); err == nil {
		if s.sessions.Validate(cookie.Value) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
	}

	cfg := s.config.Snapshot()
	data := loginData{
		Version:     Version,
		Year:        time.Now().Year(),
		StationName: cfg.StationName,
		Expired:     r.URL.Query().Has("expired"),
		//nolint:gosec // CSS from validated hex colors
		PrimaryCSS: template.CSS(generateBrandCSS(cfg.StationColorLight, cfg.StationColorDark)),
	}

	if r.Method == http.MethodPost {
		// Room for a long password URL-encoded (up to 3x) plus the other fields.
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		username := r.PostForm.Get("username")
		csrfToken := r.PostForm.Get("csrf_token")
		if !s.sessions.ValidateCSRFToken(csrfToken) {
			// A form left open too long or from before a restart: offer a fresh one.
			slog.Warn("login rejected: invalid form token", "remote", r.RemoteAddr)
			http.Redirect(w, r, "/login?expired=1", http.StatusSeeOther)
			return
		}
		if !s.sessions.AllowLogin(r, username, cfg.TrustedProxies) {
			slog.Warn("login rate limited", "remote", r.RemoteAddr)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Too many login attempts. Try again later.", http.StatusTooManyRequests)
			return
		}

		password := r.PostForm.Get("password")

		if s.sessions.Login(w, r, username, password, cfg.WebUser, cfg.WebPassword) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		slog.Warn("login failed", "remote", r.RemoteAddr)

		data.Error = true
	}
	data.CSRFToken = s.sessions.CreateCSRFToken()
	if data.CSRFToken == "" {
		http.Error(w, "Login temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/html")
	if err := loginTmpl.Execute(w, data); err != nil {
		slog.Error("failed to render login page", "error", err)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.sessions.Logout(w, r)
	s.writeNoContent(w)
}

// staticFile holds an embedded static file with its content type and data.
// Content is converted to bytes once so serving does not copy per request.
type staticFile struct {
	contentType string
	content     []byte

	gzipOnce    sync.Once
	gzipContent []byte
}

// gzipped returns the content compressed with gzip. The first call compresses,
// so that start-up does not wait for it.
func (f *staticFile) gzipped() []byte {
	f.gzipOnce.Do(func() { f.gzipContent = compress(f.content, gzip.BestCompression) })
	return f.gzipContent
}

func compress(data []byte, level int) []byte {
	var buf bytes.Buffer
	// Callers pass a valid level, and a bytes.Buffer accepts every write.
	zw, _ := gzip.NewWriterLevel(&buf, level)
	_, _ = zw.Write(data)
	_ = zw.Close()
	return buf.Bytes()
}

// writeCompressible sends body, with gzip if the client accepts it. The
// compressed length can reveal a secret in the body if the body also holds text
// that a stranger chose (BREACH).
func writeCompressible(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Vary", "Accept-Encoding")
	if acceptsGzip(r.Header) {
		w.Header().Set("Content-Encoding", "gzip")
		body = compress(body, gzip.BestSpeed)
	}
	if _, err := w.Write(body); err != nil {
		slog.Error("failed to write response", "path", r.URL.Path, "error", err)
	}
}

var staticFiles = map[string]*staticFile{
	"/style.css":       {contentType: "text/css", content: []byte(styleCSS)},
	"/app.js":          {contentType: "application/javascript", content: []byte(appJS)},
	"/eventHelpers.js": {contentType: "application/javascript", content: []byte(eventHelpersJS)},
	"/waveform.js":     {contentType: "application/javascript", content: []byte(waveformJS)},
	"/icons.js":        {contentType: "application/javascript", content: []byte(iconsJS)},
	"/alpine.min.js":   {contentType: "application/javascript", content: []byte(alpineJS)},
	"/notices.txt":     {contentType: "text/plain; charset=utf-8", content: []byte(thirdPartyNotices)},
	// favicon.svg is served dynamically via handleFavicon
}

// handleStatic serves embedded static files for authenticated users.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}

	// Serve index.html with dynamic placeholders.
	if path == "/index.html" {
		cfg := s.config.Snapshot()
		var page bytes.Buffer
		// Keep text from the request out of this page: the compressed length
		// could then reveal the CSRF token (BREACH).
		if err := indexTmpl.Execute(&page, indexData{
			CSRFToken:   s.sessions.CSRFToken(r),
			Year:        time.Now().Year(),
			StationName: cfg.StationName,
			//nolint:gosec // CSS from validated hex colors
			PrimaryCSS: template.CSS(generateBrandCSS(cfg.StationColorLight, cfg.StationColorDark)),
		}); err != nil {
			slog.Error("failed to render index.html", "error", err)
			http.Error(w, "Failed to render the page", http.StatusInternalServerError)
			return
		}
		writeCompressible(w, r, "text/html", page.Bytes())
		return
	}

	if serveStaticFile(w, r, path) {
		return
	}

	http.NotFound(w, r)
}

// apiKeyAuth wraps a handler with API key authentication.
func (s *Server) apiKeyAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiKey := s.config.RecordingAPIKey()
		if apiKey == "" {
			http.Error(w, "API key not configured", http.StatusServiceUnavailable)
			return
		}

		providedKey := r.Header.Get("X-API-Key")
		if subtle.ConstantTimeCompare([]byte(providedKey), []byte(apiKey)) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleExternalRecordingAction(w http.ResponseWriter, r *http.Request) {
	recorderID := r.URL.Query().Get("recorder_id")
	if recorderID == "" {
		s.writeError(w, http.StatusBadRequest, "recorder_id is required")
		return
	}

	// Determine action from path
	isStart := strings.HasSuffix(r.URL.Path, "/start")

	if status, errMsg := s.doRecorderAction(recorderID, isStart); errMsg != "" {
		s.writeError(w, status, errMsg)
		return
	}

	result := "recording_stopped"
	if isStart {
		result = "recording_started"
	}
	s.writeJSON(w, http.StatusOK, map[string]string{
		"status":      result,
		"recorder_id": recorderID,
	})
}

// Start launches the HTTP server on the configured address and port in a
// background goroutine. Call Stop for graceful shutdown.
func (s *Server) Start() {
	cfg := s.config.Snapshot()
	addr := net.JoinHostPort(cfg.WebBindAddress, strconv.Itoa(cfg.WebPort))
	slog.Info("starting web server", "addr", addr)

	s.httpServer = &http.Server{
		Addr:           addr,
		Handler:        s.SetupRoutes(),
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   15 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	go func() {
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("HTTP server error", "error", err)
		}
	}()
}

// Stop halts the version checker and gracefully shuts down the HTTP server.
func (s *Server) Stop(ctx context.Context) error {
	s.version.Stop()
	return s.httpServer.Shutdown(ctx)
}
