"""Relay from Insight to the GenAI Studio backend on a board.

The GenAI tab calls ``/api/genai/<path>`` on Insight; this blueprint forwards the
request to the Studio backend started with ``run.sh``
(``https://<board>:5000/<path>`` by default) and streams the answer back. The
browser therefore talks to one HTTPS origin: it never has to accept the board's
self-signed certificate, and the board needs no CORS allowlist.

Only the Studio's API prefixes are forwarded, and never ``/shutdown``. The board
address lives in Insight's ``cfg.json`` under ``"genai"``.
"""

from __future__ import annotations

import http.client
import json
import os
import re
import ssl
import tempfile
import urllib.parse
from pathlib import Path
from typing import Optional

from flask import Blueprint, Response, current_app, has_app_context, jsonify, request, stream_with_context

from neat_insight.utils import get_devkit_sync_devkit_ip, init_environment, is_sima_board

genai_bp = Blueprint("genai", __name__)

STUDIO_PORT = 5000
CFG_SECTION = "genai"

# Studio backend-only API surface (apps: neat-genai-studio/src/python/ui/backend_mode.py),
# minus /shutdown: Insight must never stop the board's backend.
_ALLOWED_EXACT = ("health", "voices")
_ALLOWED_PREFIXES = (
    "v1/",
    "audio/",
    "models/",
    "benchmark/",
    "tts/",
    "piperplus/",
    "supertonic/",
    "voices/",
    "rag/",
    "board-camera/",
)
# Quick status and control calls fail fast so the tab can show "unavailable"
# or give up on a stuck run; model loads, downloads, document updates,
# streamed replies and board-camera snapshots (the board tries several capture
# tools in turn) can legitimately take longer.
_QUICK_PATHS = ("health", "models/status", "models/catalog", "benchmark/status", "benchmark/stop", "rag/status", "board-camera/devices")
_QUICK_TIMEOUT_S = 5.0
_LONG_TIMEOUT_S = 900.0
_STREAM_CHUNK = 64 * 1024

_REQUEST_HEADERS = ("Content-Type", "Accept", "Last-Event-ID")
_RESPONSE_HEADERS = ("Content-Type", "Content-Disposition", "Cache-Control", "Content-Length")
# Control characters and spaces: http.client refuses them in a host.
_BAD_HOST_CHARS = re.compile(r"[\x00-\x20\x7f]")
# Older Studio versions give the same recovery advice for active and failed downloads.
_LEGACY_DOWNLOADING_SUFFIX = (
    " cannot be loaded — download is incomplete (a download is still in progress). "
    "Re-download it from Add Model."
)
_MAX_LOAD_REFUSAL = 64 * 1024


def _cfg_path() -> Path:
    return Path(init_environment()["NEAT_INSIGHT_DATA"]) / "cfg.json"


def _json_error(message: str, status: int, reason: str):
    return jsonify({"error": message, "reason": reason}), status


class CfgUnreadable(Exception):
    """cfg.json exists but could not be read as a JSON object."""


def _read_cfg(strict: bool = False) -> dict:
    """The parsed cfg.json; {} when it does not exist. An unreadable or
    malformed file also reads as {} unless ``strict``, which raises
    CfgUnreadable so a caller about to write does not overwrite data
    (cfg.json also holds the remote-devkit settings)."""
    path = _cfg_path()
    try:
        with open(path, "r", encoding="utf-8") as handle:
            data = json.load(handle)
    except FileNotFoundError:
        return {}
    except (OSError, ValueError) as exc:
        if strict:
            raise CfgUnreadable(f"{path}: {exc}") from exc
        return {}
    if not isinstance(data, dict):
        if strict:
            raise CfgUnreadable(f"{path}: not a JSON object")
        return {}
    return data


def _write_cfg(data: dict) -> None:
    path = _cfg_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    # Write a sibling temp file and rename, so a crash never leaves a half-written
    # cfg.json (it also holds the remote-devkit settings).
    fd, tmp = tempfile.mkstemp(prefix=".cfg-", suffix=".json", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(data, handle, indent=2)
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _section() -> dict:
    """The genai settings. Raises CfgUnreadable when cfg.json exists but cannot
    be read: falling back to the default board could send prompts and audio
    to a device other than the configured one."""
    section = _read_cfg(strict=True).get(CFG_SECTION)
    return section if isinstance(section, dict) else {}


def _cfg_unreadable(exc: Exception):
    return _json_error(
        f"Insight's settings file could not be read: {exc}. Fix or remove it, then set the board address again.",
        500,
        "cfg-unreadable",
    )


def _studio_url(host: str) -> str:
    return f"https://[{host}]:{STUDIO_PORT}" if ":" in host else f"https://{host}:{STUDIO_PORT}"


def _entered_board_host() -> str:
    """The board entered by hand in Insight's header, or "": setup runs GenAI Studio there."""
    manager = current_app.extensions.get("neat_board") if has_app_context() else None
    target = manager.target() if manager else None
    return target.host if target and target.source == "manual" else ""


def default_board_url() -> str:
    """The Studio backend Insight connects to when no address is configured: the board
    entered in Insight's header, else this board, else the paired DevKit."""
    entered = _entered_board_host()
    if entered:
        return _studio_url(entered)
    if is_sima_board():
        return f"https://127.0.0.1:{STUDIO_PORT}"
    try:
        devkit_ip = get_devkit_sync_devkit_ip()
    except RuntimeError:
        devkit_ip = ""
    return _studio_url(devkit_ip) if devkit_ip else ""


def _configured_url() -> str:
    configured = _section().get("url")
    return configured if isinstance(configured, str) else ""


def board_url() -> str:
    """The board address in use: the configured one when it is valid, the
    derived default when none is configured, else "" (a stored address that
    does not parse, from a hand edit or an older build, is not used)."""
    configured = _configured_url()
    if configured:
        return _normalize_url(configured) or ""
    return default_board_url()


def _normalize_url(raw: str) -> Optional[str]:
    """``scheme://host[:port]`` for an http(s) URL with a host, else None."""
    # urlsplit and .port raise ValueError for a malformed authority such as
    # "https://[foo": that is a bad address, not a server error.
    try:
        # Checked before parsing: urlsplit silently drops tabs and newlines.
        if _BAD_HOST_CHARS.search(raw.strip()):
            return None
        parts = urllib.parse.urlsplit(raw.strip())
        if parts.scheme not in ("http", "https") or not parts.hostname:
            return None
        # The encoding http.client applies to the host: it rejects empty DNS
        # labels such as "https://.example" (UnicodeError is a ValueError).
        parts.hostname.encode("idna")
        if parts.port == 0:      # would silently become the default port
            return None
        # Any userinfo ("user@", ":secret@", or a bare "@") is refused: it is
        # never used for the connection and would be echoed in messages.
        if parts.path not in ("", "/") or parts.query or parts.fragment or "@" in parts.netloc:
            return None
        parts.port
    except ValueError:
        return None
    return f"{parts.scheme}://{parts.netloc}"


def _reword_load_refusal(body: bytes) -> bytes:
    """Correct the advice only for the known mid-download error."""
    try:
        payload = json.loads(body)
    except ValueError:
        return body
    error = payload.get("error") if isinstance(payload, dict) else None
    if not isinstance(error, str) or not error.endswith(_LEGACY_DOWNLOADING_SUFFIX):
        return body
    name = error.removesuffix(_LEGACY_DOWNLOADING_SUFFIX)
    payload["error"] = f"{name} is still downloading. Wait for it to finish, then try again."
    return json.dumps(payload).encode()


def is_allowed_path(subpath: str) -> bool:
    """True for the Studio API paths the relay forwards."""
    if not subpath or subpath.startswith("/"):
        return False
    segments = subpath.split("/")
    if any(segment in ("", ".", "..") for segment in segments[:-1]) or segments[-1] in (".", ".."):
        return False
    return subpath in _ALLOWED_EXACT or subpath.startswith(_ALLOWED_PREFIXES)


@genai_bp.get("/api/genai/settings")
def get_genai_settings():
    """Board address in use, and whether it was configured or derived."""
    try:
        section = _section()
    except CfgUnreadable as exc:
        return _cfg_unreadable(exc)
    configured = section.get("url") if isinstance(section.get("url"), str) else ""
    return jsonify(
        {
            "url": board_url(),
            "configuredUrl": configured or None,
            "defaultUrl": default_board_url() or None,
        }
    )


@genai_bp.post("/api/genai/settings")
def set_genai_settings():
    """Set or clear the board address (an empty string clears it)."""
    payload = request.get_json(silent=True)
    if not isinstance(payload, dict):
        return _json_error("Expected a JSON object.", 400, "bad-request")

    try:
        data = _read_cfg(strict=True)
    except CfgUnreadable as exc:
        return _cfg_unreadable(exc)
    section = data.get(CFG_SECTION) if isinstance(data.get(CFG_SECTION), dict) else {}

    if "url" in payload:
        raw = payload["url"]
        if not isinstance(raw, str):
            return _json_error("'url' must be a string.", 400, "bad-request")
        if raw.strip():
            url = _normalize_url(raw)
            if url is None:
                return _json_error(
                    "'url' must look like https://<board>:5000 (scheme, host and optional port only).",
                    400,
                    "bad-request",
                )
            section["url"] = url
        else:
            section.pop("url", None)

    data[CFG_SECTION] = section
    try:
        _write_cfg(data)
    except OSError as exc:
        return _json_error(f"Insight's settings file could not be saved: {exc}.", 500, "cfg-unwritable")
    return get_genai_settings()


@genai_bp.route("/api/genai/<path:subpath>", methods=["GET", "POST"])
def relay_to_board(subpath: str):
    """Forward a GenAI Studio API call to the board and stream the answer back."""
    if not is_allowed_path(subpath):
        return _json_error(f"/{subpath} is not a GenAI Studio API path Insight relays.", 404, "not-relayed")

    try:
        base = board_url()
        configured = _configured_url()
    except CfgUnreadable as exc:
        return _cfg_unreadable(exc)
    if not base and configured:
        return _json_error(
            "The saved board address is not valid. Set it again in the GenAI tab's settings.",
            503,
            "invalid-address",
        )
    if not base:
        return _json_error(
            "No GenAI Studio board is configured. Set its address in the GenAI tab's settings.",
            503,
            "not-configured",
        )

    target = urllib.parse.urlsplit(base)
    path = "/" + urllib.parse.quote(subpath, safe="/")
    if request.query_string:
        path += "?" + request.query_string.decode("latin-1")

    headers = {name: request.headers[name] for name in _REQUEST_HEADERS if name in request.headers}
    body = request.get_data(cache=False) if request.method == "POST" else None

    timeout = _QUICK_TIMEOUT_S if subpath in _QUICK_PATHS else _LONG_TIMEOUT_S
    if target.scheme == "https":
        # The Studio's certificate is self-signed per board; trust is placed in the
        # configured address, as for Insight's local vf stats.
        conn = http.client.HTTPSConnection(
            target.hostname, 443 if target.port is None else target.port, timeout=timeout, context=ssl._create_unverified_context()
        )
    else:
        conn = http.client.HTTPConnection(target.hostname, 80 if target.port is None else target.port, timeout=timeout)

    try:
        conn.request(request.method, path, body=body, headers=headers)
        upstream = conn.getresponse()
    except (OSError, http.client.HTTPException, UnicodeError) as exc:
        # UnicodeError: a host stored before addresses were validated.
        conn.close()
        return _json_error(f"GenAI Studio backend unreachable at {base}: {exc}", 502, "unreachable")

    def stream():
        complete = False
        try:
            while True:
                chunk = upstream.read1(_STREAM_CHUNK)
                if not chunk:
                    break
                yield chunk
            # read1 also returns b"" at a premature end; http.client still counts
            # the bytes a Content-Length promised (a short chunked body raises).
            complete = not upstream.length
        except (OSError, http.client.HTTPException):
            pass
        finally:
            conn.close()
        if not complete:
            # The board went away mid-response. Abort the connection instead of
            # ending normally, so the client sees a truncated response rather
            # than a complete 200 and the tab can poll /health.
            raise ConnectionAbortedError(f"GenAI Studio backend at {base} closed /{subpath} early")

    response = Response(stream_with_context(stream()), status=upstream.status, direct_passthrough=True)
    for name in _RESPONSE_HEADERS:
        value = upstream.getheader(name)
        if value:
            response.headers[name] = value
    for name, value in upstream.getheaders():
        if name.lower().startswith("x-"):
            response.headers[name] = value

    refused_load = request.method == "POST" and subpath == "models/load" and upstream.status == 400
    if refused_load and upstream.length is not None and upstream.length <= _MAX_LOAD_REFUSAL:
        # A refused load is a short JSON message: read it whole to reword it.
        response.direct_passthrough = False
        try:
            body = response.get_data()
        except ConnectionAbortedError:
            return _json_error("GenAI Studio closed the load response early.", 502, "truncated")
        reworded = _reword_load_refusal(body)
        if reworded != body:
            response.set_data(reworded)  # also recalculates Content-Length
    response.headers["X-Accel-Buffering"] = "no"
    response.call_on_close(conn.close)
    return response
