package creds

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestGrokSessionRefreshesExpiredXAIToken(t *testing.T) {
	writeAuth(t, map[string]any{
		"cursor::session":        grokEntry("cursor-token", "https://cursor.com", time.Now().Add(400*24*time.Hour)),
		"https://auth.x.ai::abc": grokEntryRefresh("stale", "https://auth.x.ai", time.Now().Add(-time.Hour), "rt-old"),
	})
	orig := refreshAccess
	t.Cleanup(func() { refreshAccess = orig })
	var clientID, refreshToken string
	refreshAccess = func(cid, rt string) (string, string, time.Duration, error) {
		clientID, refreshToken = cid, rt
		return "fresh", "rt-new", time.Hour, nil
	}
	session, err := GrokSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.Key != "fresh" || session.Expired {
		t.Fatalf("picked %#v", session)
	}
	if clientID != "abc" || refreshToken != "rt-old" {
		t.Fatalf("refresh args client=%q rt=%q", clientID, refreshToken)
	}
	stored := readAuth(t)
	entry := stored["https://auth.x.ai::abc"].(map[string]any)
	if str(entry["key"]) != "fresh" || str(entry["refresh_token"]) != "rt-new" {
		t.Fatalf("disk %#v", entry)
	}
	if parseExpiry(entry["expires_at"]).Before(time.Now()) {
		t.Fatalf("disk expiry %v", entry["expires_at"])
	}
}

func TestEnsureGrokSessionRefreshesInsteadOfLogin(t *testing.T) {
	writeAuth(t, map[string]any{
		"https://auth.x.ai::abc": grokEntryRefresh("stale", "https://auth.x.ai", time.Now().Add(-time.Hour), "rt-old"),
	})
	origTTY, origLogin, origRefresh := stdinTTY, grokLogin, refreshAccess
	t.Cleanup(func() { stdinTTY, grokLogin, refreshAccess = origTTY, origLogin, origRefresh })
	stdinTTY = func() bool { return true }
	grokLogin = func() error { t.Fatal("login"); return nil }
	refreshAccess = func(string, string) (string, string, time.Duration, error) {
		return "fresh", "rt-new", time.Hour, nil
	}
	session, err := EnsureGrokSession()
	if err != nil || session.Key != "fresh" || session.Expired {
		t.Fatalf("session %#v err %v", session, err)
	}
}

func TestGrokSessionRefreshFailureLeavesExpired(t *testing.T) {
	writeAuth(t, map[string]any{
		"https://auth.x.ai::abc": grokEntryRefresh("stale", "https://auth.x.ai", time.Now().Add(-time.Hour), "rt-old"),
	})
	orig := refreshAccess
	t.Cleanup(func() { refreshAccess = orig })
	refreshAccess = func(string, string) (string, string, time.Duration, error) {
		return "", "", 0, &Error{Msg: "denied"}
	}
	session, err := GrokSession()
	if err != nil {
		t.Fatal(err)
	}
	if !session.Expired || session.Key != "stale" {
		t.Fatalf("picked %#v", session)
	}
	if str(readAuth(t)["https://auth.x.ai::abc"].(map[string]any)["key"]) != "stale" {
		t.Fatal("wrote failed refresh")
	}
}

func TestOIDCRefreshParsesTokenResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != "abc" || r.Form.Get("refresh_token") != "rt-old" {
			t.Errorf("form %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"rt-new","expires_in":3600,"token_type":"Bearer"}`))
	}))
	t.Cleanup(srv.Close)
	access, refresh, expires, err := oidcRefresh(srv.URL, "abc", "rt-old")
	if err != nil || access != "fresh" || refresh != "rt-new" || expires != time.Hour {
		t.Fatalf("access=%q refresh=%q expires=%s err=%v", access, refresh, expires, err)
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
	return grokEntryRefresh(key, issuer, exp, "")
}

func grokEntryRefresh(key, issuer string, exp time.Time, refresh string) map[string]any {
	entry := map[string]any{
		"key":            key,
		"email":          "a@b.c",
		"expires_at":     exp.UTC().Format(time.RFC3339Nano),
		"oidc_issuer":    issuer,
		"oidc_client_id": "abc",
	}
	if refresh != "" {
		entry["refresh_token"] = refresh
	}
	return entry
}

func readAuth(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".grok", "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var store map[string]any
	if err := json.Unmarshal(data, &store); err != nil {
		t.Fatal(err)
	}
	return store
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
