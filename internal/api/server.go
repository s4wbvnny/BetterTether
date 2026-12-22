package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type RelayStats struct {
	Connected   bool   `json:"connected"`
	SentBytes   uint64 `json:"sentBytes"`
	RecvBytes   uint64 `json:"recvBytes"`
	ConnectedAt string `json:"connectedAt,omitempty"`
	ClientIP    string `json:"clientIP,omitempty"`
	GatewayIP   string `json:"gatewayIP,omitempty"`
	PhoneMAC    string `json:"phoneMAC,omitempty"`
}

type DaemonStatus struct {
	Running bool          `json:"running"`
	Active  bool          `json:"active"`
	Relay   *RelayStats   `json:"relay,omitempty"`
	Uptime  string        `json:"uptime,omitempty"`
	Hotspot HotspotStatus `json:"hotspot"`
	LogPath string        `json:"logPath,omitempty"`
}

type HotspotStatus struct {
	Enabled     bool   `json:"enabled"`
	Mode        string `json:"mode,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	ShareDevice string `json:"shareDevice,omitempty"`
	Network     string `json:"network,omitempty"`
}

type StatusProvider interface {
	Status() DaemonStatus
	StartDaemon() error
	StopDaemon() error
	StartHotspot() error
	StopHotspot() error
	HotspotStatus() HotspotStatus
	ClearLogs() error
}

type Server struct {
	host    string
	port    int
	server  *http.Server
	status  StatusProvider
	startMu sync.Mutex
}

func New(host string, port int, provider StatusProvider) *Server {
	s := &Server{
		host:   host,
		port:   port,
		status: provider,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/daemon/start", s.handleStart)
	mux.HandleFunc("/api/daemon/stop", s.handleStop)
	mux.HandleFunc("/api/hotspot/start", s.handleHotspotStart)
	mux.HandleFunc("/api/hotspot/stop", s.handleHotspotStop)
	mux.HandleFunc("/api/logs/clear", s.handleClearLogs)
	s.server = &http.Server{
		Handler:           corsMiddleware(host, mux),
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	return s
}

func hostAllowed(hostname, bindHost string) bool {
	h := strings.Trim(hostname, "[]")
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	bindHost = strings.Trim(bindHost, "[]")
	return bindHost != "" && h == bindHost
}

func requestHost(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}

func originAllowed(origin, bindHost string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return hostAllowed(u.Hostname(), bindHost)
}

// corsMiddleware blocks browser origins other than localhost and rejects
// requests whose Host header is not local. This prevents any web page from
// triggering privileged daemon start/stop endpoints on 127.0.0.1.
func corsMiddleware(bindHost string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if !hostAllowed(requestHost(r.Host), bindHost) || !originAllowed(origin, bindHost) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) Start() error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("api: failed to listen on %s: %w", addr, err)
	}

	log.Info().Str("addr", addr).Msg("API server started")
	go func() {
		if err := s.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Msg("API server error")
		}
	}()
	return nil
}

func (s *Server) Stop() error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.server != nil {
		return s.server.Close()
	}
	return nil
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	status := s.status.Status()
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.status.StartDaemon(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started"})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.status.StopDaemon(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

func (s *Server) handleHotspotStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.status.StartHotspot(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.status.HotspotStatus())
}

func (s *Server) handleHotspotStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.status.StopHotspot(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.status.HotspotStatus())
}

func (s *Server) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.status.ClearLogs(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
