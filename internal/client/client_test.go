package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const fixtureToken = "fixture-opsbox-client-token-00000000000000000000"

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New(Config{Endpoint: server.URL + "/proxy/", APIToken: fixtureToken, AllowInsecureHTTP: true, UserAgent: "client-test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFileWritesBinaryPayloadToCredentialPath(t *testing.T) {
	payload := []byte{0x00, 0xfe, '\n', 0xff}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.EscapedPath() != "/proxy/api/v1/files/.talos/config" {
			t.Errorf("unexpected request method or path: %s %s", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("Authorization") != "Bearer "+fixtureToken ||
			r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("User-Agent") != "client-test" {
			t.Error("unexpected request headers")
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || string(got) != string(payload) || r.ContentLength != int64(len(payload)) {
			t.Error("the request did not contain the exact binary payload")
		}
		io.WriteString(w, `{"path":".talos/config","size":4,"revision":"fixture-revision"}`)
	})
	got, err := c.PutFile(t.Context(), ".talos/config", payload)
	if err != nil || got.Size != 4 || got.Revision != "fixture-revision" {
		t.Fatalf("PutFile returned %v, %v", got, err)
	}
}

func TestMissingResourceIsDistinctFromDisabledAPI(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		missing bool
	}{
		{"missing file", `{"error":"Managed file not found."}`, true},
		{"disabled API", `{"error":"Not found."}`, false},
		{"reverse proxy", `<h1>Not found</h1>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, tc.body)
			})
			_, err := c.File(t.Context(), ".talos/config")
			if err == nil || errors.Is(err, ErrNotFound) != tc.missing {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the API client followed a redirect")
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	})
	_, err := c.PutFile(t.Context(), ".talos/config", []byte("secret-fixture-payload"))
	var status *statusError
	if !errors.As(err, &status) || status.code != http.StatusTemporaryRedirect {
		t.Fatalf("expected reported redirect, got %v", err)
	}
}

func TestErrorsDoNotEchoPayloadsOrTokens(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, fixtureToken+" synthetic-secret")
	})
	_, err := c.PutEnvironment(t.Context(), "TEST_TOKEN", "synthetic-secret", false)
	if err == nil || !strings.Contains(err.Error(), "401") ||
		strings.Contains(err.Error(), fixtureToken) || strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatalf("expected a redacted 401 diagnostic, got %v", err)
	}
}

func TestInvalidConfigurationAndInputs(t *testing.T) {
	for _, endpoint := range []string{
		"", "opsbox.example.invalid", "ftp://opsbox.example.invalid",
		"https://alice:secret@opsbox.example.invalid", "https://opsbox.example.invalid/#secret",
		"https://opsbox.example.invalid/?token=secret", "http://opsbox.example.invalid",
	} {
		_, err := New(Config{Endpoint: endpoint, APIToken: fixtureToken})
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected a redacted error for invalid endpoint")
		}
	}
	if _, err := New(Config{Endpoint: "https://opsbox.example.invalid", APIToken: "invalid-token"}); err == nil {
		t.Error("invalid token accepted")
	}
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid input reached the API") })
	for _, name := range []string{"", "../test", "/test", "x//y", "x/./y", "~/test", "x\ny", " test ", ".kube/other", ".KUBE/config", ".config/gh/hosts.yml"} {
		if _, err := c.File(t.Context(), name); err == nil {
			t.Errorf("invalid path accepted: %q", name)
		}
	}
	if _, err := c.PutEnvironment(t.Context(), "BAD-NAME", "value", false); err == nil {
		t.Error("invalid environment name accepted")
	}
	if _, err := c.PutEnvironment(t.Context(), "NAME", "multiple\nlines", false); err == nil {
		t.Error("multiline environment value accepted")
	}
}

func TestFileSizeLimit(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   int64
		err    string
	}{
		{name: "configured", status: 200, body: `{"max_file_size_bytes":2097152}`, want: 2097152},
		{name: "unavailable API", status: 404, body: `{"error":"Not found."}`, err: "api.trusted_tls_proxy"},
		{name: "unauthorized", status: 401, err: "HTTP 401"},
		{name: "invalid", status: 200, body: `{"max_file_size_bytes":0}`, err: "invalid file size limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/proxy/api/v1/limits" ||
					r.Header.Get("Authorization") != "Bearer "+fixtureToken {
					t.Error("unexpected limits request")
				}
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			})
			got, err := c.FileSizeLimit(t.Context())
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("expected %q, got %v", test.err, err)
				}
			} else if err != nil || got != test.want {
				t.Fatalf("limit = %d, err = %v, want %d", got, err, test.want)
			}
		})
	}
}

func TestFileUploadReportsServerSizeRejection(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		fmt.Fprint(w, "payload should not be echoed")
	})
	_, err := c.PutFile(t.Context(), ".talos/config", []byte("payload"))
	if err == nil || !strings.Contains(err.Error(), "7-byte file (HTTP 413)") || strings.Contains(err.Error(), "payload") {
		t.Fatalf("expected a redacted size diagnostic, got %v", err)
	}
}

func TestCancelledRequest(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("cancelled request reached the server") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.SSHKey(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a cancelled context, got %v", err)
	}
}

func TestRejectsMalformedSSHMetadata(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"public_key":"ssh-ed25519 invalid","fingerprint":"SHA256:invalid"}`)
	})
	if _, err := c.SSHKey(t.Context()); err == nil {
		t.Fatal("invalid SSH public key accepted")
	}
}

func TestTokenRules(t *testing.T) {
	for _, tc := range []struct {
		token string
		valid bool
	}{
		{strings.Repeat("ab", 21), false},
		{strings.Repeat("ab", 21) + "c", true},
		{strings.Repeat("ab", 21) + "c==", true},
		{strings.Repeat("a", 43) + "==", false},
		{strings.Repeat("ab", 128) + "=", true},
		{strings.Repeat("ab", 128) + "c", false},
		{"", false}, {"=", false},
	} {
		_, err := New(Config{Endpoint: "https://example.invalid", APIToken: tc.token})
		if (err == nil) != tc.valid {
			t.Errorf("unexpected token validation for length %d", len(tc.token))
		}
	}
}

func TestHTTPRequiresLoopbackAndOptIn(t *testing.T) {
	// The manager's Host check accepts "localhost" in any case, but not "localhost.".
	for _, host := range []string{"localhost", "LOCALHOST", "localhost.", "127.0.0.2", "[::1]", "192.0.2.1", "localhost.example.invalid"} {
		for _, optIn := range []bool{true, false} {
			_, err := New(Config{Endpoint: "http://" + host, APIToken: fixtureToken, AllowInsecureHTTP: optIn})
			want := optIn && host != "192.0.2.1" && host != "localhost.example.invalid" && host != "localhost."
			if (err == nil) != want {
				t.Errorf("host %s opt-in %t: %v", host, optIn, err)
			}
		}
	}
}

func TestEnvironmentRestrictionsApplyOnlyToWrites(t *testing.T) {
	for _, name := range []string{"TZ", "GH_TOKEN", "GIT_AUTHOR_EMAIL", "git_committer_name", "editorial", "TF_VAR_region"} {
		if err := ValidateEnvironmentName(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"name":"EDITOR","hidden":false,"revision":"v1"}`)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("restricted name reached PUT")
		}
	})
	for _, name := range []string{"EDITOR", "PATH", "https_proxy", "Git_Ssh_Command", "TF_CLI_ARGS_plan", "OTEL_EXPORTER", "CODEX_HOME", "HOME"} {
		if _, err := c.PutEnvironment(t.Context(), name, "fixture", false); err == nil {
			t.Errorf("accepted restricted name %s", name)
		}
	}
	if _, err := c.Environment(t.Context(), "EDITOR"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteEnvironment(t.Context(), "EDITOR"); err != nil {
		t.Fatal(err)
	}
}

func TestBusyUploadRetry(t *testing.T) {
	const busy = `{"error":"The box is handling other uploads. Try again."}`
	for _, tc := range []struct {
		name      string
		reply     string
		wantCalls int
		cancel    bool
	}{
		{"busy", busy, 2, false},
		{"proxy unavailable", "unavailable", 1, false},
		{"cancelled", busy, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != "data" {
					t.Error("upload payload changed")
				}
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, tc.reply)
					if tc.cancel {
						cancel()
					}
					return
				}
				fmt.Fprint(w, `{"path":".talos/config","revision":"done","size":4}`)
			})
			_, err := c.PutFile(ctx, ".talos/config", []byte("data"))
			if int(calls.Load()) != tc.wantCalls || (err == nil) != (tc.name == "busy") || (tc.cancel && !errors.Is(err, context.Canceled)) {
				t.Fatalf("%d requests, error %v", calls.Load(), err)
			}
		})
	}
}
