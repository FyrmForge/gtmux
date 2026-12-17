package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadHosts(t *testing.T, host, lua string) ClientConfig {
	t.Helper()
	old := osHostname
	osHostname = func() (string, error) { return host, nil }
	t.Cleanup(func() { osHostname = old })
	p := filepath.Join(t.TempDir(), "c.lua")
	os.WriteFile(p, []byte(lua), 0o644)
	cfg, b := LoadClient(p)
	b.Close()
	return cfg
}

func TestHostsValid(t *testing.T) {
	home, _ := os.UserHomeDir()
	cfg := loadHosts(t, "laptop.lan", `gtmux.hosts{
  { name = "devbox", host = "devbox.example.net" },
  { name = "gpu", host = "10.0.0.5", user = "alice", port = 2222, key = "~/.ssh/id", forward_agent = true },
}`)
	want := []Host{
		{Name: "devbox", Host: "devbox.example.net"},
		{Name: "gpu", Host: "10.0.0.5", User: "alice", Port: 2222, Key: filepath.Join(home, ".ssh/id"), ForwardAgent: true},
	}
	if len(cfg.Hosts) != 2 || cfg.Hosts[0] != want[0] || cfg.Hosts[1] != want[1] {
		t.Fatalf("hosts = %+v, want %+v", cfg.Hosts, want)
	}
}

func TestHostsRejected(t *testing.T) {
	cfg := loadHosts(t, "laptop", `gtmux.hosts{
  { host = "x" },
  { name = "a" },
  { name = "a" },
  { name = "local" },
  { name = "b:c" },
  { name = "d", host = "-oProxyCommand=x" },
  { name = "e", user = "-x" },
  { name = "f", port = 0 },
  { name = "g", port = 70000 },
  { name = "h", port = "22" },
  { name = "ok" },
}
gtmux.options.mouse = false`)
	if len(cfg.Hosts) != 2 || cfg.Hosts[0].Name != "a" || cfg.Hosts[1].Name != "ok" {
		t.Fatalf("hosts = %+v, want a and ok only", cfg.Hosts)
	}
	if cfg.Mouse {
		t.Error("a bad entry broke the rest of the config")
	}
}

func TestHostsReloadDoesNotDuplicate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.lua")
	os.WriteFile(p, []byte(`gtmux.hosts{ { name = "devbox" } }`), 0o644)
	for i := 0; i < 2; i++ {
		cfg, b := LoadClient(p)
		b.Close()
		if len(cfg.Hosts) != 1 {
			t.Fatalf("load %d: %d hosts, want 1", i, len(cfg.Hosts))
		}
	}
}

func TestHostsSelf(t *testing.T) {
	tests := []struct {
		hostname string
		entry    string
		want     bool
	}{
		{"Devbox.lan", `{ name = "devbox" }`, true},
		{"devbox", `{ name = "x", host = "DEVBOX.example.net" }`, true},
		{"devbox", `{ name = "x", host = "other", hostname = "devbox.corp" }`, true},
		{"devbox", `{ name = "x", host = "other" }`, false},
	}
	for _, tc := range tests {
		cfg := loadHosts(t, tc.hostname, "gtmux.hosts{"+tc.entry+"}")
		if len(cfg.Hosts) != 1 || cfg.Hosts[0].Self != tc.want {
			t.Errorf("%s on %s: %+v, want Self=%v", tc.entry, tc.hostname, cfg.Hosts, tc.want)
		}
	}
}

func TestGtmuxHostname(t *testing.T) {
	cfg := loadHosts(t, "Laptop.lan", `if gtmux.hostname == "Laptop" then gtmux.options.new_session_host = "local" else gtmux.options.mouse = false end`)
	if !cfg.Mouse {
		t.Error("gtmux.hostname is not the short hostname")
	}
}

func TestNewSessionHost(t *testing.T) {
	tests := []struct {
		lua  string
		want string
	}{
		{``, "local"},
		{`gtmux.options.new_session_host = "current"`, "current"},
		{`gtmux.options.new_session_host = "devbox"` + "\n" + `gtmux.hosts{ { name = "devbox" } }`, "devbox"},
		{`gtmux.options.new_session_host = "nope"`, "local"},
		{`gtmux.hosts{ { name = "laptop" } }` + "\n" + `gtmux.options.new_session_host = "laptop"`, "local"},
	}
	for _, tc := range tests {
		if got := loadHosts(t, "laptop", tc.lua).NewSessionHost; got != tc.want {
			t.Errorf("%q: new_session_host = %q, want %q", tc.lua, got, tc.want)
		}
	}
}
