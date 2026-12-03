// Package client implements the opsbox v1 provisioning API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const maxResponse = 64 << 10

// The manager buffers at most two uploads at once, from its page and the API
// together (opsbox files.UPLOAD_SLOTS), and answers a third with HTTP 503. The
// client holds its own uploads to the same number, so Terraform's parallel
// applies never turn each other away.
const uploadSlots = 2

var (
	ErrNotFound = errors.New("opsbox resource not found")
	bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/\-]{43,256}={0,2}$`)
	uploadBusy  = errors.New("opsbox API PUT returned HTTP 503 (the box stayed busy with other uploads; retry the apply)")
	// busyRetryFor bounds how long PutFile keeps retrying while the manager is
	// busy with uploads from its page.
	busyRetryFor = 30 * time.Second
)

type Client struct {
	endpoint  *url.URL
	token     string
	userAgent string
	http      *http.Client
	uploads   chan struct{}
}

type Config struct {
	Endpoint          string
	APIToken          string
	AllowInsecureHTTP bool
	UserAgent         string
}

type File struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Revision string `json:"revision"`
}

type Environment struct {
	Name     string `json:"name"`
	Hidden   bool   `json:"hidden"`
	Revision string `json:"revision"`
}

type SSHKey struct {
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
}

type statusError struct {
	method string
	code   int
}

func (e *statusError) Error() string {
	reason := http.StatusText(e.code)
	switch e.code {
	case http.StatusUnauthorized:
		reason = "check that api_token matches the token file on the box"
	case http.StatusNotFound:
		reason = "check the endpoint and api.token_file; for HTTPS, api.trusted_tls_proxy and the proxy's X-Forwarded-Proto header; " +
			"for HTTP, that the connection reaches the manager on its own loopback, which a Docker-published port does not"
	case http.StatusMisdirectedRequest:
		reason = "add the endpoint's host name to manager.hosts or OPSBOX_MANAGER_HOSTS on the box"
	}
	return fmt.Sprintf("opsbox API %s returned HTTP %d (%s)", e.method, e.code, reason)
}

// managerRefusal matches the manager's own refusals in full. They carry no request
// data, so an error can show them. Any other body stays out of errors, because a
// proxy can echo a request, token and all, back in its error page.
var managerRefusal = regexp.MustCompile(func() string {
	messages := []string{
		"That file path is not available for provisioning.",
		"That file is part of the manager configuration.",
		"That path goes through a symbolic link, so the file could land anywhere.",
		"Part of that path is a file, not a directory.",
		"That's a directory: add the file's name.",
		"The request body arrived cut short.",
		"Give it a value, or use Remove.",
		"That value has a line break or a control character, or is too long.",
		"The SSH directory must be inside the box's home.",
		"There is already an SSH key; remove it first.",
		"ssh-keygen couldn't make the key.",
		"The existing SSH key's public half couldn't be derived.",
		"Couldn't complete the provisioning request.",
	}
	reasons := []string{regexp.QuoteMeta(restrictedReason)}
	for _, reason := range reservedNames {
		reasons = append(reasons, regexp.QuoteMeta(reason))
	}
	patterns := []string{
		// A failed write names only the operating system's reason, such as a full disk.
		// A slash would admit paths, so a failing disk's reason is listed whole.
		`The box couldn't save that file: (?:[A-Za-z][A-Za-z ,'()-]{0,80}|Input/output error)\.`,
		// A refused name, which is not secret, and the manager's reason for it.
		`[A-Za-z_][A-Za-z0-9_]{0,127}: (?:` + strings.Join(reasons, "|") + `)`,
	}
	for _, message := range messages {
		patterns = append(patterns, regexp.QuoteMeta(message))
	}
	return `^(?:` + strings.Join(patterns, "|") + `)$`
}())

// requestBase is the time any request gets, before its body is counted.
var requestBase = 45 * time.Second

// requestTimeout gives a request 45 seconds plus one more for each 256 KiB it
// sends, so the largest upload the manager accepts (64 MiB) has over five minutes.
func requestTimeout(size int) time.Duration {
	return requestBase + time.Duration(size>>18)*time.Second
}

// proxyCredentials matches the user information in a URL, such as a proxy's
// password, up to the last @ before the host, as net/url splits it.
var proxyCredentials = regexp.MustCompile(`://[^/?#\s"]*@`)

// connectionFailure says why a request got no response. Go's transport errors never
// include request headers or bodies, and the request URL, which New keeps free of
// credentials, is dropped. The exception is a proxy address from the environment
// that Go can't parse: it quotes the raw value, which can hold a password.
func connectionFailure(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	message := err.Error()
	if strings.Contains(message, "invalid proxy address") {
		return "the proxy address in HTTPS_PROXY or HTTP_PROXY is invalid"
	}
	return proxyCredentials.ReplaceAllString(message, "://")
}

func New(cfg Config) (*Client, error) {
	endpoint, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.Opaque != "" || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.Scheme != "https" && endpoint.Scheme != "http") {
		return nil, errors.New("endpoint must be an HTTPS or HTTP URL without credentials, query, or fragment")
	}
	var transport http.RoundTripper
	if endpoint.Scheme == "http" {
		// The manager accepts plain HTTP only from its own loopback, and its Host
		// check allows an IP address or exactly "localhost", not "localhost.".
		host := endpoint.Hostname()
		ip, _ := netip.ParseAddr(host)
		if !ip.Unmap().IsLoopback() && !strings.EqualFold(host, "localhost") {
			return nil, errors.New("an HTTP endpoint must be localhost or a loopback IP address; reach a remote box over HTTPS through a trusted TLS proxy")
		}
		if !cfg.AllowInsecureHTTP {
			return nil, errors.New("set allow_insecure_http to use a loopback HTTP endpoint")
		}
		// Keep a plaintext bearer on the loopback connection even when the
		// process has an HTTP proxy configured.
		transport = &http.Transport{}
	}
	token := strings.TrimSpace(cfg.APIToken)
	core := strings.TrimRight(token, "=")
	if !bearerToken.MatchString(token) || strings.Trim(core, core[:1]) == "" {
		return nil, errors.New("api_token must contain 43 to 256 bearer-token characters before optional padding and cannot be a single repeated character")
	}
	return &Client{
		endpoint:  endpoint,
		token:     token,
		userAgent: cfg.UserAgent,
		// Each request sets its own deadline (requestTimeout), so the client has none.
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		uploads: make(chan struct{}, uploadSlots),
	}, nil
}

// request never includes the response body, request payload, or token in an
// error. Only the API's specific missing-resource response counts as absence.
func (c *Client) request(ctx context.Context, method, route, contentType string, data []byte, result any, missing string) error {
	target := *c.endpoint
	target.Path = strings.TrimRight(target.Path, "/") + "/api/v1/" + route
	target.RawPath = ""
	timeout := requestTimeout(len(data))
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, method, target.String(), bytes.NewReader(data))
	if err != nil {
		return errors.New("could not build the opsbox API request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if requestCtx.Err() != nil {
			return fmt.Errorf("the opsbox API did not answer the %s request within %s", method, timeout)
		}
		return fmt.Errorf("could not reach the opsbox API for %s: %s", method, connectionFailure(err))
	}
	defer resp.Body.Close()

	if result == nil && resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != http.StatusOK || result == nil {
		var detail struct {
			Error string `json:"error"`
		}
		// Match known manager errors only. Proxies can echo secrets in error bodies.
		if decode(resp.Body, &detail) == nil {
			switch {
			case resp.StatusCode == http.StatusNotFound && missing != "" && detail.Error == missing:
				return ErrNotFound
			case resp.StatusCode == http.StatusServiceUnavailable && method == http.MethodPut &&
				strings.HasPrefix(route, "files/") && detail.Error == "The box is handling other uploads. Try again.":
				return uploadBusy
			case resp.StatusCode == http.StatusBadRequest && method == http.MethodPut &&
				detail.Error == "Provision static credentials without executable helpers.":
				switch route {
				case "files/.kube/config":
					return errors.New("opsbox API PUT returned HTTP 400: supply a single kubeconfig YAML mapping with static credentials and no exec or auth-provider keys")
				case "files/.terraform.d/credentials.tfrc.json":
					return errors.New("opsbox API PUT returned HTTP 400: supply a Terraform credentials JSON object containing only credentials with a token string for each host")
				}
			case resp.StatusCode != http.StatusRequestEntityTooLarge && managerRefusal.MatchString(detail.Error):
				return fmt.Errorf("opsbox API %s returned HTTP %d: %s", method, resp.StatusCode, detail.Error)
			}
		}
		return &statusError{method: method, code: resp.StatusCode}
	}
	return decode(resp.Body, result)
}

func decode(body io.Reader, result any) error {
	data, err := io.ReadAll(io.LimitReader(body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return errors.New("could not read the opsbox API response")
	}
	if json.Unmarshal(data, result) != nil {
		return errors.New("opsbox API returned invalid JSON")
	}
	return nil
}

// FileSizeLimit reads the active upload limit from the provisioning API.
func (c *Client) FileSizeLimit(ctx context.Context) (int64, error) {
	var result struct {
		MaxFileSizeBytes int64 `json:"max_file_size_bytes"`
	}
	err := c.request(ctx, http.MethodGet, "limits", "", nil, &result, "")
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusNotFound {
		return 0, fmt.Errorf("%w. An opsbox build without the /api/v1/limits endpoint also answers 404, so update opsbox if the rest of the API works", err)
	}
	if err != nil {
		return 0, err
	}
	if result.MaxFileSizeBytes < 1 {
		return 0, errors.New("opsbox API returned an invalid file size limit")
	}
	return result.MaxFileSizeBytes, nil
}

func (c *Client) File(ctx context.Context, path string) (File, error) {
	var result File
	if err := ValidatePath(path); err != nil {
		return result, err
	}
	err := c.request(ctx, http.MethodGet, "files/"+path, "", nil, &result, "Managed file not found.")
	return result, fileResult(result, path, err)
}

func (c *Client) PutFile(ctx context.Context, path string, content []byte) (File, error) {
	var result File
	if err := ValidatePath(path); err != nil {
		return result, err
	}
	select {
	case c.uploads <- struct{}{}:
		defer func() { <-c.uploads }()
	case <-ctx.Done():
		return result, ctx.Err()
	}
	// Uploads from the manager's page can still fill both slots. Back off
	// exponentially, up to 4 seconds a wait, with jitter so that resources applied
	// in parallel don't retry in step, until busyRetryFor runs out.
	deadline := time.Now().Add(busyRetryFor)
	var err error
	for attempt := 0; ; attempt++ {
		err = c.request(ctx, http.MethodPut, "files/"+path, "application/octet-stream", content, &result, "")
		wait := (250 * time.Millisecond) << min(attempt, 4)
		wait = wait/2 + rand.N(wait/2)
		if !errors.Is(err, uploadBusy) || time.Now().Add(wait).After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(wait):
		}
	}
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusRequestEntityTooLarge {
		return result, fmt.Errorf("opsbox or its proxy rejected the %d-byte file (HTTP 413); check the configured upload limit", len(content))
	}
	if err := fileResult(result, path, err); err != nil {
		return result, err
	}
	if result.Size != int64(len(content)) {
		return result, errors.New("opsbox API returned an unexpected size for the uploaded file")
	}
	return result, nil
}

func fileResult(result File, path string, err error) error {
	if err == nil && (result.Path != path || result.Revision == "" || result.Size < 0) {
		return errors.New("opsbox API returned invalid file metadata")
	}
	return err
}

func (c *Client) DeleteFile(ctx context.Context, path string) error {
	if err := ValidatePath(path); err != nil {
		return err
	}
	return c.request(ctx, http.MethodDelete, "files/"+path, "", nil, nil, "")
}

func (c *Client) Environment(ctx context.Context, name string) (Environment, error) {
	var result Environment
	if err := validateEnvironmentIdentifier(name); err != nil {
		return result, err
	}
	err := c.request(ctx, http.MethodGet, "environment/"+name, "", nil, &result, "Saved environment variable not found.")
	return result, environmentResult(result, name, err)
}

func (c *Client) PutEnvironment(ctx context.Context, name, value string, hidden bool) (Environment, error) {
	var result Environment
	if err := ValidateEnvironmentName(name); err != nil {
		return result, err
	}
	if err := ValidateEnvironmentValue(value); err != nil {
		return result, err
	}
	body, err := json.Marshal(struct {
		Value  string `json:"value"`
		Hidden bool   `json:"hidden"`
	}{trimValue(value), hidden})
	if err != nil {
		return result, errors.New("could not encode the environment value")
	}
	err = c.request(ctx, http.MethodPut, "environment/"+name, "application/json", body, &result, "")
	return result, environmentResult(result, name, err)
}

func environmentResult(result Environment, name string, err error) error {
	if err == nil && (result.Name != name || result.Revision == "") {
		return errors.New("opsbox API returned invalid environment metadata")
	}
	return err
}

func (c *Client) DeleteEnvironment(ctx context.Context, name string) error {
	if err := validateEnvironmentIdentifier(name); err != nil {
		return err
	}
	return c.request(ctx, http.MethodDelete, "environment/"+name, "", nil, nil, "")
}

func (c *Client) SSHKey(ctx context.Context) (SSHKey, error) {
	var result SSHKey
	err := c.request(ctx, http.MethodGet, "ssh-key", "", nil, &result, "SSH key not found.")
	return result, sshResult(result, err)
}

func (c *Client) EnsureSSHKey(ctx context.Context) (SSHKey, error) {
	var result SSHKey
	err := c.request(ctx, http.MethodPut, "ssh-key", "", nil, &result, "")
	return result, sshResult(result, err)
}

func sshResult(result SSHKey, err error) error {
	if err == nil {
		public, _, _, rest, parseErr := ssh.ParseAuthorizedKey([]byte(result.PublicKey))
		if parseErr != nil || len(rest) != 0 || len(strings.Fields(result.PublicKey)) != 2 ||
			strings.ContainsAny(result.PublicKey, "\r\n") || ssh.FingerprintSHA256(public) != result.Fingerprint {
			return errors.New("opsbox API returned invalid SSH public metadata")
		}
	}
	return err
}

func (c *Client) DeleteSSHKey(ctx context.Context) error {
	return c.request(ctx, http.MethodDelete, "ssh-key", "", nil, nil, "")
}
