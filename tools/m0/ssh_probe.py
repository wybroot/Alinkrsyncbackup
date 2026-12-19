"""Test an ephemeral loopback-only SSH endpoint. Never modify system SSH files."""
import argparse
from contextlib import contextmanager
import os
from pathlib import Path
import pwd
import shutil
import socket
import subprocess
import tempfile
import time

from manifest import differences, scan
from validate import ENV, OPTIONS, fixture


def run(*args, check=True):
    proc = subprocess.run(args, env=ENV, text=True, capture_output=True, timeout=20)
    if check and proc.returncode:
        raise RuntimeError(proc.stderr.strip() or f'{args[0]} exited {proc.returncode}')
    return proc


def new_key(path):
    run('ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', path)
    return ' '.join(path.with_suffix('.pub').read_text().split()[:2])


def prepare(root, port):
    source = root / 'source'
    fixture(source)
    sshd, rrsync = shutil.which('sshd'), shutil.which('rrsync')
    if not sshd or not rrsync:
        raise RuntimeError('sshd and rrsync must be on PATH')
    username = pwd.getpwuid(os.getuid()).pw_name
    host_key = new_key(root / 'host')
    client_key = new_key(root / 'client')
    wrong_key = new_key(root / 'wrong')
    (root / 'authorized_keys').write_text(
        f'restrict,command="{rrsync} -ro {source}" {client_key}\n')
    (root / 'authorized_keys').chmod(0o600)
    (root / 'server.conf').write_text(f"""ListenAddress 127.0.0.1
Port {port}
HostKey {root}/host
PidFile {root}/pid
AuthorizedKeysFile {root}/authorized_keys
AllowUsers {username}
PermitRootLogin forced-commands-only
AuthenticationMethods publickey
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
DisableForwarding yes
PermitTTY no
PermitUserRC no
""")
    (root / 'client.conf').write_text(f"""Host fixture
  HostName 127.0.0.1
  Port {port}
  User {username}
  IdentityFile {root}/client
  IdentitiesOnly yes
  IdentityAgent none
  BatchMode yes
  HostKeyAlias m0-fixture
  UserKnownHostsFile {root}/known_hosts
  GlobalKnownHostsFile /dev/null
  StrictHostKeyChecking yes
  UpdateHostKeys no
  CheckHostIP no
  ConnectTimeout 3
  ClearAllForwardings yes
""")
    known = root / 'known_hosts'
    known.write_text('m0-fixture ' + host_key + '\n')
    run(sshd, '-t', '-f', root / 'server.conf')
    client = run('ssh', '-G', '-F', root / 'client.conf', 'fixture').stdout.splitlines()
    if not {'stricthostkeychecking true', 'batchmode yes', 'identitiesonly yes',
            'hostname 127.0.0.1', 'hostkeyalias m0-fixture'} <= set(client):
        raise RuntimeError('Unexpected effective SSH configuration')
    entry = run('ssh-keygen', '-F', 'm0-fixture', '-f', known).stdout
    if host_key not in entry or wrong_key in entry:
        raise RuntimeError('Unexpected pin')
    print('PASS  offline OpenSSH configuration and known_hosts lookup', flush=True)
    return sshd, wrong_key


@contextmanager
def server(sshd, root, port):
    with subprocess.Popen([sshd, '-D', '-e', '-f', root / 'server.conf'],
                          env=ENV, stderr=subprocess.PIPE, text=True) as child:
        try:
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                if child.poll() is not None:
                    raise RuntimeError(child.stderr.read())
                try:
                    with socket.create_connection(('127.0.0.1', port), timeout=0.5):
                        break
                except ConnectionRefusedError:
                    time.sleep(0.05)
            else:
                raise RuntimeError('Test sshd did not start')
            yield
        finally:
            child.terminate()
            try:
                child.wait(timeout=3)
            except subprocess.TimeoutExpired:
                child.kill()


def main(live):
    with tempfile.TemporaryDirectory(prefix='alink-m0-', dir='/tmp') as tmp:
        root = Path(tmp)
        port = 22222
        if live:
            try:
                with socket.socket() as sock:
                    sock.bind(('127.0.0.1', 0))
                    port = sock.getsockname()[1]
            except PermissionError as error:
                raise SystemExit('BLOCKED  loopback socket unavailable. No SSH handshake performed.') from error
        sshd, wrong_key = prepare(root, port)
        if not live:
            print('SKIP  SSH handshake and key rotation (use --loopback on an isolated Linux host)')
            return
        with server(sshd, root, port):
            cmd = OPTIONS + ['--fake-super', '-e', f'ssh -F {root}/client.conf', '--']
            expected = scan(root / 'source')
            run(*cmd, 'fixture:./', str(root / 'copy') + '/')
            if differences(expected, scan(root / 'copy', repository=True)):
                raise RuntimeError('SSH pull did not match source')
            denied = run(*cmd, root / 'private', 'fixture:./uploaded', check=False)
            if not denied.returncode or 'read-only' not in denied.stderr or scan(root / 'source') != expected:
                raise RuntimeError('Expected read-only denial')
            (root / 'known_hosts').write_text('m0-fixture ' + wrong_key + '\n')
            mismatch = run(*cmd, 'fixture:./', root / 'blocked', check=False)
            if not mismatch.returncode or 'Host key verification failed' not in mismatch.stderr:
                raise RuntimeError('Expected host key mismatch')
            print('PASS  live SSH, restricted pull, write denial and host key mismatch')


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--loopback', action='store_true', help='start an isolated temporary sshd')
    main(parser.parse_args().loopback)
