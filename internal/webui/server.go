// Package webui serves the localhost config editor run by
// cmd/lightspeed-config. The page is embedded in the binary.
package webui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/config"
)

//go:embed static
var staticFS embed.FS

// Server serves the config page and its API.
type Server struct {
	configPath string
	// mu serializes saves: each reads the file, applies the form, and writes it
	// back.
	mu sync.Mutex
}

// NewServer returns a server for the config at configPath.
func NewServer(configPath string) *Server {
	return &Server{configPath: configPath}
}

// Handler returns the page and API behind the local-only and cross-site checks.
func (s *Server) Handler() http.Handler {
	static, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/config", s.getConfig)
	mux.HandleFunc("POST /api/config", s.saveConfig)
	// The command and preset registries, so the page keeps no copy of them.
	mux.HandleFunc("GET /api/commands", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, config.BuiltinCommands)
	})
	mux.HandleFunc("GET /api/presets", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, config.FilterPresets)
	})
	mux.Handle("GET /", http.FileServerFS(static))
	// Cross-site POSTs come from this machine with a loopback Host, so localOnly
	// alone doesn't stop them.
	return localOnly(http.NewCrossOriginProtection().Handler(mux))
}

// localOnly admits only loopback connections with a loopback Host header. The
// Host check stops DNS rebinding, where a page resolves its own hostname to
// 127.0.0.1.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, _, err := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(peer); err != nil || ip == nil || !ip.IsLoopback() {
			http.Error(w, "forbidden: non-local client", http.StatusForbidden)
			return
		}
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		switch host {
		case "127.0.0.1", "::1", "localhost":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden: non-local host", http.StatusForbidden)
		}
	})
}

// errNotLoopback is returned for an address other machines could reach.
var errNotLoopback = errors.New("the config UI must listen on a loopback address such as 127.0.0.1")

// checkLoopbackAddr reports whether addr names a loopback host: a loopback IP
// or "localhost". A missing host means every interface, so it is refused.
func checkLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errNotLoopback
	}
	return nil
}

// listenLoopback listens on addr, refusing non-loopback addresses. The address
// is checked before listening: binding to any other, even for the moment it
// takes to check and close, exposes the port and makes Windows Firewall ask
// about the program.
func listenLoopback(addr string) (net.Listener, error) {
	if err := checkLoopbackAddr(addr); err != nil {
		return nil, fmt.Errorf("refusing to serve the config UI on %s: %w", addr, err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	// "localhost" is resolved by the system, so check what was actually bound.
	if tcp, ok := ln.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
		ln.Close()
		return nil, fmt.Errorf("refusing to serve the config UI on %s: %w", ln.Addr(), errNotLoopback)
	}
	return ln, nil
}

// Run serves on addr until ctx is cancelled, calling onReady with the URL.
func (s *Server) Run(ctx context.Context, addr string, onReady func(url string)) error {
	ln, err := listenLoopback(addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:      s.Handler(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	if onReady != nil {
		onReady("http://" + ln.Addr().String())
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// getConfig returns the on-disk config, which holds no secrets. A file that
// doesn't parse is an error, not a page of defaults to save over it.
func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) {
	c, err := config.LoadForEdit(s.configPath)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// maxConfigBytes bounds a posted config.
const maxConfigBytes = 1 << 20

// saveConfig applies a posted config to the one on disk, validates the result
// and writes it. The post replaces only the fields it names, so settings the
// page has no form for (timers, event messages) are kept.
func (s *Server) saveConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read the request: "+err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := config.LoadForEdit(s.configPath)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Decoding over the loaded config replaces what the post names and leaves
	// the rest: a list it sends replaces the old one, even when empty.
	posted := *c
	if err := json.Unmarshal(body, &posted); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	posted.Normalize()
	if err := posted.Validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := config.Save(s.configPath, &posted); err != nil {
		writeError(w, http.StatusInternalServerError, "save failed: "+err.Error())
		return
	}
	zap.S().Named("webui").Infow("config saved", "path", s.configPath)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
