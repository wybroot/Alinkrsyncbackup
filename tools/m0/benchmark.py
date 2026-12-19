"""Local rsync capacity experiment using only disposable fixtures."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import resource
import subprocess
import tempfile
import time

MIB = 1024**2


def measure(label, action):
    start = time.monotonic()
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    result = action()
    after = resource.getrusage(resource.RUSAGE_CHILDREN)
    print(json.dumps({
        "stage": label, "seconds": round(time.monotonic() - start, 3),
        "child_max_rss_kib_to_date": after.ru_maxrss,
        "child_input_blocks": after.ru_inblock - before.ru_inblock,
        "child_output_blocks": after.ru_oublock - before.ru_oublock,
    }), flush=True)
    return result


def populate(root, count, large_mib):
    root.mkdir()
    for i in range(count):
        folder = root / str(i // 1000)
        if i % 1000 == 0:
            folder.mkdir()
        (folder / str(i)).write_bytes(i.to_bytes(8, 'big') * 16)
    with (root / 'large').open('wb') as stream:
        for _ in range(large_mib):
            stream.write(os.urandom(MIB))


def copy(root, target, basis=None):
    args = ['rsync', '-rlptog', '--numeric-ids', '--modify-window=-1',
            '--checksum', '--stats']
    if basis:
        args.append('--link-dest=' + str(basis))
    result = subprocess.run(args + ['--', str(root) + '/', str(target) + '/'],
                            env={"PATH": os.environ["PATH"], "LC_ALL": "C"},
                            text=True, capture_output=True)
    if result.returncode:
        raise RuntimeError(result.stderr)
    for line in result.stdout.splitlines():
        if line.startswith(('Total transferred file size:', 'Number of regular files transferred:')):
            print(line, flush=True)


def readback(root):
    digest = hashlib.sha256()
    for folder, dirs, files in os.walk(root, onerror=raise_error):
        dirs.sort()
        for name in sorted(files):
            path = Path(folder) / name
            with path.open('rb') as stream:
                digest.update(os.fsencode(path.relative_to(root)) + b'\0')
                digest.update(hashlib.file_digest(stream, 'sha256').digest())
    return digest.digest()


def raise_error(error):
    raise error


def run(root, count, large_mib):
    volume = os.statvfs(root)
    # Keep room for the original, two complete versions and filesystem overhead.
    required = 3 * (large_mib * MIB + count * max(4096, volume.f_frsize)) + 512 * MIB
    if volume.f_bavail * volume.f_frsize < required or volume.f_favail < count * 3 + 1024:
        raise SystemExit(f"Insufficient space or inodes. Reserve {required / 1024**3:.2f} GiB.")
    print(json.dumps({"small_files": count, "small_bytes": 128, "large_mib": large_mib,
                      "cache": "uncontrolled", "transport": "local"}), flush=True)
    source, first, second = root / 'source', root / 'first', root / 'second'
    measure('populate', lambda: populate(source, count, large_mib))
    measure('initial', lambda: copy(source, first))
    original = measure('read_source', lambda: readback(source))
    if original != measure('read_first', lambda: readback(first)):
        raise RuntimeError("Initial readback mismatch")
    large = source / 'large'
    previous = large.stat()
    with large.open('r+b') as stream:
        byte = stream.read(1)[0]
        stream.seek(0)
        stream.write(bytes([byte ^ 1]))
    os.utime(large, ns=(previous.st_atime_ns, previous.st_mtime_ns))
    measure('incremental', lambda: copy(source, second, first))
    expected = measure('read_modified_source', lambda: readback(source))
    if expected == original or expected != measure('read_second', lambda: readback(second)):
        raise RuntimeError("Modified file not captured")
    if original != measure('reread_first', lambda: readback(first)):
        raise RuntimeError("Old version was changed")
    shared = sum((first / str(i // 1000) / str(i)).samefile(second / str(i // 1000) / str(i))
                 for i in range(count))
    if shared != count or (first / 'large').samefile(second / 'large'):
        raise RuntimeError("Unexpected hard link reuse")
    print(json.dumps({"verified": True, "shared_small_files": shared,
                      "new_large_allocated_bytes": (second / 'large').stat().st_blocks * 512,
                      "consumed_inodes": volume.f_ffree - os.statvfs(root).f_ffree}))


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--files', type=int, default=1000)
    parser.add_argument('--large-mib', type=int, default=32)
    parser.add_argument('--work-dir', type=Path, default=Path.cwd())
    options = parser.parse_args()
    if options.files < 0 or options.large_mib < 1:
        parser.error("Use a non-negative file count and at least 1 MiB")
    with tempfile.TemporaryDirectory(prefix='m0-bench-', dir=options.work_dir.resolve()) as tmp:
        run(Path(tmp), options.files, options.large_mib)
