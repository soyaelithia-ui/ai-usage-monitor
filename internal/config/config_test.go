package config

import (
	"path/filepath"
	"testing"
)

func isolateConfigFile(t *testing.T) {
	t.Helper()
	t.Setenv("USAGE_MONITOR_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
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
