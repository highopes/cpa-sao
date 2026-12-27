"""Read cpa.conf and render the CPA configuration. Python 3 standard library only.

  cpa_conf.py render <cpa.conf>     CPA configuration (YAML) on stdout. It contains keys:
                                    pipe it into a Secret, never print it.
  cpa_conf.py check <cpa.conf>      fail when a setting is missing or still a placeholder

cpa.conf holds KEY="value" lines. Values are literal; nothing is evaluated.
"""
from __future__ import annotations

import base64
import hashlib
import json
import re
import sys
import uuid
from pathlib import Path

REQUIRED = (
    "CPA_CLUSTER_UID", "CPA_NAMESPACE", "CPA_HOST", "CPA_INGRESS_CLASS", "CPA_INGRESS_SERVICE", "CPA_IMAGE_REF",
    "CPA_UPSTREAMS", "CPA_CLIENTS", "CPA_MANAGEMENT_KEY",
)
PORT = 8317
SHUTDOWN_SECONDS = 20
PLUGIN_SETTINGS = Path(__file__).resolve().parents[1] / "splunk-ao.yaml"


class ConfError(Exception):
    pass


def load(path: str) -> dict[str, str]:
    conf: dict[str, str] = {}
    for number, line in enumerate(Path(path).read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        match = re.fullmatch(r'([A-Z][A-Z0-9_]*)=(?:"([^"]*)"|(\S*))\s*', line)
        if not match:
            raise ConfError(f'line {number} is not KEY="value"')
        if match[1] in conf:
            raise ConfError(f"{match[1]} is set more than once")
        conf[match[1]] = match[2] if match[2] is not None else match[3]
    missing = [key for key in REQUIRED if conf.get(key, "") in ("", "ReplaceMe")]
    derived = [variable("CPA_UPSTREAM", name, suffix) for name in conf.get("CPA_UPSTREAMS", "").split()
               for suffix in ("BASE_URL", "API_KEY", "MODELS")]
    derived += [variable(prefix, name) for name in conf.get("CPA_CLIENTS", "").split()
                for prefix in ("CPA_CLIENT_KEY", "CPA_CLIENT_MODEL")]
    missing += [key for key in derived if conf.get(key, "") in ("", "ReplaceMe")]
    if missing:
        raise ConfError("empty or still a placeholder: " + ", ".join(missing))
    keys = list(client_keys(conf).values())
    if len(set(keys)) != len(keys):
        raise ConfError("two clients share one key; every application needs its own")
    known = all_models(conf)
    if len(set(known)) != len(known):
        raise ConfError("a model is offered by two upstreams")
    unknown = [client_model(conf, name) for name in conf["CPA_CLIENTS"].split() if client_model(conf, name) not in known]
    unknown += [model for model in reasoning(conf) if model not in known]
    if unknown:
        raise ConfError("no upstream offers " + ", ".join(sorted(set(unknown))))
    if conf["CPA_HOST"].endswith(".svc.cluster.local"):
        raise ConfError("CPA_HOST is the Ingress host for clients outside the cluster; do not reuse a Service name")
    if not re.fullmatch(r"[^@\s]+@sha256:[0-9a-f]{64}", conf["CPA_IMAGE_REF"]):
        raise ConfError("CPA_IMAGE_REF must be <repository>@sha256:<digest>; tags are not accepted")
    if ao_mode(conf) != "off":
        if not re.fullmatch(r"[^@\s]+@sha256:[0-9a-f]{64}", conf.get("CPA_PLUGIN_IMAGE_REF", "")):
            raise ConfError("CPA_PLUGIN_IMAGE_REF must be <repository>@sha256:<digest>")
        if not conf.get("CPA_AO_API_KEY"):
            raise ConfError("CPA_AO_API_KEY is empty")
        plugin_settings(conf)
    return conf


def service_url(conf: dict[str, str]) -> str:
    """Base URL for applications inside the cluster (Service and release share the namespace name)."""
    return f"http://{conf['CPA_NAMESPACE']}.{conf['CPA_NAMESPACE']}.svc.cluster.local:{PORT}/v1"


def variable(prefix: str, name: str, suffix: str = "") -> str:
    """CPA_CLIENT_KEY + "my-app" -> CPA_CLIENT_KEY_MY_APP"""
    return "_".join(filter(None, (prefix, re.sub(r"[^A-Z0-9]", "_", name.upper()), suffix)))


def client_keys(conf: dict[str, str]) -> dict[str, str]:
    return {name: conf[variable("CPA_CLIENT_KEY", name)] for name in conf["CPA_CLIENTS"].split()}


def client_model(conf: dict[str, str], name: str) -> str:
    return conf[variable("CPA_CLIENT_MODEL", name)]


def upstream(conf: dict[str, str], name: str) -> dict:
    get = lambda suffix: conf[variable("CPA_UPSTREAM", name, suffix)]  # noqa: E731
    return {"base_url": get("BASE_URL").rstrip("/"), "api_key": get("API_KEY"), "models": get("MODELS").split()}


def all_models(conf: dict[str, str]) -> list[str]:
    return [model for name in conf["CPA_UPSTREAMS"].split() for model in upstream(conf, name)["models"]]


def reasoning(conf: dict[str, str]) -> dict[str, tuple[str, list[str]]]:
    """CPA_REASONING as {model: (default effort, supported efforts)}"""
    result = {}
    for entry in conf.get("CPA_REASONING", "").split():
        match = re.fullmatch(r"([^=\s]+)=([a-z]+):([a-z]+(?:,[a-z]+)*)", entry)
        if not match or match[2] not in match[3].split(","):
            raise ConfError("CPA_REASONING must be <model>=<default>:<value>,<value>...")
        result[match[1]] = (match[2], match[3].split(","))
    return result


def render_upstream(conf: dict[str, str], name: str) -> dict:
    source, efforts, models = upstream(conf, name), reasoning(conf), []
    openai = source["base_url"].startswith("https://api.openai.com/")
    for model in source["models"]:
        entry: dict = {"name": model, "alias": model}
        if openai:
            entry["use-max-completion-tokens"] = True  # current OpenAI models reject max_tokens
        if model in efforts:
            # Without this list CPA only knows low, medium and high, and turns "none" into "low".
            entry["thinking"] = {"levels": efforts[model][1]}
        models.append(entry)
    return {"name": name, "base-url": source["base_url"], "keys": [{"api-key": source["api_key"]}], "models": models}


def ao_mode(conf: dict[str, str]) -> str:
    mode = conf.get("CPA_AO_MODE") or "off"
    if mode not in ("off", "observe", "control"):
        raise ConfError("CPA_AO_MODE must be off, observe or control")
    return mode


def caller_scope(key: str) -> str:
    """What CPA tells a plugin about the key of a client."""
    return hashlib.sha256(b"cli-proxy-api:caller-scope:v1\0" + key.encode()).hexdigest()


def plugin_settings(conf: dict[str, str]) -> str:
    """deploy/splunk-ao.yaml with the values of this environment."""
    def value(match: re.Match) -> str:
        kind, _, name = match[1].rpartition(":")
        if name == "CONTROL":
            return str(ao_mode(conf) == "control").lower()
        found = client_keys(conf).get(name, "") if kind == "SCOPE" else conf.get(name, "")
        if found in ("", "ReplaceMe"):
            raise ConfError(f"{PLUGIN_SETTINGS.name} needs {name}, which is not set")
        return caller_scope(found) if kind == "SCOPE" else found

    lines = PLUGIN_SETTINGS.read_text(encoding="utf-8").splitlines()
    return "\n".join(re.sub(r"\$\{([^}]+)\}", value, line) for line in lines if not line.lstrip().startswith("#"))


def bcrypt_hash(secret: str, context: str) -> str:
    """Hash with libcrypt. The salt is derived from the key, so that the same settings
    always render the same configuration and do not restart CPA."""
    import ctypes
    import ctypes.util

    alphabet = "./ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
    standard = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
    digest = hashlib.sha256(f"{context}\0{secret}".encode()).digest()[:16]
    salt = base64.b64encode(digest).decode().rstrip("=").translate(str.maketrans(standard, alphabet))
    library = ctypes.CDLL(ctypes.util.find_library("crypt") or "libcrypt.so.1")
    library.crypt.restype = ctypes.c_char_p
    result = (library.crypt(secret.encode(), f"$2b$10${salt}".encode()) or b"").decode()
    if not re.fullmatch(r"\$2b\$10\$[./A-Za-z0-9]{53}", result):
        raise ConfError("libcrypt on this host cannot create a bcrypt hash")
    return result


def render(conf: dict[str, str]) -> dict:
    return {
        "config-version": 8,
        "server": {
            "server-id": str(uuid.uuid5(uuid.UUID(conf["CPA_CLUSTER_UID"]), conf["CPA_NAMESPACE"])),
            "host": "",
            "port": PORT,
            # The default 0 cuts running requests off when the Pod is replaced.
            "shutdown-timeout": SHUTDOWN_SECONDS,
            # Turns request logging off completely. By default CPA writes the full request,
            # including the prompt, to an error log file whenever the upstream fails.
            "commercial-mode": True,
            "kv-store": {"disabled": True},
        },
        # Local connections only. Do not set the environment variable MANAGEMENT_PASSWORD:
        # it silently overrides allow-remote and opens the API to the whole cluster.
        "management": {
            "allow-remote": False,
            "secret-key": bcrypt_hash(conf["CPA_MANAGEMENT_KEY"], conf["CPA_CLUSTER_UID"]),
            "disable-control-panel": True,
        },
        "access": {"api-keys": list(client_keys(conf).values())},
        # Every model has a single upstream credential. Retries are left to the clients, and an
        # upstream error must not take the credential out of service for a minute.
        "routing": {"retry": {"request-retry": 0}, "cooldown": {"disable-cooling": True}},
        "oauth": {"auth-dir": "/data/auths"},
        "api-keys": {"openai-compatibility": [render_upstream(conf, name) for name in conf["CPA_UPSTREAMS"].split()]},
        "requests": {"payload": {"default": [
            {"models": [{"name": model, "protocol": "openai"}], "params": {"reasoning_effort": default}}
            for model, (default, _) in reasoning(conf).items()]}},
        "observability": {"logs": {"debug": False, "logging-to-file": False, "request-log": False}},
    }


def render_text(conf: dict[str, str]) -> str:
    text = "".join(f"{key}: {json.dumps(value)}\n" for key, value in render(conf).items())
    if ao_mode(conf) == "off":
        return text + "plugins: {enabled: false}\n"
    settings = "".join(f"      {line}\n" for line in plugin_settings(conf).splitlines())
    return text + "plugins:\n  enabled: true\n  dir: plugins\n  configs:\n    splunk-ao:\n" + settings


def main(argv: list[str]) -> int:
    if len(argv) != 3 or argv[1] not in ("render", "check"):
        print(__doc__, file=sys.stderr)
        return 2
    try:
        conf = load(argv[2])
        if argv[1] == "render":
            if sys.stdout.isatty():
                raise ConfError("the output contains keys; pipe it into a Secret")
            sys.stdout.write(render_text(conf))
    except (ConfError, OSError) as error:
        print(f"ERROR: {Path(argv[2]).name}: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
