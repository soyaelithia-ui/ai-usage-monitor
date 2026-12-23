package db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAccessRequestMachineKeyLifecycle(t *testing.T) {
	for _, scenario := range []string{"unchanged key", "rotated key", "pre-upgrade request"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage.db")
			key := filepath.Join(dir, "machine.key")
			open := func() *Store {
				t.Helper()
				store, err := Open(path, key, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			}
			store := open()
			req, err := store.CreateAccessRequest("192.0.2.1", "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.DecideAccessRequest(req.Code, true); err != nil {
				t.Fatal(err)
			}
			if scenario == "pre-upgrade request" {
				if _, err := store.SQL.Exec(`DELETE FROM meta WHERE key='access_request_key'`); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if scenario == "rotated key" {
				if err := os.Remove(key); err != nil {
					t.Fatal(err)
				}
			}

			reopened := open()
			session, err := reopened.ClaimAccessRequest(req.ID)
			if err != nil {
				t.Fatal(err)
			}
			if want := scenario == "unchanged key"; (session != nil) != want {
				t.Fatalf("claim created a session: %t; want %t", session != nil, want)
			}
			if scenario != "unchanged key" {
				if stored, err := reopened.GetAccessRequest(req.ID); err != nil || stored != nil {
					t.Fatalf("old request remained after reopening: present=%t, err=%v", stored != nil, err)
				}
			}
		})
	}
}
