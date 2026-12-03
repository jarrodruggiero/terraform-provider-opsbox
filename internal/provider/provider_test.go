package provider

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"golang.org/x/crypto/ssh"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

const testToken = "fixture-opsbox-provider-token-00000000000000000000"

type savedEnv struct {
	Value  string `json:"value"`
	Hidden bool   `json:"hidden"`
}

type testBox struct {
	*httptest.Server
	mu          sync.Mutex
	files       map[string][]byte
	env         map[string]savedEnv
	key         client.SSHKey
	generations byte
	maxFileSize int64
}

func startTestBox(t *testing.T) *testBox {
	t.Helper()
	box := &testBox{files: make(map[string][]byte), env: make(map[string]savedEnv), maxFileSize: 2 << 20}
	box.Server = httptest.NewServer(http.HandlerFunc(box.handle))
	t.Cleanup(box.Close)
	return box
}

func revision(value []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(value))
}

func respond(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

func missing(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (b *testBox) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		missing(w, "Not found.")
		return
	}
	kind, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	b.mu.Lock()
	defer b.mu.Unlock()

	switch kind {
	case "limits":
		if b.maxFileSize == 0 {
			missing(w, "Not found.")
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		respond(w, map[string]int64{"max_file_size_bytes": b.maxFileSize})
	case "files":
		b.handleFile(w, r, name)
	case "environment":
		b.handleEnvironment(w, r, name)
	case "ssh-key":
		b.handleKey(w, r)
	default:
		missing(w, "Not found.")
	}
}

func (b *testBox) handleFile(w http.ResponseWriter, r *http.Request, name string) {
	if err := client.ValidatePath(name); err != nil {
		http.Error(w, "unsupported file", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if b.maxFileSize > 0 && r.ContentLength > b.maxFileSize {
			http.Error(w, "file exceeds upload limit", http.StatusRequestEntityTooLarge)
			return
		}
		value, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Content-Type") != "application/octet-stream" {
			http.Error(w, "invalid fixture upload", http.StatusBadRequest)
			return
		}
		b.files[name] = value
	case http.MethodDelete:
		delete(b.files, name)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	value, ok := b.files[name]
	if !ok {
		missing(w, "Managed file not found.")
		return
	}
	respond(w, client.File{Path: name, Size: int64(len(value)), Revision: revision(value)})
}

func (b *testBox) handleEnvironment(w http.ResponseWriter, r *http.Request, name string) {
	switch r.Method {
	case http.MethodPut:
		var value savedEnv
		if err := json.NewDecoder(r.Body).Decode(&value); err != nil || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "invalid fixture environment body", http.StatusBadRequest)
			return
		}
		value.Hidden = value.Hidden || b.env[name].Hidden || strings.Contains(name, "TOKEN")
		b.env[name] = value
	case http.MethodDelete:
		delete(b.env, name)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	value, ok := b.env[name]
	if !ok {
		missing(w, "Saved environment variable not found.")
		return
	}
	respond(w, client.Environment{Name: name, Hidden: value.Hidden, Revision: revision([]byte(value.Value))})
}

func (b *testBox) handleKey(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		b.key = client.SSHKey{}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPut:
		if b.key == (client.SSHKey{}) {
			b.generations++
			var seed [ed25519.SeedSize]byte
			seed[0] = b.generations
			key, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(seed[:]).Public())
			if err != nil {
				http.Error(w, "could not derive test key", http.StatusInternalServerError)
				return
			}
			b.key = client.SSHKey{
				PublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
				Fingerprint: ssh.FingerprintSHA256(key),
			}
		}
	}
	if b.key == (client.SSHKey{}) {
		missing(w, "SSH key not found.")
		return
	}
	respond(w, b.key)
}

func terraformCase(b *testBox, steps []resource.TestStep) resource.TestCase {
	return resource.TestCase{
		IsUnitTest: true,
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"opsbox": providerserver.NewProtocol6WithError(New("test")()),
		},
		CheckDestroy: func(_ *terraform.State) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.files) != 0 || len(b.env) != 0 || b.key != (client.SSHKey{}) {
				return fmt.Errorf("opsbox data still exists after destroy")
			}
			return nil
		},
		Steps: steps,
	}
}

func providerBlock(b *testBox) string {
	return fmt.Sprintf(`
provider "opsbox" {
  endpoint            = %q
  api_token           = %q
  allow_insecure_http = true
}
`, b.URL, testToken)
}

func TestFileLifecycle(t *testing.T) {
	const address = "opsbox_file.talos"
	const filename = ".talos/config"
	box := startTestBox(t)
	config := func(contents string, version int) string {
		return providerBlock(box) + fmt.Sprintf(`
resource "opsbox_file" "talos" {
  path = %q
  %s
  content_version = %d
}
`, filename, contents, version)
	}
	state := func(value []byte, version int) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(address, "path", filename),
			resource.TestCheckResourceAttr(address, "content_version", fmt.Sprint(version)),
			resource.TestCheckResourceAttr(address, "size", fmt.Sprint(len(value))),
			resource.TestCheckResourceAttr(address, "revision", revision(value)),
			resource.TestCheckResourceAttr(address, "drifted", "false"),
			resource.TestCheckNoResourceAttr(address, "content_wo"),
			resource.TestCheckNoResourceAttr(address, "content_base64_wo"),
			func(_ *terraform.State) error {
				box.mu.Lock()
				defer box.mu.Unlock()
				if string(box.files[filename]) != string(value) {
					return fmt.Errorf("file does not match the configured bytes")
				}
				return nil
			},
		)
	}
	binary := []byte{0x00, 0xfe, 0xff}
	binaryConfig := config(`content_base64_wo = "AP7/"`, 2)
	resource.Test(t, terraformCase(box, []resource.TestStep{
		{
			Config: config(`content_wo = "first fixture value"`, 1),
			Check:  state([]byte("first fixture value"), 1),
		},
		{
			Config: config(`content_wo = "different value, same version"`, 1),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
			Check: state([]byte("first fixture value"), 1),
		},
		{
			Config: binaryConfig,
			Check:  state(binary, 2),
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.files[filename] = []byte("changed out of band")
			},
			Config: binaryConfig,
			Check:  state(binary, 2),
		},
		{
			ResourceName:                         address,
			ImportState:                          true,
			ImportStateId:                        filename,
			ImportStateVerify:                    true,
			ImportStateVerifyIdentifierAttribute: "path",
			ImportStateVerifyIgnore:              []string{"content_version"},
		},
	}))
}

func TestFileUploadLimitUsesServerConfiguration(t *testing.T) {
	box := startTestBox(t)
	const size = (1 << 20) + 1
	box.mu.Lock()
	box.maxFileSize = size - 1
	box.mu.Unlock()
	input := filepath.Join(t.TempDir(), "binary")
	if err := os.WriteFile(input, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	config := providerBlock(box) + fmt.Sprintf(`
resource "opsbox_file" "large" {
  path              = ".config/local-llm/key"
  content_base64_wo = filebase64(%q)
  content_version   = 1
}
`, input)
	resource.Test(t, terraformCase(box, []resource.TestStep{
		{
			Config:      config,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile("File exceeds the opsbox upload limit"),
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				if len(box.files) != 0 {
					t.Error("planning uploaded a file")
				}
				box.maxFileSize = size
			},
			Config: config,
			Check:  resource.TestCheckResourceAttr("opsbox_file.large", "size", fmt.Sprint(size)),
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.maxFileSize = 1
			},
			Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
			},
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.maxFileSize = 0
			},
			Config:      strings.Replace(config, "content_version   = 1", "content_version   = 2", 1),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile("Could not read opsbox upload limit"),
		},
	}))
}

func TestEnvironmentLifecycle(t *testing.T) {
	const address = "opsbox_environment.fixture"
	const name = "TEST_VALUE"
	box := startTestBox(t)
	t.Setenv("OPSBOX_ENDPOINT", box.URL)
	t.Setenv("OPSBOX_API_TOKEN", testToken)
	t.Setenv("OPSBOX_ALLOW_INSECURE_HTTP", "true")
	config := func(value string, version int) string {
		return fmt.Sprintf(`
resource "opsbox_environment" "fixture" {
  name          = %q
  value_wo      = %q
  value_version = %d
  hidden        = true
}
`, name, value, version)
	}
	state := func(value string, version int) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(address, "name", name),
			resource.TestCheckResourceAttr(address, "value_version", fmt.Sprint(version)),
			resource.TestCheckResourceAttr(address, "hidden", "true"),
			resource.TestCheckResourceAttr(address, "effective_hidden", "true"),
			resource.TestCheckResourceAttr(address, "revision", revision([]byte(value))),
			resource.TestCheckResourceAttr(address, "drifted", "false"),
			resource.TestCheckNoResourceAttr(address, "value_wo"),
			func(_ *terraform.State) error {
				box.mu.Lock()
				defer box.mu.Unlock()
				if box.env[name] != (savedEnv{Value: value, Hidden: true}) {
					return fmt.Errorf("environment does not match the configured value and visibility")
				}
				return nil
			},
		)
	}
	resource.Test(t, terraformCase(box, []resource.TestStep{
		{Config: config("fixture-one", 1), Check: state("fixture-one", 1)},
		{Config: config("fixture-two", 2), Check: state("fixture-two", 2)},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.env[name] = savedEnv{Value: "changed out of band", Hidden: true}
			},
			Config: config("fixture-two", 2),
			Check:  state("fixture-two", 2),
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.env[name] = savedEnv{Value: "fixture-two", Hidden: false}
			},
			Config: config("fixture-two", 2),
			Check:  state("fixture-two", 2),
		},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				delete(box.env, name)
			},
			Config: config("fixture-two", 2),
			Check:  state("fixture-two", 2),
		},
		{
			ResourceName:                         address,
			ImportState:                          true,
			ImportStateId:                        name,
			ImportStateVerify:                    true,
			ImportStateVerifyIdentifierAttribute: "name",
			ImportStateVerifyIgnore:              []string{"value_version", "hidden"},
		},
	}))
}

func TestSSHKeyLifecycle(t *testing.T) {
	const address = "opsbox_ssh_key.fixture"
	box := startTestBox(t)
	config := providerBlock(box) + `resource "opsbox_ssh_key" "fixture" {}`
	check := func(generations byte) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(address, "id", "ssh-key"),
			resource.TestCheckNoResourceAttr(address, "private_key"),
			func(state *terraform.State) error {
				item := state.RootModule().Resources[address]
				if item == nil || item.Primary == nil {
					return fmt.Errorf("SSH key missing from Terraform state")
				}
				box.mu.Lock()
				defer box.mu.Unlock()
				if box.generations != generations || box.key == (client.SSHKey{}) ||
					item.Primary.Attributes["public_key"] != box.key.PublicKey ||
					item.Primary.Attributes["fingerprint"] != box.key.Fingerprint {
					return fmt.Errorf("Terraform state does not match the active public key")
				}
				return nil
			},
		)
	}
	resource.Test(t, terraformCase(box, []resource.TestStep{
		{Config: config, Check: check(1)},
		{Config: config, Check: check(1)},
		{ResourceName: address, ImportState: true, ImportStateId: "ssh-key", ImportStateVerify: true},
		{
			PreConfig: func() {
				box.mu.Lock()
				defer box.mu.Unlock()
				box.key = client.SSHKey{}
			},
			Config: config,
			Check:  check(2),
		},
	}))
}

func TestRejectUnsupportedConfigurationAtPlan(t *testing.T) {
	box := startTestBox(t)
	resource.Test(t, terraformCase(box, []resource.TestStep{
		{
			Config: providerBlock(box) + `
resource "opsbox_file" "unsupported" {
  path            = ".config/gh/hosts.yml"
  content_wo      = "fixture"
  content_version = 1
}`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile("Unsupported opsbox file path"),
		},
		{
			Config: providerBlock(box) + `
resource "opsbox_environment" "restricted" {
  name          = "EDITOR"
  value_wo      = "vi"
  value_version = 1
}`,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile("Invalid opsbox environment override"),
		},
	}))
}
