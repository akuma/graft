package creds

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akuma/graft/internal/config"
)

func TestGrokSessionIgnoresCursorLoginWhenXAITokenExists(t *testing.T) {
	writeAuth(t, map[string]any{
		"cursor::session":        grokEntry("cursor-token", "https://cursor.com", time.Now().Add(400*24*time.Hour)),
		"https://auth.x.ai::abc": grokEntry("xai-token", "https://auth.x.ai", time.Now().Add(6*time.Hour)),
	})
	session, err := GrokSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.Key != "xai-token" || session.Expired {
		t.Fatalf("picked %#v", session)
	}
}

func TestGrokSessionRejectsCursorOnlyAuthFile(t *testing.T) {
	writeAuth(t, map[string]any{
		"cursor::session": grokEntry("cursor-token", "https://cursor.com", time.Now().Add(400*24*time.Hour)),
	})
	_, err := GrokSession()
	if err == nil || !strings.Contains(err.Error(), "grok login") {
		t.Fatalf("err = %v", err)
	}
}

func TestGrokSessionKeepsLegacyFileWithoutIssuer(t *testing.T) {
	writeAuth(t, map[string]any{
		"legacy": map[string]any{
			"key":        "legacy-token",
			"email":      "a@b.c",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
		},
	})
	session, err := GrokSession()
	if err != nil || session.Key != "legacy-token" {
		t.Fatalf("session %#v err %v", session, err)
	}
}

func TestEnsureGrokSessionRunsLoginWhenExpired(t *testing.T) {
	writeAuth(t, map[string]any{
		"https://auth.x.ai::abc": grokEntry("stale", "https://auth.x.ai", time.Now().Add(-time.Hour)),
	})
	origTTY, origLogin := stdinTTY, grokLogin
	t.Cleanup(func() { stdinTTY, grokLogin = origTTY, origLogin })
	stdinTTY = func() bool { return true }
	var ran bool
	grokLogin = func() error {
		ran = true
		writeAuth(t, map[string]any{
			"https://auth.x.ai::abc": grokEntry("fresh", "https://auth.x.ai", time.Now().Add(time.Hour)),
		})
		return nil
	}
	session, err := EnsureGrokSession()
	if err != nil || !ran || session.Key != "fresh" {
		t.Fatalf("session %#v ran %v err %v", session, ran, err)
	}
}

func TestEnsureGrokSessionSkipsLoginWithoutTTY(t *testing.T) {
	writeAuth(t, map[string]any{
		"https://auth.x.ai::abc": grokEntry("stale", "https://auth.x.ai", time.Now().Add(-time.Hour)),
	})
	origTTY, origLogin := stdinTTY, grokLogin
	t.Cleanup(func() { stdinTTY, grokLogin = origTTY, origLogin })
	stdinTTY = func() bool { return false }
	grokLogin = func() error { t.Fatal("login"); return nil }
	_, err := EnsureGrokSession()
	if err == nil || !strings.Contains(err.Error(), "grok login") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureGrokSessionDoesNotLoginWhenLive(t *testing.T) {
	writeAuth(t, map[string]any{
		"https://auth.x.ai::abc": grokEntry("live", "https://auth.x.ai", time.Now().Add(time.Hour)),
	})
	origTTY, origLogin := stdinTTY, grokLogin
	t.Cleanup(func() { stdinTTY, grokLogin = origTTY, origLogin })
	stdinTTY = func() bool { return true }
	grokLogin = func() error { t.Fatal("login"); return nil }
	session, err := EnsureGrokSession()
	if err != nil || session.Key != "live" {
		t.Fatalf("session %#v err %v", session, err)
	}
}

func TestCheckReportsExpiredGrokTokenDespiteCursorSession(t *testing.T) {
	writeAuth(t, map[string]any{
		"cursor::session":        grokEntry("cursor-token", "https://cursor.com", time.Now().Add(400*24*time.Hour)),
		"https://auth.x.ai::abc": grokEntry("stale", "https://auth.x.ai", time.Now().Add(-time.Hour)),
	})
	p := &config.Provider{Auth: "borrow", AuthSource: "grok-cli"}
	notes := Check(p)
	if len(notes) != 1 || !strings.Contains(notes[0], "expired") {
		t.Fatalf("notes = %v", notes)
	}
}

func TestEnsureSkipsNonGrokProviders(t *testing.T) {
	if err := Ensure(&config.Provider{Auth: "api-key"}); err != nil {
		t.Fatal(err)
	}
}

func grokEntry(key, issuer string, exp time.Time) map[string]any {
	return map[string]any{
		"key":         key,
		"email":       "a@b.c",
		"expires_at":  exp.UTC().Format(time.RFC3339Nano),
		"oidc_issuer": issuer,
	}
}

func writeAuth(t *testing.T, store map[string]any) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".grok")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
}
