import io
import json
import tempfile
import threading
import unittest
import unittest.mock as mock
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from flask import Flask

from neat_insight import genai_relay as relay
from neat_insight.board.target import BoardTarget

# A JPEG's first and last bytes, with bytes that are not valid UTF-8 between.
_JPEG = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01" + bytes(range(256)) + b"\xff\xd9"

# The board's refusals to load a model, as GenAI Studio words them, by model name.
_LOAD_REFUSALS = {
    "Qwen": "'Qwen' cannot be loaded — download is incomplete (a download is still in progress). "
    "Re-download it from Add Model.",
    "damaged": "'damaged' cannot be loaded — incomplete weight file: model.elf. "
    "Re-download it from Add Model.",
}


class _FakeStudio(BaseHTTPRequestHandler):
    """A stand-in for the board's GenAI Studio backend (plain HTTP)."""

    protocol_version = "HTTP/1.1"
    requests = []
    release_second_chunk = threading.Event()

    def log_message(self, *args):
        pass

    def _record(self, body=b""):
        type(self).requests.append(
            {"method": self.command, "path": self.path, "headers": dict(self.headers), "body": body}
        )

    def _send_json(self, status, payload, extra_headers=None):
        data = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        for name, value in (extra_headers or {}).items():
            self.send_header(name, value)
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self._record()
        if self.path == "/health":
            self._send_json(200, {"ok": True, "mode": "backend-only"})
        elif self.path == "/board-camera/devices":
            self._send_json(200, {"devices": [{"device": "/dev/video16", "name": "USB Camera"}], "default": "/dev/video16"})
        elif self.path.startswith("/board-camera/snapshot"):
            if self.path.endswith("device=%2Fdev%2Fvideo16"):
                self.send_response(200)
                self.send_header("Content-Type", "image/jpeg")
                self.send_header("Content-Length", str(len(_JPEG)))
                self.send_header("Cache-Control", "no-store")
                self.send_header("X-Capture-Tool", "ffmpeg")
                self.end_headers()
                self.wfile.write(_JPEG)
            elif self.path.endswith("device=%2Fdev%2Fvideo9"):
                self._send_json(503, {"error": "Board camera capture failed"})
            else:
                self._send_json(400, {"error": "Invalid board camera device"})
        elif self.path.startswith("/models/logs/stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            for event in (b"data: first\n\n", b"data: second\n\n"):
                if event == b"data: second\n\n":
                    type(self).release_second_chunk.wait(5)
                self.wfile.write(b"%x\r\n%s\r\n" % (len(event), event))
                self.wfile.flush()
            self.wfile.write(b"0\r\n\r\n")
        else:
            self._send_json(404, {"error": "unknown"})

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length)
        self._record(body)
        if self.path == "/v1/audio/transcriptions":
            self._send_json(
                200,
                {"bytes": len(body), "type": self.headers.get("Content-Type")},
                {"X-ASR-Model": "whisper-small", "X-Elapsed-Time": "0.4"},
            )
        elif self.path == "/models/load":
            name = json.loads(body or b"{}").get("name")
            if name in _LOAD_REFUSALS:
                self._send_json(400, {"error": _LOAD_REFUSALS[name]}, {"X-Request-Id": "r1"})
            elif name == "hang-up":
                # A refusal that promises more than it sends.
                self.send_response(400)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", "100")
                self.end_headers()
                self.wfile.write(b'{"error": "')
                self.wfile.flush()
                self.close_connection = True
            else:
                self._send_json(409, {"error": "Another model is loading"})
        elif self.path == "/v1/audio/speech":
            # Promise 100 bytes, send 10, hang up: the board dying mid-reply.
            self.send_response(200)
            self.send_header("Content-Type", "audio/wav")
            self.send_header("Content-Length", "100")
            self.end_headers()
            self.wfile.write(b"RIFF012345")
            self.wfile.flush()
            self.close_connection = True
        elif self.path == "/v1/chat/completions":
            # A chunked stream that stops without its final chunk.
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            event = b"data: partial\n\n"
            self.wfile.write(b"%x\r\n%s\r\n" % (len(event), event))
            self.wfile.flush()
            self.close_connection = True
        else:
            self._send_json(200, {"echo": json.loads(body or b"{}")})


class GenaiRelayTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), _FakeStudio)
        cls.server_thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.server_thread.start()
        cls.board = f"http://127.0.0.1:{cls.server.server_address[1]}"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        _FakeStudio.requests = []
        _FakeStudio.release_second_chunk.clear()
        self.tmpdir = tempfile.TemporaryDirectory()
        self.cfg = Path(self.tmpdir.name) / "cfg.json"
        patches = [
            mock.patch.object(relay, "_cfg_path", lambda: self.cfg),
            mock.patch.object(relay, "is_sima_board", lambda: False),
            mock.patch.object(relay, "get_devkit_sync_devkit_ip", lambda: ""),
        ]
        for patch in patches:
            patch.start()
            self.addCleanup(patch.stop)
        self.addCleanup(self.tmpdir.cleanup)

        app = Flask(__name__)
        app.register_blueprint(relay.genai_bp)
        self.client = app.test_client()

    def _configure(self, **settings):
        response = self.client.post("/api/genai/settings", json=settings)
        self.assertEqual(response.status_code, 200, response.get_data(as_text=True))
        return response.get_json()

    # --- settings -----------------------------------------------------------

    def test_default_address_is_the_board_itself_or_the_paired_devkit(self):
        with mock.patch.object(relay, "is_sima_board", lambda: True):
            self.assertEqual(relay.default_board_url(), "https://127.0.0.1:5000")
        with mock.patch.object(relay, "get_devkit_sync_devkit_ip", lambda: "192.168.2.3"):
            self.assertEqual(relay.default_board_url(), "https://192.168.2.3:5000")
        self.assertEqual(relay.default_board_url(), "")

    def test_a_board_entered_in_the_header_is_the_default_address(self):
        # Setup runs on that board, so GenAI Studio is there, whatever else is paired.
        app = Flask(__name__)

        def selected(target):
            app.extensions["neat_board"] = mock.Mock(target=lambda: target)

        with app.app_context(), mock.patch.object(relay, "get_devkit_sync_devkit_ip", lambda: "192.168.2.3"):
            selected(BoardTarget("ssh", "manual", "192.168.2.7", 22, "sima"))
            self.assertEqual(relay.default_board_url(), "https://192.168.2.7:5000")
            with mock.patch.object(relay, "is_sima_board", lambda: True):
                self.assertEqual(relay.default_board_url(), "https://192.168.2.7:5000", "also on a board")
            selected(BoardTarget("ssh", "manual", "fe80::1", 22, "sima"))
            self.assertEqual(relay.default_board_url(), "https://[fe80::1]:5000")
            # Only one entered by hand: the others keep their own default.
            selected(BoardTarget("ssh", "sdk-env", "192.168.2.9", 22, "sima"))
            self.assertEqual(relay.default_board_url(), "https://192.168.2.3:5000")
            selected(None)
            self.assertEqual(relay.default_board_url(), "https://192.168.2.3:5000")

    def test_settings_round_trip_keeps_other_config(self):
        self.cfg.write_text(json.dumps({"remote-devkit": {"ip": "10.0.0.9"}}))

        body = self._configure(url="https://192.168.2.3:5000/")

        self.assertEqual(body["url"], "https://192.168.2.3:5000")
        self.assertEqual(body["configuredUrl"], "https://192.168.2.3:5000")
        stored = json.loads(self.cfg.read_text())
        self.assertEqual(stored["remote-devkit"], {"ip": "10.0.0.9"})
        self.assertEqual(stored["genai"]["url"], "https://192.168.2.3:5000")

        cleared = self._configure(url="")
        self.assertIsNone(cleared["configuredUrl"])

    def test_settings_reject_addresses_that_are_not_a_plain_origin(self):
        for bad in ("ftp://board", "board:5000", "https://board:5000/v1", "https://user@board", 5,
                    "https://[not-ip]", "https://[foo", "https://board:99999",
                    "https://board name:5000", "https://board\tx", "https://.example:5000", "https://a..b", "https://board:0", "http://board:0",
                    "https://:secret@board", "https://@board"):
            with self.subTest(url=bad):
                response = self.client.post("/api/genai/settings", json={"url": bad})
                self.assertEqual(response.status_code, 400)
                self.assertEqual(response.get_json()["reason"], "bad-request")

    def test_an_unreadable_settings_file_is_not_overwritten(self):
        for broken in ("{not json", "[1, 2]"):
            with self.subTest(content=broken):
                self.cfg.write_text(broken)
                response = self.client.post("/api/genai/settings", json={"url": self.board})
                self.assertEqual(response.status_code, 500)
                self.assertEqual(response.get_json()["reason"], "cfg-unreadable")
                self.assertEqual(self.cfg.read_text(), broken)

    def test_an_unreadable_settings_file_stops_the_relay_instead_of_using_another_board(self):
        self.cfg.write_text("{not json")
        with mock.patch("neat_insight.genai_relay.default_board_url", return_value=self.board):
            for response in (self.client.get("/api/genai/health"), self.client.get("/api/genai/settings")):
                self.assertEqual(response.status_code, 500)
                self.assertEqual(response.get_json()["reason"], "cfg-unreadable")
        self.assertEqual(_FakeStudio.requests, [])   # nothing reached the default board

    def test_a_failed_save_answers_json_not_a_server_page(self):
        with mock.patch("neat_insight.genai_relay._write_cfg", side_effect=PermissionError("read-only")):
            response = self.client.post("/api/genai/settings", json={"url": self.board})
        self.assertEqual(response.status_code, 500)
        self.assertEqual(response.get_json()["reason"], "cfg-unwritable")

    # --- relay --------------------------------------------------------------

    def test_relays_health_from_the_board(self):
        self._configure(url=self.board)

        response = self.client.get("/api/genai/health")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.get_json(), {"ok": True, "mode": "backend-only"})
        self.assertEqual(_FakeStudio.requests[-1]["path"], "/health")

    def test_refuses_shutdown_and_paths_outside_the_studio_api(self):
        self._configure(url=self.board)
        for path in ("shutdown", "playground/", "static/newui.js", "models/../shutdown", "settingsx",
                     "upload-to-rag", "rag/../shutdown"):
            with self.subTest(path=path):
                response = self.client.post(f"/api/genai/{path}")
                self.assertEqual(response.status_code, 404)
                self.assertEqual(response.get_json()["reason"], "not-relayed")
        self.assertEqual(_FakeStudio.requests, [])

    def test_relays_document_search_routes(self):
        self.assertTrue(relay.is_allowed_path("rag/status"))
        self.assertTrue(relay.is_allowed_path("rag/upload"))
        self.assertFalse(relay.is_allowed_path("upload-to-rag"))

    def test_relays_board_camera_routes(self):
        self.assertTrue(relay.is_allowed_path("board-camera/devices"))
        self.assertTrue(relay.is_allowed_path("board-camera/snapshot"))
        self.assertFalse(relay.is_allowed_path("board-camera/../shutdown"))
        self.assertFalse(relay.is_allowed_path("board-camera"))
        # Listing is quick; a snapshot may try several capture tools on the board.
        self.assertIn("board-camera/devices", relay._QUICK_PATHS)
        self.assertNotIn("board-camera/snapshot", relay._QUICK_PATHS)
        self._configure(url=self.board)

        response = self.client.get("/api/genai/board-camera/devices")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.get_json()["default"], "/dev/video16")

    def test_a_board_camera_snapshot_passes_through_byte_for_byte(self):
        self._configure(url=self.board)

        response = self.client.get("/api/genai/board-camera/snapshot?device=%2Fdev%2Fvideo16")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.data, _JPEG)
        self.assertEqual(response.headers["Content-Type"], "image/jpeg")
        self.assertEqual(response.headers["Content-Length"], str(len(_JPEG)))
        self.assertEqual(response.headers["Cache-Control"], "no-store")
        self.assertEqual(response.headers["X-Capture-Tool"], "ffmpeg")
        self.assertEqual(_FakeStudio.requests[-1]["path"], "/board-camera/snapshot?device=%2Fdev%2Fvideo16")

    def test_a_refused_board_camera_snapshot_keeps_the_board_error(self):
        self._configure(url=self.board)
        for device, status, message in (("%2Fdev%2Fvideo9", 503, "Board camera capture failed"),
                                        ("nope", 400, "Invalid board camera device")):
            with self.subTest(device=device):
                response = self.client.get(f"/api/genai/board-camera/snapshot?device={device}")
                self.assertEqual(response.status_code, status)
                self.assertEqual(response.get_json(), {"error": message})

    def test_status_and_stop_calls_fail_fast(self):
        # A board that stops answering must not hold the benchmark's polling
        # (or Stop) for the long timeout meant for loads and replies.
        for path in ("benchmark/status", "benchmark/stop", "rag/status", "health", "models/status"):
            self.assertIn(path, relay._QUICK_PATHS)
        for path in ("models/load", "benchmark/run", "rag/upload", "v1/chat/completions"):
            self.assertNotIn(path, relay._QUICK_PATHS)

    def test_streams_server_sent_events_without_buffering(self):
        self._configure(url=self.board)

        response = self.client.get("/api/genai/models/logs/stream?after=3", buffered=False)
        self.addCleanup(response.close)
        chunks = iter(response.response)

        # The first event must arrive while the board is still holding back the second.
        first = next(chunks)
        self.assertIn(b"data: first", first)
        self.assertNotIn(b"data: second", first)
        _FakeStudio.release_second_chunk.set()
        rest = b"".join(chunks)

        self.assertIn(b"data: second", rest)
        self.assertEqual(response.headers["Content-Type"], "text/event-stream")
        self.assertEqual(response.headers["X-Accel-Buffering"], "no")
        self.assertEqual(_FakeStudio.requests[-1]["path"], "/models/logs/stream?after=3")

    def test_forwards_multipart_uploads_and_keeps_studio_headers(self):
        self._configure(url=self.board)
        audio = b"RIFF" + b"\x00" * 4096

        response = self.client.post(
            "/api/genai/v1/audio/transcriptions",
            data={"file": (io.BytesIO(audio), "clip.wav"), "response_format": "json"},
            content_type="multipart/form-data",
        )

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.headers["X-ASR-Model"], "whisper-small")
        self.assertEqual(response.headers["X-Elapsed-Time"], "0.4")
        sent = _FakeStudio.requests[-1]
        self.assertTrue(sent["headers"]["Content-Type"].startswith("multipart/form-data; boundary="))
        self.assertIn(audio, sent["body"])

    def test_passes_the_board_status_through(self):
        self._configure(url=self.board)

        response = self.client.post("/api/genai/models/load", json={"name": "m"})

        self.assertEqual(response.status_code, 409)
        self.assertEqual(response.get_json(), {"error": "Another model is loading"})

    def test_a_load_refused_mid_download_asks_to_wait_and_other_refusals_pass_through(self):
        self._configure(url=self.board)
        for name, error in (
            ("Qwen", "'Qwen' is still downloading. Wait for it to finish, then try again."),
            ("damaged", _LOAD_REFUSALS["damaged"]),
        ):
            with self.subTest(name=name):
                response = self.client.post("/api/genai/models/load", json={"name": name})
                self.assertEqual(response.status_code, 400)
                self.assertEqual(response.get_json(), {"error": error})
                self.assertEqual(response.headers["Content-Length"], str(len(response.data)))
                self.assertEqual(response.headers["X-Request-Id"], "r1")

    def test_a_board_that_hangs_up_mid_reply_is_not_passed_on_as_complete(self):
        self._configure(url=self.board)
        for path, payload in (("/api/genai/v1/audio/speech", {"input": "hi"}),
                              ("/api/genai/v1/chat/completions", {"stream": True})):
            with self.subTest(path=path):
                response = self.client.post(path, json=payload)
                self.assertEqual(response.status_code, 200)
                with self.assertRaises(ConnectionAbortedError):
                    response.get_data()
        # A refused load is read whole, so its truncation is reported up front.
        response = self.client.post("/api/genai/models/load", json={"name": "hang-up"})
        self.assertEqual(response.status_code, 502)
        self.assertEqual(response.get_json()["reason"], "truncated")

    def test_a_saved_address_that_does_not_parse_is_refused_as_json(self):
        for stored in ("https://[foo", "https://board:abc", "board:5000"):
            with self.subTest(url=stored):
                self.cfg.write_text(json.dumps({"genai": {"url": stored}}))
                response = self.client.get("/api/genai/health")
                self.assertEqual(response.status_code, 503)
                self.assertEqual(response.get_json()["reason"], "invalid-address")

    def test_encoded_paths_reach_the_board_encoded(self):
        self._configure(url=self.board)
        response = self.client.get("/api/genai/v1/a%20b")
        self.assertEqual(response.status_code, 404)   # the board answered
        self.assertEqual(_FakeStudio.requests[-1]["path"], "/v1/a%20b")

    def test_reports_an_unreachable_board(self):
        with socket_closed_port() as port:
            self._configure(url=f"http://127.0.0.1:{port}")
            response = self.client.get("/api/genai/health")

        self.assertEqual(response.status_code, 502)
        self.assertEqual(response.get_json()["reason"], "unreachable")

    def test_reports_when_no_board_is_configured(self):
        response = self.client.get("/api/genai/health")

        self.assertEqual(response.status_code, 503)
        self.assertEqual(response.get_json()["reason"], "not-configured")


class socket_closed_port:
    """A local port with nothing listening on it."""

    def __enter__(self):
        import socket

        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        self.port = sock.getsockname()[1]
        sock.close()
        return self.port

    def __exit__(self, *exc):
        return False


if __name__ == "__main__":
    unittest.main()
