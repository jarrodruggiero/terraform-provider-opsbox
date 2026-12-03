// Package tfcupload publishes a release that GoReleaser built to an HCP
// Terraform private registry, through its API for private providers: it
// creates the version, uploads the checksum file and its signature, then
// creates each platform and uploads its zip.
package tfcupload

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Config says what to publish, and where.
type Config struct {
	// API is the registry API's base, such as https://app.terraform.io/api/v2.
	API string
	// Organization owns the registry; Namespace is the provider's namespace
	// in it, which for a private provider is the organization's name.
	Organization, Namespace string
	// Name is the provider's name: opsbox for terraform-provider-opsbox.
	Name string
	// Version is the release's version, without a leading v.
	Version string
	// KeyID is the registry's id of the GPG key that signed the checksums.
	KeyID string
	// Dist is the directory GoReleaser wrote the release to.
	Dist string
	// Token is the API token. It is sent to API, and nowhere else.
	Token string
	// Client is the HTTP client, nil for one with a five-minute timeout.
	Client *http.Client
}

var (
	// versionPattern is a semantic version without its v.
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	// keyIDPattern is a GPG key id as the registry gives it.
	keyIDPattern = regexp.MustCompile(`^[0-9A-Fa-f]{16}$`)
	// operatingSystems and architectures are what .goreleaser.yml builds,
	// named as Terraform names them. A zip for anything else is refused: the
	// registry would offer it under a name no Terraform asks for.
	operatingSystems = []string{"darwin", "freebsd", "linux", "windows"}
	architectures    = []string{"386", "amd64", "arm", "arm64"}
	// protocols are the plugin protocols the provider serves, as
	// terraform-registry-manifest.json lists them.
	protocols = []string{"6.0"}
)

// platform is one zip of the release.
type platform struct {
	os, arch, filename, shasum string
	data                       []byte
}

// Check changes nothing: it checks the configuration, that the token can
// read the provider, and that the registry does not have the version yet.
// The release workflow runs it before GoReleaser publishes anything.
func Check(ctx context.Context, cfg Config) error {
	if err := checkConfig(cfg); err != nil {
		return err
	}
	return newUploader(cfg).check(ctx)
}

// Upload publishes the release. It checks every file, and then the
// registry as Check does, before it changes anything, and it stops at the
// first failure. A version the registry has already is never replaced.
func Upload(ctx context.Context, cfg Config) error {
	if err := checkConfig(cfg); err != nil {
		return err
	}
	prefix := "terraform-provider-" + cfg.Name + "_" + cfg.Version
	sums, err := os.ReadFile(filepath.Join(cfg.Dist, prefix+"_SHA256SUMS"))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(cfg.Dist, prefix+"_SHA256SUMS.sig"))
	if err != nil {
		return err
	}
	platforms, err := platformsOf(cfg.Dist, prefix, sums)
	if err != nil {
		return err
	}
	u := newUploader(cfg)
	if err := u.check(ctx); err != nil {
		return err
	}

	versions := u.provider + "/versions"
	links, err := u.create(ctx, versions, "registry-provider-versions", map[string]any{
		"version": cfg.Version, "key-id": cfg.KeyID, "protocols": protocols,
	}, []string{"shasums-uploaded", "shasums-sig-uploaded"}, []string{"shasums-upload", "shasums-sig-upload"})
	if err != nil {
		return fmt.Errorf("creating version %s: %w", cfg.Version, err)
	}
	if err := u.put(ctx, links["shasums-upload"], sums); err != nil {
		return fmt.Errorf("uploading the checksums: %w", err)
	}
	if err := u.put(ctx, links["shasums-sig-upload"], sig); err != nil {
		return fmt.Errorf("uploading the checksums' signature: %w", err)
	}
	for _, p := range platforms {
		links, err := u.create(ctx, versions+"/"+url.PathEscape(cfg.Version)+"/platforms", "registry-provider-platforms", map[string]any{
			"os": p.os, "arch": p.arch, "shasum": p.shasum, "filename": p.filename,
		}, []string{"provider-binary-uploaded"}, []string{"provider-binary-upload"})
		if err != nil {
			return fmt.Errorf("creating platform %s_%s: %w", p.os, p.arch, err)
		}
		if err := u.put(ctx, links["provider-binary-upload"], p.data); err != nil {
			return fmt.Errorf("uploading %s: %w", p.filename, err)
		}
	}
	return nil
}

// checkConfig refuses a configuration the registry would refuse, or that
// would send the token in clear.
func checkConfig(cfg Config) error {
	switch {
	case !versionPattern.MatchString(cfg.Version):
		return fmt.Errorf("%q is not a version such as 1.2.3", cfg.Version)
	case !keyIDPattern.MatchString(cfg.KeyID):
		return fmt.Errorf("%q is not a GPG key id of 16 hex characters", cfg.KeyID)
	case cfg.Organization == "" || cfg.Namespace == "" || cfg.Name == "":
		return errors.New("the organization, the namespace and the provider's name are all needed")
	case cfg.Token == "":
		return errors.New("no API token was given")
	}
	api, err := url.Parse(cfg.API)
	if err != nil || api.Host == "" || (api.Scheme != "https" && (api.Scheme != "http" || !loopback(api.Hostname()))) {
		return fmt.Errorf("the API must be an https URL, not %q", cfg.API)
	}
	return nil
}

// loopback reports whether host is this machine, the one place the token
// may go without TLS: a fake registry in a test.
func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// platformsOf reads the zips the checksum file lists, sorted, and checks
// each against its checksum. Other files it lists, such as the registry
// manifest, are not platforms.
func platformsOf(dist, prefix string, sums []byte) ([]platform, error) {
	var platforms []platform
	seen := map[string]bool{}
	lines := bufio.NewScanner(bytes.NewReader(sums))
	for lines.Scan() {
		shasum, filename, ok := strings.Cut(lines.Text(), "  ")
		if !ok {
			return nil, fmt.Errorf("the checksum file has a line that is not a checksum and a file name: %q", lines.Text())
		}
		rest, ok := strings.CutPrefix(filename, prefix+"_")
		if !ok || !strings.HasSuffix(rest, ".zip") {
			continue
		}
		if seen[filename] {
			return nil, fmt.Errorf("the checksum file lists %s twice", filename)
		}
		seen[filename] = true
		goos, goarch, ok := strings.Cut(strings.TrimSuffix(rest, ".zip"), "_")
		if !ok || !slices.Contains(operatingSystems, goos) || !slices.Contains(architectures, goarch) {
			return nil, fmt.Errorf("%s is not named for one of the platforms .goreleaser.yml builds", filename)
		}
		data, err := os.ReadFile(filepath.Join(dist, filename))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != shasum {
			return nil, fmt.Errorf("%s does not match its checksum: %s, want %s", filename, got, shasum)
		}
		platforms = append(platforms, platform{os: goos, arch: goarch, filename: filename, shasum: shasum, data: data})
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	if len(platforms) == 0 {
		return nil, errors.New("the checksum file lists no zip of this version")
	}
	slices.SortFunc(platforms, func(a, b platform) int { return strings.Compare(a.filename, b.filename) })
	return platforms, nil
}

type uploader struct {
	cfg    Config
	client *http.Client
	// provider is the provider's URL in the API.
	provider string
}

func newUploader(cfg Config) uploader {
	client := &http.Client{Timeout: 5 * time.Minute}
	if cfg.Client != nil {
		c := *cfg.Client
		client = &c
	}
	// No redirect is followed: the token goes to the API alone, and an
	// upload that was redirected would be sent again as a GET, without its
	// file, and could seem to succeed.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return uploader{cfg: cfg, client: client, provider: fmt.Sprintf("%s/organizations/%s/registry-providers/private/%s/%s",
		strings.TrimSuffix(cfg.API, "/"), url.PathEscape(cfg.Organization), url.PathEscape(cfg.Namespace), url.PathEscape(cfg.Name))}
}

// check reads the provider, which proves the token and the address, and
// looks for the version, which must not be there.
func (u uploader) check(ctx context.Context) error {
	resp, answer, err := u.do(ctx, http.MethodGet, u.provider, nil, true)
	if err != nil {
		return fmt.Errorf("reading the provider: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the token cannot read the provider %s/%s: the registry answered %s: %s",
			u.cfg.Namespace, u.cfg.Name, resp.Status, excerpt(answer))
	}
	resp, answer, err = u.do(ctx, http.MethodGet, u.provider+"/versions/"+url.PathEscape(u.cfg.Version), nil, true)
	switch {
	case err != nil:
		return fmt.Errorf("looking for version %s: %w", u.cfg.Version, err)
	case resp.StatusCode == http.StatusOK:
		return fmt.Errorf("version %s is in the registry already, and is never replaced: delete it there to publish it again", u.cfg.Version)
	case resp.StatusCode != http.StatusNotFound:
		return fmt.Errorf("looking for version %s, the registry answered %s: %s", u.cfg.Version, resp.Status, excerpt(answer))
	}
	return nil
}

// create posts a JSON:API document of the type and attributes given, and
// returns the links the answer must hold. An answer whose uploaded flags
// say it has its files already is refused: nothing is uploaded over them.
func (u uploader) create(ctx context.Context, endpoint, kind string, attributes map[string]any, uploaded, want []string) (map[string]string, error) {
	body, err := json.Marshal(map[string]any{"data": map[string]any{"type": kind, "attributes": attributes}})
	if err != nil {
		return nil, err
	}
	resp, answer, err := u.do(ctx, http.MethodPost, endpoint, body, true)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("the registry answered %s: %s", resp.Status, excerpt(answer))
	}
	var doc struct {
		Data struct {
			Attributes map[string]any `json:"attributes"`
			Links      map[string]any `json:"links"`
		} `json:"data"`
	}
	if err := json.Unmarshal(answer, &doc); err != nil {
		return nil, fmt.Errorf("the registry's answer is not JSON:API: %w", err)
	}
	for _, name := range uploaded {
		if doc.Data.Attributes[name] == true {
			return nil, fmt.Errorf("the registry's answer says it has its files already (%s): nothing is uploaded over them", name)
		}
	}
	links := map[string]string{}
	for _, name := range want {
		link, _ := doc.Data.Links[name].(string)
		if link == "" {
			return nil, fmt.Errorf("the registry's answer has no %s link", name)
		}
		links[name] = link
	}
	return links, nil
}

// put uploads data to an upload link. The link is the credential, so no
// token is sent with it, and no error names it.
func (u uploader) put(ctx context.Context, link string, data []byte) error {
	resp, answer, err := u.do(ctx, http.MethodPut, link, data, false)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the upload answered %s: %s", resp.Status, excerpt(answer))
	}
	return nil
}

// do sends a request, with the token only when auth is set, and reads up
// to 1 MiB of the answer. Its errors never hold the URL: an upload link is
// a credential, and the release workflow's log is public once the
// repository is.
func (u uploader) do(ctx context.Context, method, link string, body []byte, auth bool) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, link, reader)
	if err != nil {
		return nil, nil, errors.New("the link is not a URL")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+u.cfg.Token)
		if body != nil {
			req.Header.Set("Content-Type", "application/vnd.api+json")
		}
	}
	resp, err := u.client.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, err
	}
	return resp, answer, nil
}

// excerpt is the start of an answer, on one line, for an error message.
func excerpt(answer []byte) string {
	text := strings.Join(strings.Fields(string(answer)), " ")
	if runes := []rune(text); len(runes) > 300 {
		text = string(runes[:300]) + "..."
	}
	return text
}
