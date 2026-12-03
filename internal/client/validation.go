package client

import (
	"errors"
	"regexp"
	"slices"
	"strings"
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

// Mirror opsbox.manager.keys.env_refusal for writes. The manager still permits
// reading and deleting a saved override after its name becomes restricted.
func ValidateEnvironmentName(name string) error {
	if err := validateEnvironmentIdentifier(name); err != nil {
		return err
	}
	switch name {
	case "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "DISABLE_GROWTHBOOK", "ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "CODEX_ACCESS_TOKEN", "HOME":
		return errors.New("opsbox reserves this environment variable for its home directory or sign-in")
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

var restrictedOverride = errors.New("opsbox restricts this override. Set it in the container environment or config.yaml.")
