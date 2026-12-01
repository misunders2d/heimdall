#!/usr/bin/env python3
"""copy_engine/copy_release from employee-layout.sh against synthetic install dirs only.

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
    text = ''
    for name in ('copy_release', 'copy_engine'):
        match = re.search(r'^' + name + r'\(\) \{\n.*?^\}\n', SOURCE.read_text(), re.S | re.M)
        if not match:
            raise AssertionError(name + '() not found in ' + str(SOURCE))
        text += match.group(0)
    return text


def write(path, data, mode):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    path.chmod(mode)


class CopyEngineTest(unittest.TestCase):
    def run_copy(self, root, name, link, ok=True):
        shim = 'install() { local a=(); while (($#)); do case $1 in -o|-g) shift 2;; *) a+=("$1"); shift;; esac; done; command install "${a[@]}"; }\n'
        shim += 'chown() { :; }\n'  # root-owned on the hub; the test runs unprivileged
        script = 'set -euo pipefail\n' + shim + 'root=' + str(root) + '\n' + function_text() + 'copy_engine ' + name + ' ' + str(link) + '\n'
        result = subprocess.run(['bash', '-c', script], capture_output=True, text=True)
        if ok:
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout
        self.assertNotEqual(result.returncode, 0, result.stdout)
        return result.stderr

    def release(self, tmp):
        """A synthetic Codex standalone release shaped like 0.172.0's."""
        rel = tmp / 'home/.codex/packages/standalone/releases/0.172.0'
        write(rel / 'bin/codex', ELF + b'main', 0o755)
        write(rel / 'bin/codex-code-mode-host', ELF + b'host', 0o755)
        write(rel / 'bin/codex-exec-server', ELF + b'exec', 0o755)
        write(rel / 'codex-path/rg', ELF + b'rg', 0o755)
        write(rel / 'codex-resources/bwrap', ELF + b'bwrap-digest-checked', 0o755)
        write(rel / 'codex-resources/voice/bin/codex-voice-host', ELF + b'voice', 0o755)
        write(rel / 'codex-resources/voice/lib/libopus.so.0', ELF + b'opus', 0o555)
        write(rel / 'codex-resources/voice/manifest.json', b'{}', 0o644)
        write(rel / 'codex-package.json', b'{"layoutVersion":1,"entrypoint":"bin/codex","resourcesDir":"codex-resources","pathDir":"codex-path"}', 0o644)
        (rel / 'codex').symlink_to('bin/codex')
        link = tmp / 'home/.local/bin/codex'
        link.parent.mkdir(parents=True)
        link.symlink_to(rel / 'codex')
        return rel, link

    def test_codex_release_mirrored(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            rel, link = self.release(tmp)
            root = tmp / 'opt'
            (root / 'bin').mkdir(parents=True)
            # Upgrade from the flattened layout: every old file goes.
            write(root / 'runtime/codex/codex', ELF + b'old-main', 0o755)
            write(root / 'runtime/codex/codex-code-mode-host', ELF + b'old-host', 0o755)
            write(root / 'runtime/codex/codex-old-helper', ELF, 0o755)
            write(root / 'runtime/.codex.abc123/bin/codex', ELF, 0o755)  # interrupted staging

            self.run_copy(root, 'codex', link)

            dest = root / 'runtime/codex'
            got = sorted(str(p.relative_to(dest)) for p in dest.rglob('*'))
            want = sorted(str(p.relative_to(rel)) for p in rel.rglob('*'))
            self.assertEqual(got, want)
            for path in rel.rglob('*'):
                mirror = dest / path.relative_to(rel)
                if path.is_symlink():
                    self.assertEqual(os.readlink(mirror), os.readlink(path))
                elif path.is_file():
                    self.assertEqual(mirror.read_bytes(), path.read_bytes(), mirror)  # bwrap digest intact
                    mode = mirror.stat().st_mode
                    self.assertEqual(mode & 0o022, 0, mirror)
                    self.assertEqual(mode & 0o004, 0o004, mirror)
                    self.assertEqual(mode & 0o111 != 0, path.stat().st_mode & 0o111 != 0, mirror)
            self.assertEqual(os.readlink(root / 'bin/codex'), '../runtime/codex/codex')
            self.assertTrue((root / 'bin/codex').resolve().samefile(dest / 'bin/codex'))
            self.assertFalse((dest / 'codex-old-helper').exists())
            self.assertEqual([p.name for p in (root / 'runtime').iterdir()], ['codex'])  # no staging left

            # Rerun after an upgrade: replaced in place, still one tree.
            write(rel / 'bin/codex', ELF + b'main2', 0o755)
            self.run_copy(root, 'codex', link)
            self.assertEqual((dest / 'bin/codex').read_bytes(), ELF + b'main2')
            self.assertEqual([p.name for p in (root / 'runtime').iterdir()], ['codex'])

    def test_codex_release_without_root_link(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            rel, link = self.release(tmp)
            (rel / 'codex').unlink()
            link.unlink()
            link.symlink_to(rel / 'bin/codex')
            root = tmp / 'opt'
            (root / 'bin').mkdir(parents=True)
            self.run_copy(root, 'codex', link)
            self.assertEqual(os.readlink(root / 'runtime/codex/codex'), 'bin/codex')

    def test_codex_release_refuses_escaping_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            rel, link = self.release(tmp)
            write(tmp / 'home/.codex/auth.json', b'{"secret":1}', 0o600)
            (rel / 'codex-resources/auth.json').symlink_to(tmp / 'home/.codex/auth.json')
            root = tmp / 'opt'
            (root / 'bin').mkdir(parents=True)
            err = self.run_copy(root, 'codex', link, ok=False)
            self.assertIn('leaves', err)
            self.assertFalse((root / 'runtime/codex').exists())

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
