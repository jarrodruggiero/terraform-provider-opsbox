// Package client implements the opsbox v1 provisioning API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

const maxResponse = 64 << 10

var (
	ErrNotFound = errors.New("opsbox resource not found")
	bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/\-]{43,256}={0,2}$`)
	uploadBusy  = errors.New("opsbox API PUT returned HTTP 503 (both upload slots are busy, retry the apply)")
)

type Client struct {
	endpoint  *url.URL
	token     string
	userAgent string
	http      *http.Client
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
		reason = "check the endpoint, api.token_file and, for HTTPS, api.trusted_tls_proxy and the proxy's X-Forwarded-Proto header"
	}
	return fmt.Sprintf("opsbox API %s returned HTTP %d (%s)", e.method, e.code, reason)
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
		host := endpoint.Hostname()
		ip, _ := netip.ParseAddr(host)
		if !ip.Unmap().IsLoopback() && !strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
			return nil, errors.New("remote opsbox endpoints require HTTPS through a trusted TLS proxy")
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
		http: &http.Client{
			Timeout:   45 * time.Second,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// request never includes the response body, request payload, or token in an
// error. Only the API's specific missing-resource response counts as absence.
func (c *Client) request(ctx context.Context, method, route, contentType string, data []byte, result any, missing string) error {
	target := *c.endpoint
	target.Path = strings.TrimRight(target.Path, "/") + "/api/v1/" + route
	target.RawPath = ""
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(data))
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
		return fmt.Errorf("could not reach the opsbox API for %s", method)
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
	var err error
	const maxAttempts = 5
	for attempt := range maxAttempts {
		err = c.request(ctx, http.MethodPut, "files/"+path, "application/octet-stream", content, &result, "")
		if !errors.Is(err, uploadBusy) || attempt == maxAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After((250 * time.Millisecond) << attempt):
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
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || value == "" || utf8.RuneCountInString(value) > 4096 ||
		strings.ContainsFunc(value, func(r rune) bool {
			return (r < 32 && r != '\t') || r == 127 || r == 0x85 || r == 0x2028 || r == 0x2029
		}) {
		return result, errors.New("environment value must be nonempty and at most 4096 characters, without line breaks or control characters")
	}
	body, err := json.Marshal(struct {
		Value  string `json:"value"`
		Hidden bool   `json:"hidden"`
	}{value, hidden})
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
