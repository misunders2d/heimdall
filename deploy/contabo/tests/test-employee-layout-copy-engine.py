#!/usr/bin/env python3
"""copy_engine from employee-layout.sh against synthetic install dirs only.

Never touches /opt/assistant or /root: the function body is extracted and run
with a temporary root and an `install` shim that drops root ownership.
"""
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

SOURCE = Path(os.environ.get('HEIMDALL_LAYOUT_SCRIPT') or Path(__file__).resolve().parents[1] / 'employee-layout.sh')
ELF = b'\x7fELF' + b'\0' * 12


def function_text():
    match = re.search(r'^copy_engine\(\) \{\n.*?^\}\n', SOURCE.read_text(), re.S | re.M)
    if not match:
        raise AssertionError('copy_engine() not found in ' + str(SOURCE))
    return match.group(0)


def write(path, data, mode):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    path.chmod(mode)


class CopyEngineTest(unittest.TestCase):
    def run_copy(self, root, name, link):
        shim = 'install() { local a=(); while (($#)); do case $1 in -o|-g) shift 2;; *) a+=("$1"); shift;; esac; done; command install "${a[@]}"; }\n'
        script = 'set -euo pipefail\n' + shim + 'root=' + str(root) + '\n' + function_text() + 'copy_engine ' + name + ' ' + str(link) + '\n'
        result = subprocess.run(['bash', '-c', script], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def test_codex_helpers(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            install = tmp / 'home/.codex/packages/0.172.0/bin'
            write(install / 'codex', ELF + b'main', 0o755)
            write(install / 'codex-code-mode-host', ELF + b'host', 0o755)
            write(install / 'codex-exec-server', ELF + b'exec', 0o755)
            write(install / 'codex-notes', b'#!/bin/sh\n', 0o755)       # script: skipped
            write(install / 'codex-noexec', ELF, 0o644)                 # not executable: skipped
            write(install / 'auth.json', b'{"secret":1}', 0o600)          # unrelated: never copied
            write(install / 'other-tool', ELF, 0o755)                   # unrelated: never copied
            (install / 'codex-link').symlink_to(install / 'other-tool')  # symlink: skipped
            link = tmp / 'home/.local/bin/codex'
            link.parent.mkdir(parents=True)
            link.symlink_to(install / 'codex')
            root = tmp / 'opt'
            (root / 'bin').mkdir(parents=True)
            write(root / 'runtime/codex/codex-old-helper', ELF, 0o755)  # stale: removed

            out = self.run_copy(root, 'codex', link)

            dest = root / 'runtime/codex'
            self.assertEqual(sorted(p.name for p in dest.iterdir()), ['codex', 'codex-code-mode-host', 'codex-exec-server'], out)
            for path in dest.iterdir():
                self.assertEqual(path.stat().st_mode & 0o7777, 0o755)
                self.assertFalse(path.is_symlink())
            self.assertEqual((dest / 'codex-code-mode-host').read_bytes(), ELF + b'host')
            self.assertEqual(os.readlink(root / 'bin/codex'), '../runtime/codex/codex')
            self.assertIn('removed stale codex helper codex-old-helper', out)

    def test_claude_versions_dir(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            versions = tmp / 'home/.local/share/claude/versions'
            write(versions / '2.1.333', ELF + b'new', 0o755)
            write(versions / '2.1.300', ELF + b'old', 0o755)
            link = tmp / 'home/.local/bin/claude'
            link.parent.mkdir(parents=True)
            link.symlink_to(versions / '2.1.333')
            root = tmp / 'opt'
            (root / 'bin').mkdir(parents=True)

            self.run_copy(root, 'claude', link)

            dest = root / 'runtime/claude'
            self.assertEqual([p.name for p in dest.iterdir()], ['claude'])
            self.assertEqual((dest / 'claude').read_bytes(), ELF + b'new')


if __name__ == '__main__':
    unittest.main()
