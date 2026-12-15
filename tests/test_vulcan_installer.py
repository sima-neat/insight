import contextlib
import importlib.util
import io
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

MODULE_PATH = Path(__file__).parents[1] / "scripts" / "install-vulcan-neat-insight.py"
SPEC = importlib.util.spec_from_file_location("install_vulcan_neat_insight", MODULE_PATH)
assert SPEC and SPEC.loader
installer = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = installer
SPEC.loader.exec_module(installer)

OLD_SYS = SimpleNamespace(version_info=(3, 9, 6), executable="/usr/bin/python3")


class FindPythonTests(unittest.TestCase):
    def test_uses_the_running_python_when_it_is_new_enough(self):
        running = SimpleNamespace(version_info=(3, 11, 4), executable="/usr/bin/python3.11")
        with mock.patch.object(installer, "sys", running):
            self.assertEqual(installer._find_python(), "/usr/bin/python3.11")

    def test_finds_a_newer_python_on_path(self):
        def which(name):
            return "/somewhere/bin/python3.11" if name == "python3.11" else None

        def version(python_bin):
            return (3, 11) if str(python_bin) == "/somewhere/bin/python3.11" else None

        with (
            mock.patch.object(installer, "sys", OLD_SYS),
            mock.patch.object(installer.shutil, "which", side_effect=which),
            mock.patch.object(installer, "_python_version", side_effect=version),
            mock.patch.object(installer, "_has_module", return_value=True),
        ):
            self.assertEqual(installer._find_python(), "/somewhere/bin/python3.11")

    def test_finds_homebrew_python_off_path(self):
        brew_python = str(Path("/opt/homebrew/bin") / "python3.11")

        def version(python_bin):
            return (3, 11) if str(python_bin) == brew_python else None

        with (
            mock.patch.object(installer, "sys", OLD_SYS),
            mock.patch.object(installer.shutil, "which", return_value=None),
            mock.patch.object(installer, "_python_version", side_effect=version),
            mock.patch.object(installer, "_has_module", return_value=True),
        ):
            self.assertEqual(installer._find_python(), brew_python)

    def test_skips_a_python_that_cannot_create_a_venv(self):
        with (
            mock.patch.object(installer, "sys", OLD_SYS),
            mock.patch.object(installer.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(installer, "_python_version", return_value=(3, 11)),
            mock.patch.object(installer, "_has_module", side_effect=lambda python, _: str(python).endswith("3.11")),
        ):
            self.assertEqual(installer._find_python(), "/usr/bin/python3.11")

    def test_explains_how_to_get_python_when_none_is_found(self):
        with (
            mock.patch.object(installer, "sys", OLD_SYS),
            mock.patch.object(installer.shutil, "which", return_value=None),
            mock.patch.object(installer, "_python_version", return_value=None),
            self.assertRaises(RuntimeError) as ctx,
        ):
            installer._find_python()
        message = str(ctx.exception)
        self.assertIn("Python 3.10 or newer", message)
        self.assertIn("3.9", message)
        self.assertIn("brew install python@3.11", message)


class PythonVersionTests(unittest.TestCase):
    def test_reads_the_version_of_an_interpreter(self):
        self.assertEqual(installer._python_version(sys.executable), tuple(sys.version_info[:2]))

    def test_returns_none_for_a_missing_interpreter(self):
        self.assertIsNone(installer._python_version("/nonexistent/python3"))


@unittest.skipIf(sys.platform == "win32", "uses the POSIX venv layout")
class EnsureVenvTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.venv_dir = Path(tmp.name) / "venv"
        (self.venv_dir / "bin").mkdir(parents=True)
        (self.venv_dir / "bin" / "python").touch()
        (self.venv_dir / "pyvenv.cfg").touch()

    def test_rebuilds_a_venv_with_an_old_python(self):
        with (
            mock.patch.object(installer, "_python_version", return_value=(3, 9)),
            mock.patch.object(installer, "_find_python", return_value="/opt/homebrew/bin/python3.11"),
            mock.patch.object(installer.subprocess, "run") as run,
            contextlib.redirect_stdout(io.StringIO()) as output,
        ):
            installer._ensure_venv(self.venv_dir)
        self.assertIn("Rebuilding", output.getvalue())
        run.assert_called_once_with(
            ["/opt/homebrew/bin/python3.11", "-m", "venv", "--clear", str(self.venv_dir)], check=True
        )

    def test_rebuilds_a_venv_whose_python_link_is_broken(self):
        python_link = self.venv_dir / "bin" / "python"
        python_link.unlink()
        python_link.symlink_to("/nonexistent/python3.12")
        with (
            mock.patch.object(installer, "_python_version", return_value=None),
            mock.patch.object(installer, "_find_python", return_value="/opt/homebrew/bin/python3.13"),
            mock.patch.object(installer.subprocess, "run") as run,
            contextlib.redirect_stdout(io.StringIO()),
        ):
            installer._ensure_venv(self.venv_dir)
        run.assert_called_once_with(
            ["/opt/homebrew/bin/python3.13", "-m", "venv", "--clear", str(self.venv_dir)], check=True
        )

    def test_keeps_an_old_venv_when_no_new_python_is_found(self):
        with (
            mock.patch.object(installer, "_python_version", return_value=(3, 9)),
            mock.patch.object(installer, "_find_python", side_effect=RuntimeError("no python")),
            mock.patch.object(installer.subprocess, "run") as run,
            self.assertRaises(RuntimeError),
        ):
            installer._ensure_venv(self.venv_dir)
        run.assert_not_called()

    def test_keeps_a_venv_with_a_supported_python(self):
        with (
            mock.patch.object(installer, "_python_version", return_value=(3, 11)),
            mock.patch.object(installer, "_has_module", return_value=True),
            mock.patch.object(installer.subprocess, "run") as run,
        ):
            python_bin = installer._ensure_venv(self.venv_dir)
        self.assertEqual(python_bin, self.venv_dir / "bin" / "python")
        run.assert_not_called()

    def test_rebuilds_a_half_built_venv_without_pip(self):
        with (
            mock.patch.object(installer, "_python_version", return_value=(3, 11)),
            mock.patch.object(installer, "_has_module", return_value=False),
            mock.patch.object(installer, "_find_python", return_value="/usr/bin/python3.11"),
            mock.patch.object(installer.subprocess, "run") as run,
            contextlib.redirect_stdout(io.StringIO()),
        ):
            installer._ensure_venv(self.venv_dir)
        run.assert_called_once_with(
            ["/usr/bin/python3.11", "-m", "venv", "--clear", str(self.venv_dir)], check=True
        )

    def test_does_not_clear_a_directory_that_is_not_a_venv(self):
        (self.venv_dir / "pyvenv.cfg").unlink()
        with (
            mock.patch.object(installer, "_python_version", return_value=(3, 9)),
            mock.patch.object(installer.subprocess, "run") as run,
            self.assertRaisesRegex(RuntimeError, "not a virtual environment"),
        ):
            installer._ensure_venv(self.venv_dir)
        run.assert_not_called()


if __name__ == "__main__":
    unittest.main()
