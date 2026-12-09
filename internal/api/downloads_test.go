package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/cores/corestest"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func TestValidatePublicURLAndServerNew(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: "https://panel.example.com", want: "https://panel.example.com"},
		{raw: "https://panel.example.com/", want: "https://panel.example.com"},
		{raw: "http://127.0.0.1:8088", want: "http://127.0.0.1:8088"},
		{raw: "https://[::1]:8088/", want: "https://[::1]:8088"},
		{raw: "http://[2001:db8::1]", want: "http://[2001:db8::1]"},
	}
	for _, tc := range validCases {
		got, err := validatePublicURL(tc.raw)
		if err != nil {
			t.Errorf("validatePublicURL(%q) returned unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Errorf("validatePublicURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	invalidCases := []string{
		"panel.example.com",
		"ftp://panel.example.com",
		"javascript://panel.example.com",
		"https://panel.example.com/subpath",
		"https://panel.example.com?a=1",
		"https://panel.example.com?",
		"https://panel.example.com#frag",
		"https://user:pass@panel.example.com",
		"https://panel.example.com:abc",
		"https://panel.example.com:0",
		"https://panel.example.com:65536",
		"https://panel.example.com:",
		"https://panel.example.com';id;#",
		"https://::1:8088",
		"https://999.999.999.999",
	}
	for _, raw := range invalidCases {
		if got, err := validatePublicURL(raw); err == nil {
			t.Errorf("validatePublicURL(%q) = %q, want error", raw, got)
		}
	}

	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	secretVault, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(filepath.Join(t.TempDir(), "api.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	github := corestest.GitHub(t)

	if _, err := New(Config{
		Store: database, AdminToken: testAdminToken, Cores: corestest.Client(t, github),
		PublicURL: "https://panel.example.com';id;#",
	}); err == nil {
		t.Fatal("New accepted an invalid PublicURL")
	}

	srv, err := New(Config{
		Store: database, AdminToken: testAdminToken, Cores: corestest.Client(t, github),
		PublicURL: "https://[::1]:8088/",
	})
	if err != nil {
		t.Fatalf("New rejected valid IPv6 PublicURL: %v", err)
	}
	if srv.publicURL != "https://[::1]:8088" {
		t.Fatalf("server.publicURL = %q, want %q", srv.publicURL, "https://[::1]:8088")
	}
}

func TestExternalURLTrustedProxyAndHostValidation(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)

	cases := []struct {
		name       string
		remoteAddr string
		host       string
		proto      []string
		want       string
	}{
		{
			name:       "untrusted peer ignores X-Forwarded-Proto",
			remoteAddr: "203.0.113.10:40000",
			host:       "panel.example.com",
			proto:      []string{"http"},
			want:       "https://panel.example.com",
		},
		{
			name:       "trusted proxy accepts lowercase http",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com:8088",
			proto:      []string{"http"},
			want:       "http://panel.example.com:8088",
		},
		{
			name:       "trusted proxy comma-separated https first",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com",
			proto:      []string{"https, http"},
			want:       "https://panel.example.com",
		},
		{
			name:       "trusted proxy comma-separated http first",
			remoteAddr: "[::1]:40000",
			host:       "[::1]:8088",
			proto:      []string{"http, https"},
			want:       "http://[::1]:8088",
		},
		{
			name:       "trusted proxy rejects uppercase scheme and defaults to https",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com",
			proto:      []string{"HTTP"},
			want:       "https://panel.example.com",
		},
		{
			name:       "trusted proxy rejects injected scheme and defaults to https",
			remoteAddr: "127.0.0.1:40000",
			host:       "127.0.0.1:8088",
			proto:      []string{"https';echo_PORTOLAN_MARKER#'"},
			want:       "https://127.0.0.1:8088",
		},
		{
			name:       "trusted proxy rejects invalid first hop before http",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com",
			proto:      []string{"evil, http"},
			want:       "https://panel.example.com",
		},
		{
			name:       "valid bracketed IPv6 without port",
			remoteAddr: "203.0.113.10:40000",
			host:       "[2001:db8::1]",
			want:       "https://[2001:db8::1]",
		},
		{
			name:       "invalid host with shell metacharacters",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com';id;#",
			want:       "",
		},
		{
			name:       "invalid host with path",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com/evil",
			want:       "",
		},
		{
			name:       "invalid host with non-numeric port",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com:abc",
			want:       "",
		},
		{
			name:       "invalid host with out-of-range port",
			remoteAddr: "127.0.0.1:40000",
			host:       "panel.example.com:70000",
			want:       "",
		},
		{
			name:       "invalid unbracketed IPv6 host",
			remoteAddr: "127.0.0.1:40000",
			host:       "::1",
			want:       "",
		},
		{
			name:       "invalid empty host",
			remoteAddr: "127.0.0.1:40000",
			host:       "",
			want:       "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/servers", nil)
			req.RemoteAddr = tc.remoteAddr
			req.Host = tc.host
			for _, value := range tc.proto {
				req.Header.Add("X-Forwarded-Proto", value)
			}
			if got := server.externalURL(req); got != tc.want {
				t.Fatalf("externalURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{in: "https://panel.example.com", want: "'https://panel.example.com'"},
		{in: "a'b'c", want: `'a'\''b'\''c'`},
		{in: "$arch`id`;rm -rf /", want: "'$arch`id`;rm -rf /'"},
	}
	for _, tc := range cases {
		if got := shellQuote(tc.in); got != tc.want {
			t.Errorf("shellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBootstrapAndEnrollmentRejectInjectedProtoAndInvalidHost(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	downloads := t.TempDir()
	for _, name := range []string{"portolan-agent-linux-amd64", "portolan-agent-linux-arm64"} {
		if err := os.WriteFile(filepath.Join(downloads, name), []byte("agent-binary"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server.downloadsDir = downloads
	for _, target := range []model.CoreTarget{
		{Core: model.CoreSingBox, Version: "1.14.3", SHA256: map[string]string{"amd64": strings.Repeat("a", 64), "arm64": strings.Repeat("b", 64)}},
		{Core: model.CoreRealm, Version: "2.9.6", SHA256: map[string]string{"amd64": strings.Repeat("c", 64), "arm64": strings.Repeat("d", 64)}},
	} {
		if err := server.store.SetCoreTarget(context.Background(), target); err != nil {
			t.Fatal(err)
		}
	}

	handler := server.Handler()
	session := loginAs(t, handler, "127.0.0.1:41000", testAdminToken, "")
	if session.code != http.StatusOK {
		t.Fatalf("login failed: %d %v", session.code, session.body)
	}

	injectedProto := "https';echo_PORTOLAN_MARKER#'"

	for _, remoteAddr := range []string{"127.0.0.1:41001", "203.0.113.20:41001"} {
		createReq := authenticatedRequest(http.MethodPost, "/api/v1/servers",
			[]byte(`{"name":"Edge `+remoteAddr+`","address":"203.0.113.9","region":"US"}`), session.cookie, session.csrf)
		createReq.RemoteAddr = remoteAddr
		createReq.Host = "127.0.0.1:8088"
		createReq.Header.Set("X-Forwarded-Proto", injectedProto)
		createRec := httptest.NewRecorder()
		handler.ServeHTTP(createRec, createReq)
		if createRec.Code != http.StatusCreated {
			t.Fatalf("createServer returned %d: %s", createRec.Code, createRec.Body.String())
		}
		var created struct {
			Server struct {
				ID string `json:"id"`
			} `json:"server"`
			EnrollmentToken string `json:"enrollment_token"`
			EnrollmentHint  string `json:"enrollment_hint"`
		}
		if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(created.EnrollmentHint, injectedProto) || strings.Contains(created.EnrollmentHint, "PORTOLAN_MARKER") {
			t.Fatalf("enrollment_hint leaked injected proto: %q", created.EnrollmentHint)
		}
		wantHint := "curl -fsSL 'https://127.0.0.1:8088/api/v1/agent/bootstrap/" + created.EnrollmentToken + "' | sudo sh"
		if created.EnrollmentHint != wantHint {
			t.Fatalf("enrollment_hint = %q, want %q", created.EnrollmentHint, wantHint)
		}

		rotateReq := authenticatedRequest(http.MethodPost, "/api/v1/servers/"+created.Server.ID+"/enrollment", nil, session.cookie, session.csrf)
		rotateReq.RemoteAddr = remoteAddr
		rotateReq.Host = "127.0.0.1:8088"
		rotateReq.Header.Set("X-Forwarded-Proto", injectedProto)
		rotateRec := httptest.NewRecorder()
		handler.ServeHTTP(rotateRec, rotateReq)
		if rotateRec.Code != http.StatusCreated {
			t.Fatalf("rotateServerEnrollment returned %d: %s", rotateRec.Code, rotateRec.Body.String())
		}
		var rotated struct {
			EnrollmentToken string `json:"enrollment_token"`
			EnrollmentHint  string `json:"enrollment_hint"`
		}
		if err := json.Unmarshal(rotateRec.Body.Bytes(), &rotated); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rotated.EnrollmentHint, injectedProto) || strings.Contains(rotated.EnrollmentHint, "PORTOLAN_MARKER") {
			t.Fatalf("rotated enrollment_hint leaked injected proto: %q", rotated.EnrollmentHint)
		}

		bootReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent/bootstrap/"+rotated.EnrollmentToken, nil)
		bootReq.RemoteAddr = remoteAddr
		bootReq.Host = "127.0.0.1:8088"
		bootReq.Header.Set("X-Forwarded-Proto", injectedProto)
		bootRec := httptest.NewRecorder()
		handler.ServeHTTP(bootRec, bootReq)
		if bootRec.Code != http.StatusOK {
			t.Fatalf("agentBootstrap returned %d: %s", bootRec.Code, bootRec.Body.String())
		}
		script := bootRec.Body.String()
		if strings.Contains(script, injectedProto) || strings.Contains(script, "PORTOLAN_MARKER") {
			t.Fatalf("bootstrap script leaked injected proto:\n%s", script)
		}
		for _, want := range []string{
			`'https://127.0.0.1:8088/api/v1/agent/downloads/` + rotated.EnrollmentToken + `/install-agent.sh'`,
			`--panel 'https://127.0.0.1:8088' --token '` + rotated.EnrollmentToken + `'`,
			`--agent-url 'https://127.0.0.1:8088/api/v1/agent/downloads/` + rotated.EnrollmentToken + `/portolan-agent-linux-'"$arch"`,
			`--sing-box-url 'https://127.0.0.1:8088/api/v1/agent/downloads/` + rotated.EnrollmentToken + `/cores/sing-box/'"$arch"`,
			`--realm-url 'https://127.0.0.1:8088/api/v1/agent/downloads/` + rotated.EnrollmentToken + `/cores/realm/'"$arch"`,
		} {
			if !strings.Contains(script, want) {
				t.Fatalf("bootstrap script missing %q:\n%s", want, script)
			}
		}
		if shPath, err := exec.LookPath("sh"); err == nil {
			cmd := exec.Command(shPath, "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generated bootstrap script failed sh -n: %v\n%s", err, out)
			}
		}

		badHostReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent/bootstrap/"+rotated.EnrollmentToken, nil)
		badHostReq.RemoteAddr = remoteAddr
		badHostReq.Host = "panel.example.com';id;#"
		badHostRec := httptest.NewRecorder()
		handler.ServeHTTP(badHostRec, badHostReq)
		if badHostRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("bootstrap with invalid host returned %d, want 503", badHostRec.Code)
		}
	}

	badHostCreate := authenticatedRequest(http.MethodPost, "/api/v1/servers",
		[]byte(`{"name":"Bad Host","address":"203.0.113.10","region":"US"}`), session.cookie, session.csrf)
	badHostCreate.RemoteAddr = "127.0.0.1:41002"
	badHostCreate.Host = "panel.example.com';id;#"
	badHostRec := httptest.NewRecorder()
	handler.ServeHTTP(badHostRec, badHostCreate)
	if badHostRec.Code != http.StatusCreated {
		t.Fatalf("createServer with invalid host returned %d: %s", badHostRec.Code, badHostRec.Body.String())
	}
	var badHostResp struct {
		EnrollmentToken string `json:"enrollment_token"`
		EnrollmentHint  string `json:"enrollment_hint"`
	}
	if err := json.Unmarshal(badHostRec.Body.Bytes(), &badHostResp); err != nil {
		t.Fatal(err)
	}
	wantFallback := "portolan-agent enroll --panel https://panel.example.com --token '" + badHostResp.EnrollmentToken + "'"
	if badHostResp.EnrollmentHint != wantFallback {
		t.Fatalf("enrollment_hint with invalid host = %q, want %q", badHostResp.EnrollmentHint, wantFallback)
	}
}

func TestEnrollmentResponseShellQuotesToken(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	server.publicURL = "https://panel.example.com"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers", nil)

	fallback := server.enrollmentResponse(req, model.Server{}, "tok'en")
	if got, want := fallback["enrollment_hint"], `portolan-agent enroll --panel https://panel.example.com --token 'tok'\''en'`; got != want {
		t.Fatalf("fallback hint = %q, want %q", got, want)
	}

	server.downloadsDir = t.TempDir()
	hosted := server.enrollmentResponse(req, model.Server{}, "tok'en")
	if got, want := hosted["enrollment_hint"], `curl -fsSL 'https://panel.example.com/api/v1/agent/bootstrap/tok'\''en' | sudo sh`; got != want {
		t.Fatalf("hosted hint = %q, want %q", got, want)
	}
}
