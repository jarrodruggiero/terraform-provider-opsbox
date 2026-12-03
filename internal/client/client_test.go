package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func TestMisdirectedRequestNamesTheHostAllowlist(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMisdirectedRequest)
		io.WriteString(w, "Use this box's address, or add the name to OPSBOX_MANAGER_HOSTS.")
	})
	_, err := c.Environment(t.Context(), "TZ")
	if err == nil || !strings.Contains(err.Error(), "HTTP 421") || !strings.Contains(err.Error(), "manager.hosts") {
		t.Fatalf("expected a 421 diagnostic naming manager.hosts, got %v", err)
	}
}

func TestConnectionFailureExplainsTLSErrors(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached a server whose certificate is not trusted")
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	c, err := New(Config{Endpoint: server.URL, APIToken: fixtureToken})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.SSHKey(t.Context())
	if err == nil || !strings.Contains(err.Error(), "could not reach the opsbox API for GET: ") ||
		!strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), fixtureToken) {
		t.Fatalf("expected a TLS connection diagnostic without the token, got %v", err)
	}
}

func TestConnectionFailureHidesProxyCredentials(t *testing.T) {
	inputs := []struct {
		err  error
		want string
	}{
		{
			err:  &url.Error{Op: "Get", URL: "https://opsbox.example.invalid/api/v1/ssh-key", Err: errors.New(`invalid proxy address "http://user:fixture-proxy-secret@proxy.example.invalid:3128": bad port`)},
			want: "the proxy address in HTTPS_PROXY or HTTP_PROXY is invalid",
		},
		{
			err:  errors.New("proxyconnect tcp: dial http://user:fixture-proxy-secret@proxy.example.invalid:3128: connection refused"),
			want: "",
		},
		{
			err:  &url.Error{Op: "Get", URL: "https://opsbox.example.invalid/api/v1/ssh-key", Err: errors.New("x509: certificate signed by unknown authority")},
			want: "x509: certificate signed by unknown authority",
		},
	}
	for i, tc := range inputs {
		got := connectionFailure(tc.err)
		if tc.want != "" && got != tc.want {
			t.Errorf("connectionFailure[%d] = %q, want %q", i, got, tc.want)
		}
		if strings.Contains(got, "fixture-proxy-secret") {
			t.Errorf("connectionFailure[%d] leaked proxy credentials: %q", i, got)
		}
		if i == 1 && !strings.Contains(got, "proxy.example.invalid:3128") {
			t.Errorf("connectionFailure[%d] lost proxy address: %q", i, got)
		}
	}
	// net/url splits user information at the last @, so a password may hold one.
	got := connectionFailure(errors.New("proxyconnect tcp: dial http://user:fixture-proxy@secret@proxy.example.invalid:3128: connection refused"))
	if strings.Contains(got, "fixture-proxy") || strings.Contains(got, "secret@") || !strings.Contains(got, "proxy.example.invalid:3128") {
		t.Errorf("a password holding @ leaked, or the address was lost: %q", got)
	}
}

func TestManagerRefusalsAreShownAndOtherBodiesAreNot(t *testing.T) {
	rows := []struct {
		name   string
		status int
		body   string
		want   string
		secret string
	}{
		{"symbolic link", 400, `{"error":"That path goes through a symbolic link, so the file could land anywhere."}`, "HTTP 400: That path goes through a symbolic link, so the file could land anywhere.", ""},
		{"full disk", 400, `{"error":"The box couldn't save that file: No space left on device."}`, "HTTP 400: The box couldn't save that file: No space left on device.", ""},
		{"failing disk", 400, `{"error":"The box couldn't save that file: Input/output error."}`, "HTTP 400: The box couldn't save that file: Input/output error.", ""},
		{"restricted name", 400, `{"error":"TZ: Set it in the container's environment or config.yaml if the box needs it."}`, "HTTP 400: TZ: Set it in the container's environment or config.yaml if the box needs it.", ""},
		{"reserved name", 400, `{"error":"DISABLE_GROWTHBOOK: It turns Remote Control off."}`, "HTTP 400: DISABLE_GROWTHBOOK: It turns Remote Control off.", ""},
		{"conflict", 409, `{"error":"The existing SSH key's public half couldn't be derived."}`, "HTTP 409: The existing SSH key's public half couldn't be derived.", ""},
		{"known message with extra text", 400, `{"error":"That path goes through a symbolic link, so the file could land anywhere. fixture-echoed-secret"}`, "HTTP 400 (Bad Request)", "fixture-echoed-secret"},
		{"write error with a path", 400, `{"error":"The box couldn't save that file: fixture-echoed-secret/1."}`, "HTTP 400 (Bad Request)", "fixture-echoed-secret"},
		{"echoed token", 502, `{"error":"` + fixtureToken + `"}`, "HTTP 502", fixtureToken},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(row.status)
				io.WriteString(w, row.body)
			})
			_, err := c.PutFile(t.Context(), ".talos/config", []byte("data"))
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("expected %q in error, got %v", row.want, err)
			}
			if row.secret != "" && strings.Contains(err.Error(), row.secret) {
				t.Errorf("error leaked secret: %v", err)
			}
		})
	}
}

func TestUploadsRunTwoAtATime(t *testing.T) {
	var inFlight, maxSeen atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(w, `{"path":".talos/config","revision":"r","size":4}`)
	})
	var wg sync.WaitGroup
	var errs [4]error
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = c.PutFile(t.Context(), ".talos/config", []byte("data"))
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine[%d]: %v", i, err)
		}
	}
	if maxSeen.Load() != 2 {
		t.Errorf("max concurrent uploads = %d, want 2", maxSeen.Load())
	}
}

func TestBusyRetryStopsAtItsBudget(t *testing.T) {
	old := busyRetryFor
	busyRetryFor = time.Second
	t.Cleanup(func() { busyRetryFor = old })
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"The box is handling other uploads. Try again."}`)
	})
	start := time.Now()
	_, err := c.PutFile(t.Context(), ".talos/config", []byte("data"))
	elapsed := time.Since(start)
	if !errors.Is(err, uploadBusy) {
		t.Errorf("expected uploadBusy, got %v", err)
	}
	if calls.Load() < 3 {
		t.Errorf("expected at least 3 calls, got %d", calls.Load())
	}
	if elapsed >= 3*time.Second {
		t.Errorf("retry did not stop in time: %v", elapsed)
	}
}

func TestLimitsNotFoundSuggestsUpdatingOpsbox(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"Not found."}`)
	})
	_, err := c.FileSizeLimit(t.Context())
	if err == nil || !strings.Contains(err.Error(), "/api/v1/limits") || !strings.Contains(err.Error(), "api.trusted_tls_proxy") {
		t.Fatalf("expected a 404 diagnostic mentioning /api/v1/limits and api.trusted_tls_proxy, got %v", err)
	}
}

func TestReservedNamesGiveTheManagersReason(t *testing.T) {
	if err := ValidateEnvironmentName("DISABLE_GROWTHBOOK"); err == nil || !strings.Contains(err.Error(), "It turns Remote Control off.") {
		t.Errorf("DISABLE_GROWTHBOOK: expected error mentioning reason, got %v", err)
	}
	if err := ValidateEnvironmentName("HOME"); err == nil || !strings.Contains(err.Error(), "Everything on the box, its sign-in included, lives under it.") {
		t.Errorf("HOME: expected error mentioning reason, got %v", err)
	}
	if err := ValidateEnvironmentName("EDITOR"); err == nil || !strings.Contains(err.Error(), "Set it in the container's environment or config.yaml if the box needs it.") {
		t.Errorf("EDITOR: expected error mentioning reason, got %v", err)
	}
	if err := ValidateEnvironmentName("home"); err != nil {
		t.Errorf("home: expected nil, got %v", err)
	}
}

func TestEnvironmentValueRules(t *testing.T) {
	valid := []string{
		"x",
		"  padded  ",
		"a\tb",
		strings.Repeat("é", 4096),
		" " + strings.Repeat("x", 4096) + " ",
		// The manager's Python strip() also trims U+001C to U+001F.
		"\x1cvalue\x1f",
	}
	for i, v := range valid {
		if err := ValidateEnvironmentValue(v); err != nil {
			t.Errorf("valid[%d]: unexpected error: %v", i, err)
		}
	}
	invalid := []string{
		"",
		"   ",
		"a\nb",
		"a\rb",
		"a\x00b",
		"a\x7fb",
		"a\u0085b",
		"a\u2028b",
		"a\u2029b",
		"a\x1cb",
		strings.Repeat("x", 4097),
		"\xff",
	}
	for i, v := range invalid {
		if err := ValidateEnvironmentValue(v); err == nil {
			t.Errorf("invalid[%d]: expected error, got nil", i)
		}
	}
	// The line break is inside the value: trimming would remove a trailing one.
	if err := ValidateEnvironmentValue("fixture-secret-value\nmore"); err == nil || strings.Contains(err.Error(), "fixture-secret-value") {
		t.Errorf("expected an error that does not mention the secret value, got %v", err)
	}
}

func TestRequestTimeoutGrowsWithTheUpload(t *testing.T) {
	if got := requestTimeout(0); got != 45*time.Second {
		t.Errorf("requestTimeout(0) = %v, want %v", got, 45*time.Second)
	}
	if got := requestTimeout(256 << 10); got != 46*time.Second {
		t.Errorf("requestTimeout(256<<10) = %v, want %v", got, 46*time.Second)
	}
	if got := requestTimeout(64 << 20); got != 301*time.Second {
		t.Errorf("requestTimeout(64<<20) = %v, want %v", got, 301*time.Second)
	}
}

func TestRequestDeadlineFollowsTheBodySize(t *testing.T) {
	old := requestBase
	requestBase = 100 * time.Millisecond
	t.Cleanup(func() { requestBase = old })
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, `{"path":".talos/config","revision":"r","size":1048576}`)
	})
	// A fixed client timeout would cut off large uploads; each request sets its own.
	if c.http.Timeout != 0 {
		t.Errorf("the client has a fixed timeout of %v", c.http.Timeout)
	}
	if _, err := c.SSHKey(t.Context()); err == nil || !strings.Contains(err.Error(), "did not answer the GET request within") {
		t.Fatalf("a slow answer to a request without a body should time out, got %v", err)
	}
	// 1 MiB adds four seconds, so the same slow answer arrives in time.
	if _, err := c.PutFile(t.Context(), ".talos/config", make([]byte, 1<<20)); err != nil {
		t.Fatalf("a 1 MiB upload should have time for the answer, got %v", err)
	}
}

func TestUploadWaitingForASlotCanBeCancelled(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
		fmt.Fprint(w, `{"path":".talos/config","revision":"r","size":4}`)
	})
	// Free the slots after 500 ms, well after the third upload should have given up.
	time.AfterFunc(500*time.Millisecond, func() { close(release) })
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.PutFile(t.Context(), ".talos/config", []byte("data"))
		}()
	}
	for deadline := time.Now().Add(2 * time.Second); calls.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.PutFile(ctx, ".talos/config", []byte("data"))
	elapsed := time.Since(start)
	wg.Wait()
	if !errors.Is(err, context.DeadlineExceeded) || elapsed > 400*time.Millisecond || calls.Load() != 2 {
		t.Fatalf("a third upload should stop waiting for a slot when cancelled: %v after %v, %d calls", err, elapsed, calls.Load())
	}
}
