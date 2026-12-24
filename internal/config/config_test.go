package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateConfigFile(t *testing.T) {
	t.Helper()
	t.Setenv("USAGE_MONITOR_CONFIG", "")
	t.Setenv("PULSE_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func TestLANListenerEnablesLANOriginHandling(t *testing.T) {
	isolateConfigFile(t)
	t.Setenv("LAN_LISTEN_ADDR", "0.0.0.0:8443")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.LANListenAddr != "0.0.0.0:8443" {
		t.Fatalf("unexpected lan listen addr %q", cfg.LANListenAddr)
	}
	if !cfg.AllowLAN {
		t.Fatal("expected LAN origin handling to be enabled")
	}
}

func TestLANListenerValidation(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"conflicts with primary port", map[string]string{"LAN_LISTEN_ADDR": "0.0.0.0:8080"}, true},
		{"invalid address", map[string]string{"LAN_LISTEN_ADDR": "not-an-address"}, true},
		{"loopback rejected", map[string]string{"LAN_LISTEN_ADDR": "127.0.0.1:8443"}, true},
		{"cert without key", map[string]string{"LAN_LISTEN_ADDR": "0.0.0.0:8443", "TLS_CERT": "/tmp/a.crt"}, true},
		{"valid explicit address", map[string]string{"LAN_LISTEN_ADDR": "192.168.1.71:8443"}, false},
		{"valid cert pair", map[string]string{"LAN_LISTEN_ADDR": "0.0.0.0:8443", "TLS_CERT": "/tmp/a.crt", "TLS_KEY": "/tmp/a.key"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigFile(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if tc.wantErr && err == nil {
				t.Fatal("expected an error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestConfigFileSelectionAndReadErrors(t *testing.T) {
	for _, selector := range []string{"USAGE_MONITOR_CONFIG", "PULSE_CONFIG", "default"} {
		for _, fixture := range []string{"absent", "directory", "invalid JSON", "valid"} {
			t.Run(selector+"/"+fixture, func(t *testing.T) {
				isolateConfigFile(t)
				path := filepath.Join(t.TempDir(), "backend.json")
				if selector == "default" {
					path = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ai-usage-monitor", "backend.json")
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv(selector, path)
				}
				switch fixture {
				case "directory":
					// Reading a directory fails regardless of user privileges.
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				case "invalid JSON":
					if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				case "valid":
					if err := os.WriteFile(path, []byte(`{"backendPort":12345}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PORT", "")
				if got := ConfigPath(); got != path {
					t.Fatalf("ConfigPath = %q, want %q", got, path)
				}
				cfg, err := Load()
				switch {
				case fixture == "valid":
					assertConfigPort(t, cfg, err, 12345)
				case selector == "default" && fixture == "absent":
					assertConfigPort(t, cfg, err, 8080)
				default:
					if cfg != nil || err == nil || !strings.Contains(err.Error(), path) {
						t.Fatalf("expected nil config and error naming selected path, got config present=%t err=%v", cfg != nil, err)
					}
					if fixture == "absent" && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected wrapped not-exist error, got %v", err)
					}
					if fixture == "directory" {
						var pathErr *os.PathError
						if !errors.As(err, &pathErr) {
							t.Fatalf("expected wrapped filesystem error, got %v", err)
						}
					}
				}
			})
		}
	}
}

func TestConfigFilePrecedenceAndLegacyGatewayPort(t *testing.T) {
	isolateConfigFile(t)
	dir := t.TempDir()
	primary, legacy := filepath.Join(dir, "primary.json"), filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"backendPort":12345}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PULSE_CONFIG", legacy)
	t.Setenv("USAGE_MONITOR_CONFIG", primary)
	t.Setenv("PORT", "")
	if _, err := Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing primary path must not fall back to legacy alias: %v", err)
	}
	if err := os.WriteFile(primary, []byte(`{"backendPort":23456,"gatewayPort":34567}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	assertConfigPort(t, cfg, err, 23456)
	if cfg.LANListenAddr != "" {
		t.Fatal("gatewayPort must not enable a LAN listener")
	}
	t.Setenv("PORT", "45678")
	cfg, err = Load()
	assertConfigPort(t, cfg, err, 45678)
	cfg, err = LoadWithOverrides(Overrides{Port: 56789, HasPort: true})
	assertConfigPort(t, cfg, err, 56789)
	// The retained field must still validate its JSON type, just as before.
	if err := os.WriteFile(primary, []byte(`{"gatewayPort":"not-an-integer"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "gatewayPort") {
		t.Fatalf("expected legacy gatewayPort decoding error, got %v", err)
	}
}

func assertConfigPort(t *testing.T, cfg *Config, err error, want int) {
	t.Helper()
	if err != nil || cfg == nil {
		t.Fatalf("Load returned no valid config: %v", err)
	}
	if cfg.Port != want {
		t.Fatalf("port = %d, want %d", cfg.Port, want)
	}
}
