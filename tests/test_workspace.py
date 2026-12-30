import tempfile
import unittest
import unittest.mock as mock
from pathlib import Path

from flask import Flask

from neat_insight import workspace as workspace_module


class WorkspaceTreeTests(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.root = Path(self.tmpdir.name).resolve()
        self.original_workspace_root = workspace_module._workspace_root
        workspace_module._workspace_root = lambda: self.root

        app = Flask(__name__)
        app.register_blueprint(workspace_module.workspace_bp)
        self.client = app.test_client()

    def tearDown(self):
        workspace_module._workspace_root = self.original_workspace_root
        self.tmpdir.cleanup()

    def test_tree_ignores_macos_trash_before_metadata_access(self):
        (self.root / ".Trash").mkdir()
        (self.root / "app.py").write_text("print('ok')\n", encoding="utf-8")

        original_is_dir = Path.is_dir

        def guarded_is_dir(path):
            if path.name == ".Trash":
                raise PermissionError(1, "Operation not permitted", str(path))
            return original_is_dir(path)

        with mock.patch.object(Path, "is_dir", guarded_is_dir):
            response = self.client.get("/api/workspace/tree")

        self.assertEqual(response.status_code, 200)
        names = [child["name"] for child in response.get_json()["children"]]
        self.assertEqual(names, ["app.py"])

    def test_extensionless_utf8_text_split_at_sniff_limit_is_text(self):
        # Two-byte letters after one ASCII byte: byte 4096 falls inside a letter.
        data = ("a" + "\u0457" * 3000).encode("utf-8")
        self.assertEqual(data[workspace_module.TEXT_SNIFF_LIMIT] & 0xC0, 0x80)
        (self.root / "notes").write_bytes(data)

        response = self.client.get("/api/workspace/file?path=notes")

        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.get_json()["kind"], "text")


if __name__ == "__main__":
    unittest.main()
