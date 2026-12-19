"""Linux M0 integration checks. Uses only private disposable data."""
import errno
import hashlib
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

from manifest import differences, encode, publish, scan, verify


OPTIONS = ['rsync', '-rlptog', '--numeric-ids', '--checksum', '--modify-window=-1',
           '--one-file-system', '--timeout=15', '--info=progress2', '--stats']
ENV = {'PATH': os.environ['PATH'], 'LC_ALL': 'C'}


def fixture(source):
    source.mkdir()
    (source / '空目录').mkdir()
    (source / 'docs').mkdir()
    (source / 'docs' / '合同 01.pdf').write_bytes(b'original')
    (source / 'docs' / '合同 01.pdf').chmod(0o640)
    (source / 'inside').symlink_to('docs/合同 01.pdf')
    (source / 'outside').symlink_to('../private')
    (source.parent / 'private').write_bytes(b'not in scope')
    for name in ('unchanged', 'change-mode', 'gone', 'rename-me', 'read-only',
                 'line\nbreak', '-leading-option', os.fsdecode(b'raw-\xff')):
        (source / name).write_bytes(os.fsencode(name))
    (source / 'read-only').chmod(0o444)
    (source / 'change-mode').chmod(0o644)
    (source / 'zero').touch()
    stamp = 1700000000123456789
    for path in source.rglob('*'):
        os.utime(path, ns=(stamp, stamp), follow_symlinks=False)


def replace_content(path):
    before = path.stat()
    path.write_bytes(b'modified')
    os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))


def progress(stdout):
    """Recognize both byte and human-readable sizes. Percent is only a hint."""
    rows = []
    for line in stdout.splitlines():
        match = re.match(rb'^\s*([\d,.]+[kKMGTPEiB]*)\s+(\d{1,3})%\s+', line)
        if match and int(match[2]) <= 100:
            rows.append((match[1].decode(), int(match[2])))
    return rows


def run_copy(source, target, *options):
    subprocess.run(OPTIONS + list(options) + ['--', str(source) + '/', str(target) + '/'],
                   env=ENV, capture_output=True, check=True, timeout=30)


class LinuxChecks(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory(prefix='m0-fixture-', dir=Path.cwd())
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        self.source = self.root / 'source'
        fixture(self.source)
        self.versions = self.root / 'versions'
        self.versions.mkdir()
        self.remote = self.root / 'other-pool'
        self.remote.mkdir()
        # rsync invokes this as its remote shell. No eval or network connection.
        self.wrapper = self.root / 'local-transport'
        self.wrapper.write_text(
            '#!/bin/sh\n'
            'test "$1" = fixture || exit 80\n'
            'shift\n'
            'export SSH_ORIGINAL_COMMAND="$*"\n'
            'echo invoked >> "$M0_TRACE"\n'
            'exec rrsync -ro "$M0_ROOT"\n')
        self.wrapper.chmod(0o700)
        self.trace = self.root / 'trace'
        self.env = dict(ENV, M0_ROOT=str(self.source), M0_TRACE=str(self.trace))

    def command(self, src, dst, *flags):
        return OPTIONS + ['-e', './local-transport', *flags, '--', src, dst]

    def invoke(self, src, dst, *flags):
        return subprocess.run(self.command(src, dst, *flags), cwd=self.root, env=self.env,
                              timeout=30, capture_output=True)

    def pull(self, name, basis=None):
        work = self.root / ('work-' + name)
        work.mkdir()
        flags = ['--fake-super']
        if basis:
            flags.append('--link-dest=' + str(basis / 'tree'))
        result = self.invoke('fixture:./', str(work / 'tree') + '/', *flags)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(progress(result.stdout), result.stdout[-1000:])
        return work

    def backup(self, name, basis=None):
        expected = scan(self.source)
        work = self.pull(name, basis)
        version = self.versions / name
        self.assertEqual(publish(work, version, expected), {})
        self.assertEqual(verify(version), expected)
        return version

    def test_read_only_scope_and_roundtrip(self):
        expected = scan(self.source)
        version = self.backup('one')
        self.assertEqual(verify(version)[b'outside']['kind'], 'link')
        self.assertNotIn(b'private', expected)
        blocked = self.invoke('fixture:../private', 'attempted-read')
        self.assertNotEqual(blocked.returncode, 0)
        self.assertIn(b'..', blocked.stderr)
        self.assertFalse((self.root / 'attempted-read').exists())
        denied = self.invoke('private', 'fixture:./uploaded')
        self.assertNotEqual(denied.returncode, 0)
        self.assertIn(b'read-only', denied.stderr)
        self.assertEqual(scan(self.source), expected)
        # Only restore the safe subtree. External links remain inert in the repository.
        restored = self.root / 'restored'
        run_copy(version / 'tree' / 'docs', restored)
        self.assertEqual(scan(restored), scan(self.source / 'docs'))
        self.assertFalse((restored / '合同 01.pdf').samefile(version / 'tree/docs/合同 01.pdf'))

    def test_fake_super_synthetic_ids(self):
        file = self.source / 'change-mode'
        key = 'user.rsync.%stat'
        value = b'100640 0,0 12345:23456'
        os.setxattr(file, key, value)
        # Only this synthetic fixture tells the sender to interpret fake-super metadata.
        result = self.invoke('fixture:./', 'synthetic/', '--fake-super', '-M--fake-super')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(os.getxattr(self.root / 'synthetic/change-mode', key), value)
        attrs = scan(self.root / 'synthetic', repository=True)[b'change-mode']
        self.assertEqual((attrs['mode'], attrs['uid'], attrs['gid']), (0o640, 12345, 23456))

    def test_real_numeric_owner(self):
        file = self.source / 'change-mode'
        try:
            os.chown(file, 12345, 23456)
        except OSError as exc:
            if exc.errno in (errno.EPERM, errno.EINVAL, errno.EACCES):
                self.skipTest('Real UID/GID mapping unavailable')
            raise
        file.chmod(0o644)
        work = self.pull('owners')
        self.assertEqual(scan(work / 'tree', repository=True), scan(self.source))
        restored = self.root / 'restored'
        # On a local copy --fake-super applies to the sender only with -M--super.
        run_copy(work / 'tree', restored, '--fake-super', '-M--super')
        self.assertEqual(differences(scan(self.source), scan(restored)), {})

    def test_signed_source_identity(self):
        version = self.backup('signed')
        key = self.root / 'signing-key'
        trusted = self.root / 'trusted'
        subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', key],
                       env=ENV, check=True, timeout=5)
        trusted.write_text('origin ' + key.with_suffix('.pub').read_text())
        digest = hashlib.sha256(encode(verify(version))).hexdigest()
        identity = ('v1/job1/signed/' + digest).encode('ascii')
        namespace = ['-n', 'alink-m0-manifest']
        signed = subprocess.run(['ssh-keygen', '-Y', 'sign', '-f', key, *namespace],
                                input=identity, capture_output=True, check=True, env=ENV, timeout=5)
        signature = self.remote / 'origin.sig'
        signature.write_bytes(signed.stdout)
        key.unlink()
        shutil.rmtree(self.versions)

        def valid(message):
            result = subprocess.run(['ssh-keygen', '-Y', 'verify', '-f', trusted,
                                     '-I', 'origin', '-s', signature, *namespace],
                                    input=message, capture_output=True, env=ENV, timeout=5)
            return result.returncode == 0

        self.assertTrue(valid(identity))
        self.assertFalse(valid(identity.replace(b'job1', b'job2')))
        self.assertFalse(valid(identity.replace(b'signed', b'other')))
        self.assertFalse(valid(identity[:-1] + b'x'))

    def test_increments_and_rebuild(self):
        first = self.backup('first')
        old = verify(first)
        (self.source / 'gone').unlink()
        (self.source / 'rename-me').rename(self.source / 'renamed')
        (self.source / 'new').write_bytes(b'new')
        (self.source / 'change-mode').chmod(0o600)
        replace_content(self.source / 'docs/合同 01.pdf')
        second = self.backup('second', first)
        (self.source / 'new').write_bytes(b'newer')
        third = self.backup('third', second)
        for item in ('unchanged', 'read-only'):
            self.assertTrue((first / 'tree' / item).samefile(third / 'tree' / item))
        for item in ('change-mode', 'docs/合同 01.pdf'):
            self.assertFalse((first / 'tree' / item).samefile(second / 'tree' / item))
        self.assertEqual(old, verify(first))
        self.assertEqual(encode(scan(second / 'tree', repository=True)), (second / 'manifest.jsonl').read_bytes())
        shutil.rmtree(first)
        self.assertEqual(verify(third), scan(self.source))
        verify(second)

    def test_interruption_and_no_space(self):
        first = self.backup('first')
        (self.source / 'slow').write_bytes(os.urandom(2**20))
        work = self.root / 'work-interrupted'
        work.mkdir()
        cmd = self.command('fixture:./', 'work-interrupted/tree/', '--bwlimit=64')
        with subprocess.Popen(cmd, cwd=self.root, env=self.env, start_new_session=True,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as child:
            try:
                deadline = time.monotonic() + 8
                while not list(work.glob('tree/.slow.*')):
                    self.assertIsNone(child.poll(), 'rsync exited before interruption')
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.025)
            finally:
                if child.poll() is None:
                    os.killpg(child.pid, signal.SIGTERM)
                try:
                    child.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    os.killpg(child.pid, signal.SIGKILL)
                    child.wait()
            self.assertNotEqual(child.returncode, 0)
        self.assertIn('slow', differences(scan(self.source), scan(work / 'tree')))
        self.assertTrue(publish(work, self.versions / 'partial', scan(self.source)))
        (self.source / 'slow').unlink()
        complete = self.pull('space', first)
        with patch.object(Path, 'write_bytes', side_effect=OSError(errno.ENOSPC, 'disk full')):
            with self.assertRaises(OSError) as error:
                publish(complete, self.versions / 'full', scan(self.source))
        self.assertEqual(error.exception.errno, errno.ENOSPC)
        self.assertEqual(list(self.versions.iterdir()), [first])
        self.assertEqual(verify(first), scan(self.source))

    def test_replica_pinned_and_independent(self):
        first = self.backup('first')
        baseline = verify(first)
        replace_content(self.source / 'docs/合同 01.pdf')
        self.backup('second', first)
        self.source.rename(self.root / 'unavailable')
        trace = self.trace.read_bytes()
        target = self.remote / 'copy-one'
        for problem in ('sha256', 'mode', 'uid', 'gid', 'missing', 'extra',
                        'mtime_ns', 'link_b64', None):
            with self.subTest(problem=problem):
                work = self.root / ('replicate-' + str(problem))
                work.mkdir()
                tree = work / 'tree'
                run_copy(first / 'tree', tree, '--fake-super', '-M--fake-super')
                sample = tree / 'docs/合同 01.pdf'
                if problem == 'sha256':
                    replace_content(sample)
                elif problem == 'mode':
                    sample.chmod(0o600)
                elif problem in ('uid', 'gid'):
                    uid, gid = sample.stat().st_uid, sample.stat().st_gid
                    if problem == 'uid':
                        uid += 1
                    else:
                        gid += 1
                    os.setxattr(sample, 'user.rsync.%stat', f'100640 0,0 {uid}:{gid}'.encode())
                elif problem == 'missing':
                    sample.unlink()
                elif problem == 'extra':
                    sample = tree / 'unexpected'
                    sample.touch()
                elif problem == 'mtime_ns':
                    os.utime(sample, ns=(0, 0))
                elif problem == 'link_b64':
                    sample = tree / 'inside'
                    if sample.is_symlink():
                        sample.unlink()
                        sample.symlink_to('zero')
                    else:
                        sample.write_bytes(b'zero')
                changes = publish(work, target, baseline)
                if problem:
                    self.assertIn(problem, changes[str(sample.relative_to(tree))])
                    self.assertFalse(target.exists())
                else:
                    self.assertEqual(changes, {})
        self.assertEqual(self.trace.read_bytes(), trace)
        self.assertFalse((target / 'tree/unchanged').samefile(first / 'tree/unchanged'))
        shutil.rmtree(self.versions)
        self.assertEqual(verify(target), baseline)
        restored = self.root / 'restore'
        run_copy(target / 'tree/docs', restored)
        self.assertEqual((restored / '合同 01.pdf').read_bytes(), b'original')
        (target / 'manifest.jsonl').write_bytes(b'corrupted')
        with self.assertRaisesRegex(ValueError, 'Manifest digest'):
            verify(target)


if __name__ == '__main__':
    unittest.main(verbosity=2)
