"""Exercise the Terraform binary and provider against the Opsbox checkout in PYTHONPATH."""
import json
import os
from pathlib import Path
import re
import secrets
import subprocess

import pytest
from opsbox.manager import api, keys
import opsbox.manager.files as manager_files
from opsbox.manager.files import CREDENTIAL_PATHS
from webtest import serve_box


ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture
def manager(tmp_path, monkeypatch):
    for name in list(os.environ):
        if name.startswith("OPSBOX_"):
            monkeypatch.delenv(name)
    token_file = tmp_path / "token"
    token = secrets.token_urlsafe(32)
    token_file.write_text(token)
    token_file.chmod(0o600)
    monkeypatch.setenv("OPSBOX_API_TOKEN_FILE", str(token_file))
    for box in serve_box(tmp_path, monkeypatch, mode=None):
        yield box, token


@pytest.fixture(scope="module")
def provider_dir(tmp_path_factory):
    directory = tmp_path_factory.mktemp("plugins")
    subprocess.run(
        ["go", "build", "-o", str(directory / "terraform-provider-opsbox"), "."],
        cwd=ROOT, check=True,
    )
    return directory


@pytest.fixture
def terraform_env(provider_dir, tmp_path):
    cli = tmp_path / "terraform.rc"
    cli.write_text(
        'provider_installation {\n  dev_overrides {\n'
        f'    "registry.terraform.io/jarrodruggiero/opsbox" = {json.dumps(str(provider_dir))}\n'
        '  }\n  direct {}\n}\n'
    )
    return {"PATH": os.environ["PATH"], "CHECKPOINT_DISABLE": "1", "TF_CLI_CONFIG_FILE": str(cli)}


def test_environment_policy(terraform_env, tmp_path):
    # Check the plan-time rules against the manager's current policy, including
    # the names that are allowed under otherwise restricted prefixes.
    names = set(keys.ENV_REFUSED) | keys.ENV_EXECUTION_NAMES | keys.ENV_ALLOWED
    names.update(prefix + "EXAMPLE" for prefix in keys.ENV_EXECUTION_PREFIXES)
    names.update({"HTTPS_PROXY", "TZ", "GH_TOKEN", "TF_VAR_region"})
    names.update(name.lower() for name in list(names))
    resources = {name: {"name": name, "value_wo": "test", "value_version": 1} for name in names}
    (tmp_path / "policy.tf.json").write_text(json.dumps({
        "terraform": {"required_providers": {"opsbox": {"source": "registry.terraform.io/jarrodruggiero/opsbox"}}},
        "resource": {"opsbox_environment": resources},
    }))
    result = subprocess.run(["terraform", "validate", "-json"], cwd=tmp_path, env=terraform_env,
                            capture_output=True, text=True, timeout=60)
    assert result.returncode == 1, result.stderr
    errors = [d for d in json.loads(result.stdout)["diagnostics"] if d["severity"] == "error"]
    assert all(d["summary"] == "Invalid opsbox environment override" for d in errors), errors
    assert {d["address"] for d in errors} == {f"opsbox_environment.{n}" for n in names if keys.env_refusal(n)}


def test_mirrored_rules_match_the_manager():
    # The provider copies these rules from the manager, so a change on either
    # side must fail here rather than at someone's apply.
    validation = (ROOT / "internal/client/validation.go").read_text()
    block = re.search(r"var credentialPaths = \[\]string\{(.*?)\}", validation, re.S).group(1)
    assert set(re.findall(r'"([^"]+)"', block)) == set(CREDENTIAL_PATHS)
    client = (ROOT / "internal/client/client.go").read_text()
    token = re.search(r"bearerToken = regexp\.MustCompile\(`\^(.*)\$`\)", client).group(1)
    assert token.encode() == api.BEARER.pattern


def test_copied_manager_messages_match():
    # The provider recognises these manager messages, and gives the manager's
    # reasons, by their exact text, so rewording one in opsbox must fail here.
    validation = (ROOT / "internal/client/validation.go").read_text()
    assert dict(re.findall(r'^\t"([A-Z_]+)":\s+"([^"]+)",$', validation, re.M)) == keys.ENV_REFUSED
    restricted = re.search(r'const restrictedReason = "([^"]+)"', validation).group(1)
    assert restricted == keys.env_refusal("EDITOR")
    client = (ROOT / "internal/client/client.go").read_text()
    block = re.search(r"messages := \[\]string\{(.*?)\n\t\}", client, re.S).group(1)
    messages = re.findall(r'"([^"\\]*)"', block)
    assert len(messages) >= 13
    messages += [
        "The box is handling other uploads. Try again.",
        "Provision static credentials without executable helpers.",
        "Managed file not found.",
        "Saved environment variable not found.",
        "SSH key not found.",
    ]
    server = "".join(Path(module.__file__).read_text() for module in (api, keys, manager_files))
    for message in messages:
        assert f'"{message}"' in client, message
        assert f'"{message}"' in server, message


def test_environment_value_policy(terraform_env, tmp_path):
    # Plan-time value checks must refuse exactly what the manager's set_env refuses.
    values = [
        "x", "  padded  ", "a\tb", "", "   ", "a\nb", "a\rb", "a\x00b", "a\x7fb", "a\x85b",
        "a b", "a b", "\x1cvalue\x1f", "a\x1cb", " value　",
        "x" * 4096, "x" * 4097, " " + "x" * 4096 + " ", "é" * 4096,
    ]

    def refused(value):
        value = value.strip()
        return not value or bool(keys.UNSAFE_IN_VALUE.search(value)) or len(value) > keys.MAX_ENV_VALUE

    resources = {f"v{i}": {"name": "TZ", "value_wo": value, "value_version": 1} for i, value in enumerate(values)}
    (tmp_path / "values.tf.json").write_text(json.dumps({
        "terraform": {"required_providers": {"opsbox": {"source": "registry.terraform.io/jarrodruggiero/opsbox"}}},
        "resource": {"opsbox_environment": resources},
    }))
    result = subprocess.run(["terraform", "validate", "-json"], cwd=tmp_path, env=terraform_env,
                            capture_output=True, text=True, timeout=60)
    errors = [d for d in json.loads(result.stdout)["diagnostics"] if d["severity"] == "error"]
    assert all(d["summary"] == "Invalid opsbox environment value" for d in errors), errors
    assert {d["address"] for d in errors} == {f"opsbox_environment.v{i}" for i, v in enumerate(values) if refused(v)}


def test_provisioning_lifecycle(terraform_env, manager, tmp_path):
    box, token = manager
    work = tmp_path / "terraform"
    work.mkdir()
    example = work / "main.tf"
    source = (ROOT / "examples/provider/provider.tf").read_text()
    example.write_text(source.replace("https://opsbox.example.com", f"http://127.0.0.1:{box.port}"))
    kubeconfig = "apiVersion: v1\nkind: Config\n"
    env = {
        **terraform_env, "OPSBOX_API_TOKEN": token, "OPSBOX_ALLOW_INSECURE_HTTP": "true",
        "TF_VAR_kubeconfig": kubeconfig,
    }

    def terraform(*args, expected_error=None):
        run = subprocess.run(
            ["terraform", *args, "-input=false", "-no-color"], cwd=work, env=env,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=60,
        )
        if expected_error:
            assert run.returncode == 1 and expected_error in run.stdout, run.stdout
        else:
            assert run.returncode == 0, run.stdout

    files = {
        ".talos/config": "test-talos-config",
        ".config/local-llm/key": "fixture-write-only-key",
        ".terraform.d/credentials.tfrc.json": '{"credentials":{"example.org":{"token":"fixture-token"}}}',
    }
    extras = work / "credentials.tf.json"
    resources = {
        "opsbox_file": {
            f"file_{i}": {"path": path, "content_wo": data, "content_version": 1}
            for i, (path, data) in enumerate(files.items())
        }
    }
    extras.write_text(json.dumps({"resource": resources}))
    terraform("apply", "-auto-approve")
    terraform("plan", "-detailed-exitcode")
    for path, data in {**files, ".kube/config": kubeconfig}.items():
        assert (box.home / path).read_text() == data
    saved = box.home / ".config/opsbox/env"
    assert "TZ=Australia/Melbourne" in saved.read_text().splitlines()
    # Write-only values stay out of state, in raw or JSON-escaped form.
    state = (work / "terraform.tfstate").read_text()
    for secret in [*files.values(), kubeconfig, "Australia/Melbourne", token]:
        assert secret not in state and json.dumps(secret)[1:-1] not in state
    assert (box.home / ".ssh/id_ed25519.pub").is_file()

    (box.home / ".kube/config").write_text("kind: Changed\n")
    terraform("apply", "-auto-approve")
    assert (box.home / ".kube/config").read_text() == kubeconfig

    # Exercise the real API's content checks with a planned update.
    env["TF_VAR_kubeconfig"] = "users: [{user: {auth-provider: {name: fixture}}}]"
    example.write_text(example.read_text().replace("content_version = 1", "content_version = 2"))
    terraform("apply", "-auto-approve", expected_error="static credentials")
    assert (box.home / ".kube/config").read_text() == kubeconfig
    env["TF_VAR_kubeconfig"] = kubeconfig
    tf_creds = next(f for f in resources["opsbox_file"].values() if f["path"].endswith(".json"))
    tf_creds.update(content_wo='{"credentials_helper":{}}', content_version=2)
    extras.write_text(json.dumps({"resource": resources}))
    terraform("apply", "-auto-approve", expected_error="Terraform credentials JSON")
    assert (box.home / tf_creds["path"]).read_text() == files[tf_creds["path"]]

    terraform("destroy", "-auto-approve")
    for path in [*files, ".kube/config", ".ssh/id_ed25519", ".ssh/id_ed25519.pub"]:
        assert not (box.home / path).exists()
    assert not any(line.startswith("TZ=") for line in saved.read_text().splitlines())
