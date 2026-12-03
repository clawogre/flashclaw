package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func mockAccess(account string) string {
	p, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": account}})
	return "header." + base64.RawURLEncoding.EncodeToString(p) + ".signature"
}

func testSession(t *testing.T, mux http.Handler) *Session {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s, err := NewSession(filepath.Join(t.TempDir(), "state"))
	require.NoError(t, err)
	s.client = client{http: srv.Client(), endpoints: endpoints{auth: srv.URL, responses: srv.URL + "/responses"}}
	return s
}

func TestDeviceLoginAndCredentialReuse(t *testing.T) {
	var polls atomic.Int32
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			var in map[string]string
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["client_id"] != codexClientID {
				t.Error("bad device request")
			}
			if _, err := fmt.Fprint(w, `{"device_auth_id":"device","user_code":"TEST-CODE","interval":"1"}`); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case "/api/accounts/deviceauth/token":
			if polls.Add(1) == 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if _, err := fmt.Fprint(w, `{"authorization_code":"code","code_verifier":"verifier"}`); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case "/oauth/token":
			if r.ParseForm() != nil || r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("client_id") != codexClientID || r.Form.Get("code_verifier") != "verifier" || r.Form.Get("redirect_uri") != liveEndpoints.auth+"/deviceauth/callback" {
				t.Error("bad device exchange")
			}
			if err := json.NewEncoder(w).Encode(oauthResponse{Access: mockAccess("workspace"), Refresh: "refresh", ExpiresIn: "3600"}); err != nil {
				t.Errorf("write OAuth response: %v", err)
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	if _, err := s.credentials(t.Context()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("missing login: %v", err)
	}
	if err := s.Login(t.Context(), func(v Verification) error {
		if v.URL != loginURL || v.Code != "TEST-CODE" {
			t.Error("unexpected challenge")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cc, err := s.credentials(t.Context())
	if err != nil || cc.Account != "workspace" || cc.Refresh != "refresh" {
		t.Fatalf("reading stored credential: %v", err)
	}
	path := filepath.Join(s.state, tokenFile)
	for p, mode := range map[string]os.FileMode{s.state: 0700, path: 0600} {
		info, e := os.Stat(p)
		if e != nil || info.Mode().Perm() != mode {
			t.Fatalf("private mode for %s: %v", p, e)
		}
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := s.credentials(t.Context()); err == nil {
		t.Fatal("accepted group-readable credential")
	}
}

func seedExpired(t *testing.T, s *Session) {
	t.Helper()
	if err := os.MkdirAll(s.state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: mockAccess("workspace"), Refresh: "prior", Account: "workspace", Expires: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshSerializedAcrossSessions(t *testing.T) {
	var calls atomic.Int32
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "prior" {
			t.Error("bad refresh request")
		}
		calls.Add(1)
		time.Sleep(35 * time.Millisecond)
		if err := json.NewEncoder(w).Encode(oauthResponse{Access: mockAccess("workspace"), Refresh: "rotated", ExpiresIn: "3600"}); err != nil {
			t.Errorf("write OAuth response: %v", err)
		}
	}))
	seedExpired(t, s)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			other := &Session{state: s.state, client: s.client}
			cc, err := other.credentials(t.Context())
			if err != nil || cc.Refresh != "rotated" {
				t.Errorf("refresh: %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh called %d times", calls.Load())
	}
}

func TestInterruptedRefreshRequiresLoginWhenRotationWasLost(t *testing.T) {
	rotated := make(chan struct{})
	var calls atomic.Int32
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("refresh_token") != "prior" {
			t.Error("bad refresh request")
		}
		if calls.Add(1) == 1 {
			close(rotated)
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		if _, err := fmt.Fprint(w, `{"error":{"code":"refresh_token_reused","message":"private detail"}}`); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	seedExpired(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := s.credentials(ctx); result <- err }()
	select {
	case <-rotated:
		cancel()
	case <-time.After(3 * time.Second):
		t.Fatal("mock did not rotate")
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted refresh: %v", err)
	}
	if _, err := s.credentials(t.Context()); !errors.Is(err, ErrLoginRequired) || strings.Contains(err.Error(), "private detail") {
		t.Fatalf("lost rotation: %v", err)
	}
	var saved credentials
	if err := readPrivate(filepath.Join(s.state, tokenFile), &saved); err != nil || saved.Refresh != "prior" {
		t.Fatalf("interrupted refresh overwrote state: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected no blind refresh retries, got %d requests", calls.Load())
	}
}
