package mockprovider

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestJournal_ChargeSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "charges.jsonl")

	s1, ts1 := newTestServer(Config{})
	if err := s1.UseFile(path); err != nil {
		t.Fatal(err)
	}
	_, c1 := post(t, context.Background(), ts1.URL, "k1", req1)
	ts1.Close()
	_ = s1.Close()

	// A new process on the same file must remember the key.
	s2, ts2 := newTestServer(Config{})
	if err := s2.UseFile(path); err != nil {
		t.Fatal(err)
	}
	defer func() { ts2.Close(); _ = s2.Close() }()

	resp, c2 := post(t, context.Background(), ts2.URL, "k1", req1)
	if resp.StatusCode != 200 || resp.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("after restart: status %d, replayed %q; want 200, true",
			resp.StatusCode, resp.Header.Get("Idempotent-Replayed"))
	}
	if c2.ID != c1.ID || c2.Status != c1.Status {
		t.Fatalf("after restart got %+v, want %+v", c2, c1)
	}
	if n := len(s2.charges); n != 1 {
		t.Fatalf("want 1 charge after restart, got %d", n)
	}

	// The key is still bound to its request after a restart.
	other := req1
	other.AmountMinor = 1
	if resp, _ := post(t, context.Background(), ts2.URL, "k1", other); resp.StatusCode != 422 {
		t.Fatalf("other body after restart: status %d, want 422", resp.StatusCode)
	}
}

func TestJournal_SaveFailureIsNotACharge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "charges.jsonl")
	s, ts := newTestServer(Config{})
	defer ts.Close()
	if err := s.UseFile(path); err != nil {
		t.Fatal(err)
	}
	_ = s.file.Close() // every write now fails, like a full or broken disk

	resp, _ := post(t, context.Background(), ts.URL, "k1", req1)
	if resp.StatusCode != 500 {
		t.Fatalf("status %d, want 500", resp.StatusCode)
	}
	if n := len(s.charges); n != 0 {
		t.Fatalf("an unsaved charge is in memory (%d charges): a retry would replay a charge the provider will forget", n)
	}
}

func TestJournal_BrokenFileStopsTheStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "charges.jsonl")
	if err := os.WriteFile(path, []byte("{\"key\":\"k1\",\"id\":\"ch_1\"}\nnot json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, ts := newTestServer(Config{})
	defer ts.Close()
	if err := s.UseFile(path); err == nil {
		_ = s.Close()
		t.Fatal("UseFile accepted a broken journal")
	}
}
