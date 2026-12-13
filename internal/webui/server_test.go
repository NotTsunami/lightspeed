package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func TestGetConfigReturnsDefaults(t *testing.T) {
	dir := t.TempDir()
	s := NewServer(filepath.Join(dir, "config.toml")) // missing file -> defaults
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var cfg config.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cfg.Commands.Prefix != "!" || !cfg.Loyalty.Enabled {
		t.Errorf("defaults not applied: %+v", cfg)
	}
}

// TestCommandsEndpointServesRegistry checks the page gets the built-in command
// list straight from config.BuiltinCommands.
func TestCommandsEndpointServesRegistry(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.toml"))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/commands", nil)
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got []config.BuiltinCommand
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(config.BuiltinCommands) || got[0].Name != config.BuiltinCommands[0].Name {
		t.Fatalf("commands = %+v", got)
	}
}

// TestPresetsEndpointServesRegistry: the page draws its preset toggles from
// the same list the config is validated against.
func TestPresetsEndpointServesRegistry(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.toml"))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/presets", nil)
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got []config.FilterPreset
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(config.FilterPresets) {
		t.Fatalf("presets = %+v", got)
	}
	for i, p := range got {
		if p != config.FilterPresets[i] || p.Label == "" || p.Description == "" {
			t.Errorf("preset %d = %+v, want %+v with a label and description", i, p, config.FilterPresets[i])
		}
	}
}

func TestPostValidConfigPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	s := NewServer(path)

	body := `{"Twitch":{"Channel":"Chan"},"Auth":{"ClientID":"abc"},
		"Commands":{"Prefix":"!"},"Filters":{"Action":"delete"},
		"Gamble":{"WinChance":0.5}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(body))
	req.Host, req.RemoteAddr = "localhost:8077", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	// File should exist and round-trip through the loader (normalized).
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload saved config: %v", err)
	}
	if loaded.Twitch.Channel != "chan" {
		t.Errorf("expected normalized values, got %+v", loaded.Twitch)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("config file missing: %v", err)
	}
}

func TestPostInvalidConfigRejected(t *testing.T) {
	dir := t.TempDir()
	s := NewServer(filepath.Join(dir, "config.toml"))

	// win_chance out of range -> validation error.
	body := `{"Twitch":{"Channel":"c"},"Auth":{"ClientID":"x"},
		"Filters":{"Action":"delete"},"Gamble":{"WinChance":5}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(body))
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d", rec.Code)
	}
}

// TestUnmanagedFieldsPreserved confirms a UI save (the page has no timers form)
// does not wipe timers from the on-disk config.
func TestUnmanagedFieldsPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	seed := &config.Config{}
	seed.Twitch.Channel = "chan"
	seed.Auth.ClientID = "cid"
	seed.Commands.Prefix = "!"
	seed.Timers = []config.TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "hi"}}
	seed.Filters.Action = "delete"
	seed.Gamble.WinChance = 0.5
	if err := config.Save(path, seed); err != nil {
		t.Fatalf("seed save: %v", err)
	}

	s := NewServer(path)
	// A UI payload: the page never sends timers.
	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},
		"Commands":{"Prefix":"!"},"Filters":{"Action":"delete"},"Gamble":{"WinChance":0.5}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(body))
	req.Host, req.RemoteAddr = "127.0.0.1", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save status %d: %s", rec.Code, rec.Body.String())
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Timers) != 1 || reloaded.Timers[0].Name != "t" {
		t.Errorf("timers not preserved: %+v", reloaded.Timers)
	}
}

// TestCustomCommandsManagedByUI confirms the UI can create custom commands (the
// submitted list is persisted) and clear them (an empty array).
func TestCustomCommandsManagedByUI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	s := NewServer(path)

	// Create a command via a UI-shaped payload that includes the Custom array.
	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},
		"Commands":{"Prefix":"!","Custom":[{"Name":"discord","Response":"join {user}","CooldownSeconds":5}]},
		"Filters":{"Action":"delete"},"Gamble":{"WinChance":0.5}}`
	if code := postConfig(t, s, body); code != http.StatusOK {
		t.Fatalf("create custom command: status %d", code)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(loaded.Commands.Custom) != 1 || loaded.Commands.Custom[0].Name != "discord" {
		t.Fatalf("custom command not saved: %+v", loaded.Commands.Custom)
	}

	// Now submit an explicit empty array -> commands cleared.
	body = `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},
		"Commands":{"Prefix":"!","Custom":[]},
		"Filters":{"Action":"delete"},"Gamble":{"WinChance":0.5}}`
	if code := postConfig(t, s, body); code != http.StatusOK {
		t.Fatalf("clear custom commands: status %d", code)
	}
	loaded, _ = config.Load(path)
	if len(loaded.Commands.Custom) != 0 {
		t.Fatalf("custom commands not cleared: %+v", loaded.Commands.Custom)
	}
}

// TestCustomCommandInjectionRejected confirms a sigil response submitted through
// the API is rejected with 422 rather than persisted.
func TestCustomCommandInjectionRejected(t *testing.T) {
	dir := t.TempDir()
	s := NewServer(filepath.Join(dir, "config.toml"))
	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},
		"Commands":{"Prefix":"!","Custom":[{"Name":"x","Response":"/ban {user}"}]},
		"Filters":{"Action":"delete"},"Gamble":{"WinChance":0.5}}`
	if code := postConfig(t, s, body); code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for injection response, got %d", code)
	}
}

func postConfig(t *testing.T, s *Server, body string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(body))
	req.Host, req.RemoteAddr = "127.0.0.1", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestNonLocalHostRejected(t *testing.T) {
	dir := t.TempDir()
	s := NewServer(filepath.Join(dir, "config.toml"))

	// Simulates a DNS-rebinding request: reaches the loopback listener but
	// carries an attacker-controlled hostname in the Host header.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Host, req.RemoteAddr = "evil.example.com", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-local host, got %d", rec.Code)
	}
}

func TestCrossOriginPostRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	s := NewServer(path)

	// A "simple" cross-site request: a page elsewhere POSTing text/plain JSON at
	// the loopback address. Host is local, so only the origin check stops it.
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(`{}`))
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("config file written by cross-origin request (stat err = %v)", err)
	}
}

func TestSaveKeepsEventAnnouncements(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	existing, _ := config.LoadForEdit(path)
	existing.Twitch.Channel, existing.Auth.ClientID = "chan", "abc"
	existing.Events.Enabled = true
	existing.Events.RaidMessage = "custom raid line {user}"
	if err := config.Save(path, existing); err != nil {
		t.Fatal(err)
	}

	s := NewServer(path)
	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"abc"},"Loyalty":{"Enabled":true,"IntervalSeconds":60,"CurrencyName":"points"},"Gamble":{"WinChance":0.5,"PayoutMultiplier":2},"Filters":{"Action":"delete","TimeoutSeconds":600},"Commands":{"Prefix":"!"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewBufferString(body))
	req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save status %d: %s", rec.Code, rec.Body.String())
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Events.Enabled || saved.Events.RaidMessage != "custom raid line {user}" {
		t.Fatalf("events were not preserved: %+v", saved.Events)
	}
}

// TestRefusesNonLoopbackListen: an address other machines could reach is
// refused from the address alone, before any socket is opened.
func TestRefusesNonLoopbackListen(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8077", ":8077", "[::]:8077", "192.168.1.20:8077", "example.com:8077", "localhost.example.com:8077"} {
		if err := checkLoopbackAddr(addr); !errors.Is(err, errNotLoopback) {
			t.Errorf("checkLoopbackAddr(%q) = %v, want errNotLoopback", addr, err)
		}
		if ln, err := listenLoopback(addr); err == nil {
			ln.Close()
			t.Errorf("listening on %s was allowed", addr)
		}
	}
	if err := checkLoopbackAddr("127.0.0.1"); err == nil {
		t.Error("an address without a port was accepted")
	}
	for _, addr := range []string{"127.0.0.1:8077", "127.0.0.2:0", "[::1]:8077", "localhost:8077"} {
		if err := checkLoopbackAddr(addr); err != nil {
			t.Errorf("checkLoopbackAddr(%q) = %v, want it allowed", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "localhost:0"} {
		ln, err := listenLoopback(addr)
		if err != nil {
			t.Fatalf("loopback listen on %s refused: %v", addr, err)
		}
		ln.Close()
	}
}

func TestRejectsNonLoopbackPeers(t *testing.T) {
	h := localOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	for addr, want := range map[string]int{
		"127.0.0.1:5000":    http.StatusOK,
		"[::1]:5000":        http.StatusOK,
		"192.168.1.20:5000": http.StatusForbidden,
		"garbage":           http.StatusForbidden,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		req.Host = "localhost" // a LAN attacker controls Host; it must not matter
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("RemoteAddr %s: status %d, want %d", addr, rec.Code, want)
		}
	}
}

// TestConcurrentSavesKeepDiskOnlySections fires many saves at once and checks
// the sections the page has no form for survive.
func TestConcurrentSavesKeepDiskOnlySections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	seed, _ := config.LoadForEdit(path)
	seed.Twitch.Channel, seed.Auth.ClientID = "chan", "cid"
	seed.Events.RaidMessage = "custom raid line"
	seed.Timers = []config.TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "hi"}}
	if err := config.Save(path, seed); err != nil {
		t.Fatal(err)
	}

	s := NewServer(path)
	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},
		"Commands":{"Prefix":"!"},"Filters":{"Action":"delete"},"Gamble":{"WinChance":0.5}}`
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(func() {
			if code := postConfig(t, s, body); code != http.StatusOK {
				t.Errorf("save status %d", code)
			}
		})
	}
	wg.Wait()

	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.Events.RaidMessage != "custom raid line" || len(got.Timers) != 1 {
		t.Fatalf("after concurrent saves: raid message=%q timers=%d, want the seeded values", got.Events.RaidMessage, len(got.Timers))
	}
}

// TestRoutes: the API answers only the methods the page uses, and nothing
// else is mounted under /api.
func TestRoutes(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.toml"))
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/", http.StatusOK},
		{http.MethodGet, "/app.js", http.StatusOK},
		{http.MethodGet, "/api/config", http.StatusOK},
		{http.MethodGet, "/api/commands", http.StatusOK},
		{http.MethodGet, "/api/presets", http.StatusOK},
		{http.MethodPut, "/api/config", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/api/config", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/health", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Host, req.RemoteAddr = "127.0.0.1:8077", "127.0.0.1:50000"
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s: status %d, want %d", c.method, c.path, rec.Code, c.want)
		}
		if c.want == http.StatusMethodNotAllowed {
			if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") || !strings.Contains(allow, "POST") {
				t.Errorf("%s %s: Allow = %q, want GET and POST", c.method, c.path, allow)
			}
		}
	}
}

// TestSaveKeepsWhatThePageDoesNotSend: a field with no form input, such as
// an event message, keeps its value from disk across a save.
func TestSaveKeepsWhatThePageDoesNotSend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	seed, _ := config.LoadForEdit(path)
	seed.Twitch.Channel, seed.Auth.ClientID = "chan", "cid"
	seed.Events.FollowMessage = "custom follow line"
	seed.Loyalty.BlockedUsers = []string{"somebot"}
	if err := config.Save(path, seed); err != nil {
		t.Fatal(err)
	}

	// The page sends what it has inputs for; here, a changed prefix and a
	// cleared blocked-users list.
	if code := postConfig(t, NewServer(path), `{"Commands":{"Prefix":"?"},"Loyalty":{"BlockedUsers":[]}}`); code != http.StatusOK {
		t.Fatalf("save status %d", code)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Events.FollowMessage != "custom follow line" {
		t.Errorf("follow message = %q, want it kept", saved.Events.FollowMessage)
	}
	if saved.Commands.Prefix != "?" || len(saved.Loyalty.BlockedUsers) != 0 {
		t.Errorf("posted fields not applied: prefix %q, blocked %v", saved.Commands.Prefix, saved.Loyalty.BlockedUsers)
	}
	if saved.Twitch.Channel != "chan" || saved.Auth.ClientID != "cid" {
		t.Errorf("unsent fields changed: %+v %+v", saved.Twitch, saved.Auth)
	}
}

// TestBrokenConfigIsNotOverwritten: a config with a syntax error is reported,
// on load and on save, and left exactly as it was. Saving defaults over it
// would lose the timers and messages below the error.
func TestBrokenConfigIsNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	broken := "[twitch]\nchannel = 'chan\n[[timers]]\nname = 'socials'\ninterval_seconds = 600\nmessage = 'follow me'\n"
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewServer(path)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Host, req.RemoteAddr = "127.0.0.1", "127.0.0.1:50000"
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "text editor") {
		t.Fatalf("load of a broken config: status %d body %s", rec.Code, rec.Body.String())
	}

	body := `{"Twitch":{"Channel":"chan"},"Auth":{"ClientID":"cid"},"Commands":{"Prefix":"!"}}`
	if code := postConfig(t, s, body); code != http.StatusUnprocessableEntity {
		t.Fatalf("save over a broken config: status %d, want 422", code)
	}
	if got, _ := os.ReadFile(path); string(got) != broken {
		t.Fatalf("the broken config was modified:\n%s", got)
	}
}

// TestRunServesUntilCancelled: Run reports where it is listening, serves the
// page there, and stops cleanly when its context ends.
func TestRunServesUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- NewServer(filepath.Join(t.TempDir(), "config.toml")).Run(ctx, "127.0.0.1:0", func(url string) { ready <- url })
	}()

	var url string
	select {
	case url = <-ready:
	case err := <-done:
		t.Fatalf("Run returned before it was ready: %v", err)
	}
	for _, path := range []string{"/", "/api/config", "/api/presets"} {
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d", path, resp.StatusCode)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run after cancel = %v, want a clean stop", err)
	}
	if _, err := http.Get(url + "/"); err == nil {
		t.Error("the server still answers after Run returned")
	}
}
