"""Read cpa.conf and render the CPA configuration. Python 3 standard library only.

  cpa_conf.py render <cpa.conf>     CPA configuration (JSON, which is valid YAML) on stdout.
                                    It contains keys: pipe it into a Secret, never print it.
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
    "CPA_UPSTREAM_NAME", "CPA_UPSTREAM_BASE_URL", "CPA_UPSTREAM_API_KEY", "CPA_MODELS", "CPA_CLIENTS",
    "CPA_MANAGEMENT_KEY",
)
PORT = 8317
SHUTDOWN_SECONDS = 20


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
    missing += [client_variable(name) for name in conf.get("CPA_CLIENTS", "").split()
                if conf.get(client_variable(name), "") in ("", "ReplaceMe")]
    if missing:
        raise ConfError("empty or still a placeholder: " + ", ".join(missing))
    keys = list(client_keys(conf).values())
    if len(set(keys)) != len(keys):
        raise ConfError("two clients share one key; every application needs its own")
    if conf["CPA_HOST"].endswith(".svc.cluster.local"):
        raise ConfError("CPA_HOST is the Ingress host for clients outside the cluster; do not reuse a Service name")
    if not re.fullmatch(r"[^@\s]+@sha256:[0-9a-f]{64}", conf["CPA_IMAGE_REF"]):
        raise ConfError("CPA_IMAGE_REF must be <repository>@sha256:<digest>; tags are not accepted")
    return conf


def service_url(conf: dict[str, str]) -> str:
    """Base URL for applications inside the cluster (Service and release share the namespace name)."""
    return f"http://{conf['CPA_NAMESPACE']}.{conf['CPA_NAMESPACE']}.svc.cluster.local:{PORT}/v1"


def client_variable(name: str) -> str:
    return "CPA_CLIENT_KEY_" + re.sub(r"[^A-Z0-9]", "_", name.upper())


def client_keys(conf: dict[str, str]) -> dict[str, str]:
    return {name: conf[client_variable(name)] for name in conf["CPA_CLIENTS"].split()}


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
        # There is a single upstream credential. Retries are left to the clients, and an
        # upstream error must not take the credential out of service for a minute.
        "routing": {"retry": {"request-retry": 0}, "cooldown": {"disable-cooling": True}},
        "oauth": {"auth-dir": "/data/auths"},
        "api-keys": {"openai-compatibility": [{
            "name": conf["CPA_UPSTREAM_NAME"],
            "base-url": conf["CPA_UPSTREAM_BASE_URL"].rstrip("/"),
            "keys": [{"api-key": conf["CPA_UPSTREAM_API_KEY"]}],
            "models": [{"name": model, "alias": model} for model in conf["CPA_MODELS"].split()],
        }]},
        "observability": {"logs": {"debug": False, "logging-to-file": False, "request-log": False}},
        "plugins": {"enabled": False},
    }


def main(argv: list[str]) -> int:
    if len(argv) != 3 or argv[1] not in ("render", "check"):
        print(__doc__, file=sys.stderr)
        return 2
    try:
        conf = load(argv[2])
        if argv[1] == "render":
            if sys.stdout.isatty():
                raise ConfError("the output contains keys; pipe it into a Secret")
            json.dump(render(conf), sys.stdout, indent=1)
    except (ConfError, OSError) as error:
        print(f"ERROR: {Path(argv[2]).name}: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
