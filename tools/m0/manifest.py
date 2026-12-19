"""Canonical logical records for fixed M0 fixtures. No symlink traversal."""
import base64
import errno
import hashlib
import json
import os
import re
import stat


def b64(raw):
    return base64.b64encode(raw).decode('ascii')


def logical_stat(path, info):
    try:
        raw = os.getxattr(path, 'user.rsync.%stat', follow_symlinks=False)
    except OSError as exc:
        if exc.errno == errno.ENODATA:
            return info.st_mode, info.st_uid, info.st_gid
        raise
    match = re.fullmatch(rb'([0-7]+) 0,0 (\d+):(\d+)', raw)
    if not match:
        raise ValueError(f'Invalid fake-super metadata: {path!r}')
    mode = int(match[1], 8)
    if stat.S_IFMT(mode) != stat.S_IFMT(info.st_mode) and not (
            stat.S_ISREG(info.st_mode) and stat.S_ISLNK(mode)):
        raise ValueError(f'Conflicting file type: {path!r}')
    return mode, int(match[2]), int(match[3])


def describe(path, repository):
    info = path.lstat()
    mode, uid, gid = (logical_stat(path, info) if repository else
                      (info.st_mode, info.st_uid, info.st_gid))
    record = dict(kind=None, size=None, mtime_ns=info.st_mtime_ns,
                  mode=stat.S_IMODE(mode), uid=uid, gid=gid,
                  sha256=None, link_b64=None)
    if stat.S_ISREG(mode):
        with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), 'rb') as stream:
            record.update(kind='file', size=info.st_size,
                          sha256=hashlib.file_digest(stream, 'sha256').hexdigest())
    elif stat.S_ISDIR(mode):
        record['kind'] = 'directory'
    elif stat.S_ISLNK(mode):
        if stat.S_ISLNK(info.st_mode):
            target = os.readlink(os.fsencode(path))
        else:
            with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), 'rb') as stream:
                target = stream.read(4097)
            if not target or len(target) > 4096 or b'\0' in target:
                raise ValueError('Invalid link text')
        record.update(kind='link', link_b64=b64(target))
    else:
        raise ValueError(f'Unsupported file type: {path!r}')
    return record


def scan(tree, *, repository=False):
    if not stat.S_ISDIR(tree.lstat().st_mode):
        raise ValueError('Expected a directory')
    entries = {}

    def visit(folder):
        for child in folder.iterdir():
            relative = os.fsencode(child.relative_to(tree))
            item = describe(child, repository)
            entries[relative] = item
            if item['kind'] == 'directory':
                visit(child)

    visit(tree)
    return entries


def encode(entries):
    return b''.join(
        (json.dumps({'path_b64': b64(name), **entries[name]},
                    separators=(',', ':'), sort_keys=True) + '\n').encode('ascii')
        for name in sorted(entries)
    )


def differences(expected, actual):
    result = {}
    for name in sorted(expected.keys() | actual.keys()):
        if name not in expected:
            fields = ['extra']
        elif name not in actual:
            fields = ['missing']
        else:
            fields = [key for key in expected[name] if expected[name][key] != actual[name][key]]
        if fields:
            result[os.fsdecode(name)] = fields
    return result


def publish(work, destination, expected):
    """Publish a unique test version only after an independent full readback."""
    if os.path.lexists(destination):
        raise FileExistsError(destination)
    observed = scan(work / 'tree', repository=True)
    changes = differences(expected, observed)
    if changes:
        return changes
    payload = encode(observed)
    (work / 'manifest.jsonl').write_bytes(payload)
    (work / 'sha256').write_text(hashlib.sha256(payload).hexdigest(), encoding='ascii')
    work.rename(destination)
    return {}


def verify(version):
    payload = (version / 'manifest.jsonl').read_bytes()
    if hashlib.sha256(payload).hexdigest() != (version / 'sha256').read_text(encoding='ascii'):
        raise ValueError('Manifest digest mismatch')
    records = {}
    for line in payload.splitlines():
        row = json.loads(line)
        key = base64.b64decode(row.pop('path_b64'), validate=True)
        if key in records:
            raise ValueError('Duplicate manifest entry')
        records[key] = row
    if encode(records) != payload or differences(records, scan(version / 'tree', repository=True)):
        raise ValueError('Version differs from manifest')
    return records
