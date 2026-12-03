package client

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// These are the credential paths exposed by the manager's provisioning API.
var credentialPaths = []string{
	".kube/config", ".talos/config", ".terraform.d/credentials.tfrc.json", ".config/local-llm/key",
}

func ValidatePath(path string) error {
	if !slices.Contains(credentialPaths, path) {
		return errors.New("opsbox provisions only " + strings.Join(credentialPaths, ", ") + ". Manage other files through the signed-in manager.")
	}
	return nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func validateEnvironmentIdentifier(name string) error {
	if !envName.MatchString(name) {
		return errors.New("use 1 to 128 letters, digits or underscores, starting with a letter or underscore")
	}
	return nil
}

// reservedNames mirrors opsbox.manager.keys.ENV_REFUSED: the names the manager
// reserves, each with the manager's own reason. The match is case-sensitive, as
// it is on the manager.
var reservedNames = map[string]string{
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "It turns Remote Control off.",
	"DISABLE_GROWTHBOOK":                       "It turns Remote Control off.",
	"ANTHROPIC_API_KEY":                        "Remote Control needs a claude.ai sign-in, not an API key.",
	"ANTHROPIC_AUTH_TOKEN":                     "Remote Control needs a claude.ai sign-in, not a token.",
	"CLAUDE_CODE_OAUTH_TOKEN":                  "Remote Control needs a claude.ai sign-in, not a setup token.",
	"CLAUDE_CONFIG_DIR":                        "It moves Claude Code away from the box's sign-in.",
	"CODEX_HOME":                               "It moves Codex away from the box's sign-in.",
	"CODEX_ACCESS_TOKEN":                       "Codex Remote Control uses a ChatGPT sign-in.",
	"HOME":                                     "Everything on the box, its sign-in included, lives under it.",
}

// restrictedReason is the manager's reason for refusing every other restricted name.
const restrictedReason = "Set it in the container's environment or config.yaml if the box needs it."

// Mirror opsbox.manager.keys.env_refusal for writes. The manager still permits
// reading and deleting a saved override after its name becomes restricted.
func ValidateEnvironmentName(name string) error {
	if err := validateEnvironmentIdentifier(name); err != nil {
		return err
	}
	if reason, ok := reservedNames[name]; ok {
		return fmt.Errorf("opsbox reserves %s. %s", name, reason)
	}
	upper := strings.ToUpper(name)
	switch upper {
	case "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL":
		return nil
	case "PATH", "BASH_ENV", "ENV", "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS", "PROMPT_COMMAND",
		"PYTHONPATH", "PYTHONHOME", "DOCKER_CONFIG", "KUBECONFIG", "KUBECTL_EXTERNAL_DIFF",
		"BASHOPTS", "SHELLOPTS", "EDITOR", "VISUAL", "PAGER", "LESSOPEN",
		"TF_CLI_CONFIG_FILE", "TF_REATTACH_PROVIDERS", "TF_PLUGIN_CACHE_DIR", "TF_DATA_DIR",
		"SHELL", "CLAUDE_CODE_SHELL", "CLAUDE_CODE_SHELL_PREFIX", "CLAUDE_ENV_FILE", "CLAUDE_CODE_PROCESS_WRAPPER",
		"KUBE_EDITOR", "GH_EDITOR", "GH_PAGER", "GH_BROWSER", "BROWSER", "MANPAGER", "LESSCLOSE",
		"SSH_ASKPASS", "SUDO_ASKPASS", "PERL5OPT", "PERL5LIB", "PERLLIB", "PERL5DB", "RUBYOPT", "RUBYLIB",
		"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS", "PS0", "PS1", "PS2", "PS3", "PS4", "INPUTRC",
		"LESSKEYIN", "MAKEFLAGS", "GNUMAKEFLAGS", "MFLAGS", "MAKEFILES", "TERRAFORM_CONFIG", "PSQLRC",
		"PYTHONSTARTUP", "NODE_REPL_EXTERNAL_MODULE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
		"OPENAI_BASE_URL", "OPENAI_API_BASE", "NODE_TLS_REJECT_UNAUTHORIZED", "CURL_CA_BUNDLE",
		"REQUESTS_CA_BUNDLE", "CLAUDE_CODE_ENABLE_TELEMETRY":
		return restrictedOverride
	}
	for _, prefix := range []string{"LD_", "DYLD_", "SSL_CERT_", "ANTHROPIC_", "GIT_", "OPSBOX_", "TF_CLI_ARGS", "NPM_CONFIG_", "CODEX_", "OTEL_"} {
		if strings.HasPrefix(upper, prefix) {
			return restrictedOverride
		}
	}
	if strings.HasSuffix(upper, "_PROXY") {
		return restrictedOverride
	}
	return nil
}

var restrictedOverride = errors.New("opsbox restricts this override. " + restrictedReason)

// trimValue trims a value as the manager does with Python's str.strip(), whose
// whitespace is Go's plus the separators U+001C to U+001F.
func trimValue(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
	})
}

// ValidateEnvironmentValue mirrors the manager's value rules (opsbox.manager.keys.set_env).
// After trimming, a value must be nonempty and at most 4096 characters, with no line
// break or control character other than tab. The error never includes the value.
func ValidateEnvironmentValue(value string) error {
	value = trimValue(value)
	if !utf8.ValidString(value) || value == "" || utf8.RuneCountInString(value) > 4096 ||
		strings.ContainsFunc(value, func(r rune) bool {
			return (r < 32 && r != '\t') || r == 127 || r == 0x85 || r == 0x2028 || r == 0x2029
		}) {
		return errors.New("an environment value must be nonempty and at most 4096 characters after trimming, with no line break or control character other than tab")
	}
	return nil
}
