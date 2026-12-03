package tfcupload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	prefix   = "terraform-provider-opsbox_1.2.3"
	provider = "/api/v2/organizations/org/registry-providers/private/org/opsbox"
	// secret is in every upload link, so that a test can see one leak.
	secret = "link-secret"
)

var (
	darwin = prefix + "_darwin_arm64.zip"
	linux  = prefix + "_linux_amd64.zip"
	// checks are the two reads that come before any change.
	checks = []string{"GET " + provider, "GET " + provider + "/versions/1.2.3"}
)

// release writes what GoReleaser leaves in its dist directory for version
// 1.2.3: two zips, the registry manifest, the checksums of all three, and
// the checksums' signature. It returns the directory and every file in it.
func release(t *testing.T) (string, map[string][]byte) {
	t.Helper()
	files := map[string][]byte{
		linux:                     []byte("the linux zip"),
		darwin:                    []byte("the darwin zip"),
		prefix + "_manifest.json": []byte(`{"version": 1}`),
	}
	// In reverse, so that the platforms must be sorted to come in order.
	var sums strings.Builder
	for _, name := range slices.Backward(slices.Sorted(maps.Keys(files))) {
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(files[name]), name)
	}
	files[prefix+"_SHA256SUMS"] = []byte(sums.String())
	files[prefix+"_SHA256SUMS.sig"] = []byte("the signature")
	dir := t.TempDir()
	for name, data := range files {
		write(t, filepath.Join(dir, name), string(data))
	}
	return dir, files
}

// entry is one request the fake had.
type entry struct {
	host, method, path, auth, contentType string
}

func (e entry) String() string { return e.method + " " + e.path }

// created is the document of one POST to the API.
type created struct {
	kind       string
	attributes map[string]any
}

// registry fakes the registry API and, on another port, its upload service.
// Both keep one log, in order.
type registry struct {
	api, uploads *httptest.Server

	mu       sync.Mutex
	log      []entry
	created  []created
	uploaded map[string][]byte
	// versions are the versions the registry has.
	versions map[string]bool

	// answer, when it returns true, has answered an API request itself.
	answer func(w http.ResponseWriter, req *http.Request) bool
	// failUpload is the upload of a file, by its name, that answers
	// failStatus.
	failUpload string
	failStatus int
}

// newRegistry starts the fake, with configure run first: the servers read
// what it sets.
func newRegistry(t *testing.T, configure ...func(*registry)) *registry {
	r := &registry{uploaded: map[string][]byte{}, versions: map[string]bool{}}
	r.uploads = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.log = append(r.log, entry{"uploads", req.Method, req.URL.Path, req.Header.Get("Authorization"), ""})
		name := strings.TrimPrefix(req.URL.Path, "/"+secret+"/")
		switch {
		case name == r.failUpload:
			if r.failStatus/100 == 3 {
				w.Header().Set("Location", "/elsewhere")
			}
			w.WriteHeader(r.failStatus)
		case req.Method == http.MethodPut:
			r.uploaded[name] = body
		}
		// Anything else, a GET included, answers 200: an upload redirected
		// and followed as a GET would seem to succeed.
	}))
	r.api = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.log = append(r.log, entry{"api", req.Method, req.URL.Path, req.Header.Get("Authorization"), req.Header.Get("Content-Type")})
		r.mu.Unlock()
		if r.answer != nil && r.answer(w, req) {
			return
		}
		var doc struct {
			Data struct {
				Type       string         `json:"type"`
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &doc)
		r.mu.Lock()
		defer r.mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == provider:
			reply(w, http.StatusOK, nil, nil)
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, provider+"/versions/"):
			if !r.versions[strings.TrimPrefix(req.URL.Path, provider+"/versions/")] {
				http.NotFound(w, req)
				return
			}
			reply(w, http.StatusOK, nil, nil)
		case req.Method == http.MethodPost && req.URL.Path == provider+"/versions":
			r.created = append(r.created, created{doc.Data.Type, doc.Data.Attributes})
			r.versions[fmt.Sprint(doc.Data.Attributes["version"])] = true
			reply(w, http.StatusCreated, map[string]any{"shasums-uploaded": false, "shasums-sig-uploaded": false},
				map[string]any{"shasums-upload": r.link("sums"), "shasums-sig-upload": r.link("sig")})
		case req.Method == http.MethodPost && req.URL.Path == provider+"/versions/1.2.3/platforms":
			r.created = append(r.created, created{doc.Data.Type, doc.Data.Attributes})
			reply(w, http.StatusCreated, map[string]any{"provider-binary-uploaded": false},
				map[string]any{"provider-binary-upload": r.link(fmt.Sprint(doc.Data.Attributes["filename"]))})
		default:
			http.NotFound(w, req)
		}
	}))
	for _, c := range configure {
		c(r)
	}
	r.uploads.Start()
	r.api.Start()
	t.Cleanup(r.uploads.Close)
	t.Cleanup(r.api.Close)
	return r
}

// link is a file's upload link.
func (r *registry) link(name string) string { return r.uploads.URL + "/" + secret + "/" + name }

// reply answers with a JSON:API document.
func reply(w http.ResponseWriter, status int, attributes, links map[string]any) {
	w.Header().Set("Content-Type", "application/vnd.api+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"attributes": attributes, "links": links}})
}

// answering makes the fake answer method and path itself.
func answering(method, path string, answer func(r *registry, w http.ResponseWriter)) func(*registry) {
	return func(r *registry) {
		r.answer = func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != method || req.URL.Path != path {
				return false
			}
			answer(r, w)
			return true
		}
	}
}

func (r *registry) config(dist string) Config {
	return Config{API: r.api.URL + "/api/v2", Organization: "org", Namespace: "org", Name: "opsbox", Version: "1.2.3",
		KeyID: "0123456789ABCDEF", Dist: dist, Token: "the-token"}
}

// requests is the log of the host given, or of both for "".
func (r *registry) requests(host string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.log {
		if host == "" || e.host == host {
			out = append(out, e.String())
		}
	}
	return out
}

func TestUploadPublishesTheRelease(t *testing.T) {
	r := newRegistry(t)
	dist, files := release(t)
	if err := Upload(context.Background(), r.config(dist)); err != nil {
		t.Fatal(err)
	}

	want := append(slices.Clone(checks),
		"POST "+provider+"/versions",
		"PUT /"+secret+"/sums",
		"PUT /"+secret+"/sig",
		"POST "+provider+"/versions/1.2.3/platforms",
		"PUT /"+secret+"/"+darwin,
		"POST "+provider+"/versions/1.2.3/platforms",
		"PUT /"+secret+"/"+linux,
	)
	if got := r.requests(""); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.log {
		switch {
		case e.host == "api" && e.auth != "Bearer the-token":
			t.Errorf("%s was sent with Authorization %q", e, e.auth)
		case e.host == "api" && e.method == http.MethodPost && e.contentType != "application/vnd.api+json":
			t.Errorf("%s was sent with Content-Type %q", e, e.contentType)
		case e.host == "uploads" && e.auth != "":
			t.Errorf("%s was sent with Authorization %q", e, e.auth)
		}
	}
	version := r.created[0]
	if version.kind != "registry-provider-versions" || version.attributes["version"] != "1.2.3" ||
		version.attributes["key-id"] != "0123456789ABCDEF" || fmt.Sprint(version.attributes["protocols"]) != "[6.0]" {
		t.Errorf("the version was created as %+v", version)
	}
	for i, p := range []struct{ os, arch, filename string }{{"darwin", "arm64", darwin}, {"linux", "amd64", linux}} {
		c := r.created[i+1]
		if c.kind != "registry-provider-platforms" || c.attributes["os"] != p.os || c.attributes["arch"] != p.arch ||
			c.attributes["filename"] != p.filename || c.attributes["shasum"] != fmt.Sprintf("%x", sha256.Sum256(files[p.filename])) {
			t.Errorf("platform %d was created as %+v", i, c)
		}
	}
	for name, want := range map[string][]byte{"sums": files[prefix+"_SHA256SUMS"], "sig": files[prefix+"_SHA256SUMS.sig"], darwin: files[darwin], linux: files[linux]} {
		if got := r.uploaded[name]; string(got) != string(want) {
			t.Errorf("%s was uploaded as %q, want %q", name, got, want)
		}
	}
}

func TestCheckChangesNothing(t *testing.T) {
	r := newRegistry(t)
	if err := Check(context.Background(), r.config("")); err != nil {
		t.Fatal(err)
	}
	if got := r.requests(""); !slices.Equal(got, checks) {
		t.Errorf("requests %v, want %v", got, checks)
	}
}

func TestCheckRefuses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*registry)
		want      string
		requests  int
	}{
		{"a provider the token cannot read", answering(http.MethodGet, provider, func(_ *registry, w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
		}), "the token cannot read the provider org/opsbox", 1},
		{"a version the registry has", func(r *registry) { r.versions["1.2.3"] = true }, "is in the registry already", 2},
		{"a version that cannot be looked for", answering(http.MethodGet, provider+"/versions/1.2.3", func(_ *registry, w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
		}), "looking for version 1.2.3, the registry answered 500", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t, tc.configure)
			if err := Check(context.Background(), r.config("")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := r.requests(""); !slices.Equal(got, checks[:tc.requests]) {
				t.Errorf("requests %v, want %v", got, checks[:tc.requests])
			}
		})
	}
}

// A version the registry has is refused before anything is sent to it.
func TestUploadNeverReplacesAVersion(t *testing.T) {
	r := newRegistry(t, func(r *registry) { r.versions["1.2.3"] = true })
	dist, _ := release(t)
	if err := Upload(context.Background(), r.config(dist)); err == nil || !strings.Contains(err.Error(), "is in the registry already") {
		t.Fatalf("err = %v", err)
	}
	if got := r.requests(""); !slices.Equal(got, checks) {
		t.Errorf("requests %v, want only %v", got, checks)
	}
}

// An answer that says its files are there already is one that was there
// before: nothing is uploaded over it.
func TestUploadRefusesADocumentThatHasItsFiles(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*registry)
		uploads   []string
	}{
		{"a version", answering(http.MethodPost, provider+"/versions", func(r *registry, w http.ResponseWriter) {
			reply(w, http.StatusCreated, map[string]any{"shasums-uploaded": true},
				map[string]any{"shasums-upload": r.link("sums"), "shasums-sig-upload": r.link("sig")})
		}), nil},
		{"a platform", answering(http.MethodPost, provider+"/versions/1.2.3/platforms", func(r *registry, w http.ResponseWriter) {
			reply(w, http.StatusCreated, map[string]any{"provider-binary-uploaded": true},
				map[string]any{"provider-binary-upload": r.link(darwin)})
		}), []string{"PUT /" + secret + "/sums", "PUT /" + secret + "/sig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t, tc.configure)
			dist, _ := release(t)
			if err := Upload(context.Background(), r.config(dist)); err == nil || !strings.Contains(err.Error(), "has its files already") {
				t.Fatalf("err = %v", err)
			}
			if got := r.requests("uploads"); !slices.Equal(got, tc.uploads) {
				t.Errorf("uploads %v, want %v", got, tc.uploads)
			}
		})
	}
}

// The token goes to the API alone, and an upload is a PUT or nothing: no
// redirect is followed.
func TestUploadFollowsNoRedirect(t *testing.T) {
	redirect := func(r *registry, w http.ResponseWriter) {
		w.Header().Set("Location", r.uploads.URL+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	for _, tc := range []struct {
		name      string
		configure func(*registry)
		want      string
		uploads   []string
	}{
		{"from creating the version", answering(http.MethodPost, provider+"/versions", redirect), "307", nil},
		{"from creating a platform", answering(http.MethodPost, provider+"/versions/1.2.3/platforms", redirect), "307",
			[]string{"PUT /" + secret + "/sums", "PUT /" + secret + "/sig"}},
		{"from an upload", func(r *registry) { r.failUpload, r.failStatus = "sums", http.StatusFound }, "302",
			[]string{"PUT /" + secret + "/sums"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t, tc.configure)
			dist, _ := release(t)
			if err := Upload(context.Background(), r.config(dist)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := r.requests("uploads"); !slices.Equal(got, tc.uploads) {
				t.Errorf("the upload host had %v, want %v", got, tc.uploads)
			}
		})
	}
}

func TestUploadStopsAtAFailedUpload(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		status     int
		want       string
		platforms  int
	}{
		{"the signature", "sig", http.StatusInternalServerError, "uploading the checksums' signature", 0},
		{"a zip whose link has expired", darwin, http.StatusForbidden, "uploading " + darwin, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t, func(r *registry) { r.failUpload, r.failStatus = tc.file, tc.status })
			dist, _ := release(t)
			if err := Upload(context.Background(), r.config(dist)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			// Nothing after the failure: no further platform.
			if got := strings.Count(strings.Join(r.requests("api"), "\n"), "/platforms"); got != tc.platforms {
				t.Errorf("%d platforms were created, want %d", got, tc.platforms)
			}
		})
	}
}

func TestUploadNeedsTheLinks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*registry)
		want      string
		uploads   []string
	}{
		{"a version without its signature's", answering(http.MethodPost, provider+"/versions", func(r *registry, w http.ResponseWriter) {
			reply(w, http.StatusCreated, nil, map[string]any{"shasums-upload": r.link("sums")})
		}), "no shasums-sig-upload link", nil},
		{"a platform without its zip's", answering(http.MethodPost, provider+"/versions/1.2.3/platforms", func(_ *registry, w http.ResponseWriter) {
			reply(w, http.StatusCreated, nil, map[string]any{})
		}), "no provider-binary-upload link", []string{"PUT /" + secret + "/sums", "PUT /" + secret + "/sig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t, tc.configure)
			dist, _ := release(t)
			if err := Upload(context.Background(), r.config(dist)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := r.requests("uploads"); !slices.Equal(got, tc.uploads) {
				t.Errorf("uploads %v, want %v", got, tc.uploads)
			}
		})
	}
}

// An upload link is a credential: an error never holds one.
func TestUploadKeepsTheLinksOutOfErrors(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := closed.URL + "/" + secret + "/sums"
	closed.Close()
	for _, link := range []string{gone, ":" + secret} {
		t.Run(link, func(t *testing.T) {
			r := newRegistry(t, answering(http.MethodPost, provider+"/versions", func(_ *registry, w http.ResponseWriter) {
				reply(w, http.StatusCreated, nil, map[string]any{"shasums-upload": link, "shasums-sig-upload": link})
			}))
			dist, _ := release(t)
			err := Upload(context.Background(), r.config(dist))
			if err == nil || !strings.Contains(err.Error(), "uploading the checksums") || strings.Contains(err.Error(), secret) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// Everything is checked before anything is sent.
func TestUploadChecksTheReleaseFirst(t *testing.T) {
	sums := func(t *testing.T, dist, text string) { write(t, filepath.Join(dist, prefix+"_SHA256SUMS"), text) }
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, cfg *Config, dist string)
		want   string
	}{
		{"a zip that does not match its checksum", func(t *testing.T, _ *Config, dist string) {
			write(t, filepath.Join(dist, linux), "changed")
		}, "does not match its checksum"},
		{"a missing zip", func(t *testing.T, _ *Config, dist string) { remove(t, filepath.Join(dist, darwin)) }, "no such file"},
		{"no signature", func(t *testing.T, _ *Config, dist string) { remove(t, filepath.Join(dist, prefix+"_SHA256SUMS.sig")) }, "no such file"},
		{"no zips", func(t *testing.T, _ *Config, dist string) { sums(t, dist, "0000  "+prefix+"_manifest.json\n") }, "lists no zip"},
		{"a line that is not a checksum", func(t *testing.T, _ *Config, dist string) { sums(t, dist, "not a checksum line\n") },
			"not a checksum and a file name"},
		{"a zip of no platform", func(t *testing.T, _ *Config, dist string) { sums(t, dist, "0000  "+prefix+"_linux.zip\n") },
			"is not named for one of the platforms"},
		{"a zip of an arm variant", func(t *testing.T, _ *Config, dist string) { sums(t, dist, "0000  "+prefix+"_linux_arm_6.zip\n") },
			"is not named for one of the platforms"},
		{"a zip of a platform not built", func(t *testing.T, _ *Config, dist string) { sums(t, dist, "0000  "+prefix+"_linux_armv6.zip\n") },
			"is not named for one of the platforms"},
		{"a zip listed twice", func(t *testing.T, _ *Config, dist string) {
			data, err := os.ReadFile(filepath.Join(dist, prefix+"_SHA256SUMS"))
			if err != nil {
				t.Fatal(err)
			}
			sums(t, dist, string(data)+fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("the darwin zip")), darwin))
		}, "lists " + darwin + " twice"},
		{"a version with its v", func(_ *testing.T, cfg *Config, _ string) { cfg.Version = "v1.2.3" }, "is not a version"},
		{"a short key id", func(_ *testing.T, cfg *Config, _ string) { cfg.KeyID = "0123456789ABCDE" }, "is not a GPG key id"},
		{"no organization", func(_ *testing.T, cfg *Config, _ string) { cfg.Organization = "" }, "the organization, the namespace"},
		{"no token", func(_ *testing.T, cfg *Config, _ string) { cfg.Token = "" }, "no API token"},
		{"an API in clear", func(_ *testing.T, cfg *Config, _ string) { cfg.API = "http://registry.example.com/api/v2" }, "must be an https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t)
			dist, _ := release(t)
			cfg := r.config(dist)
			tc.change(t, &cfg, dist)
			if err := Upload(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := r.requests(""); len(got) != 0 {
				t.Errorf("requests %v, want none", got)
			}
		})
	}
}

// The versions are created with the protocols the release's manifest lists.
func TestProtocolsAreTheManifests(t *testing.T) {
	data, err := os.ReadFile("../../terraform-registry-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Metadata struct {
			ProtocolVersions []string `json:"protocol_versions"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(manifest.Metadata.ProtocolVersions, protocols) {
		t.Errorf("the manifest lists %v, the uploader sends %v", manifest.Metadata.ProtocolVersions, protocols)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}
