"""Package the locally built Linux preview without any operator configuration."""
import hashlib
import io
from pathlib import Path
import platform
import subprocess
import tarfile

root = Path(__file__).resolve().parents[1]
binary = root / "bin" / "alinkbackup"
if platform.system() != "Linux" or platform.machine() != "x86_64":
    raise SystemExit("This preview package targets Linux AMD64.")
version = "v1.0.0-rc.2"
if subprocess.check_output([binary, "version"], text=True).split()[:2] != ["AlinkRsyncBackup", version]:
    raise SystemExit("Rebuild bin/alinkbackup first.")
helper = binary.parent / "alinkwindows-linux-amd64"
windows = binary.parent / "alinkwindows.exe"
if "M7-preview" not in subprocess.check_output([helper, "version"], text=True):
    raise SystemExit("Rebuild the Linux Windows-batch helper first.")
pe = windows.read_bytes()
offset = int.from_bytes(pe[60:64], "little")
if pe[:2] != b"MZ" or pe[offset:offset+6] != b"PE\0\0\x64\x86" or b"M7-preview" not in pe:
    raise SystemExit("Rebuild bin/alinkwindows.exe for Windows x64 first.")
windows.with_suffix(".exe.sha256").write_text(f"{hashlib.sha256(pe).hexdigest()}  {windows.name}\n")
package = binary.parent / f"alinkbackup-{version}-linux-amd64.tar.gz"
with tarfile.open(package, "w:gz") as archive:
    archive.add(binary, "alinkbackup")
    for path in (helper, windows, windows.with_suffix(".exe.sha256")):
        archive.add(path, path.name)
    for name in ("alinkbackup.service", "check_trial.py", "check_restore_size.py", "check_upgrade.py", "check_install.py", "verify_audit.py",
                 "profiles.example.json", "sources.example.json", "destinations.example.json", "agent.example.json",
                 "database.example.json", "check_database.py",
                 "windows.example.json", "check_windows.py",
                 "vm.example.json", "check_vm.py", "check_reliability.py",
                 "notifications.example.json", "check_notifications.py",
                 "targets.example.json", "check_pools.py", "setup.py", "check_setup.py", "check_recovery.py"):
        archive.add(root / "deploy" / name, name)
    # Only explicitly listed public files belong in a distributable archive.
    for name in ("LICENSE", "LICENSE-Go", "LICENSE-SFTP", "assets/console.png"):
        archive.add(root / name, name, recursive=False)
    # The package keeps example configurations at its root.
    readme = (root / "README.md").read_text(encoding="utf-8")
    content = readme.replace("](deploy/", "](").encode("utf-8")
    info = archive.gettarinfo(str(root / "README.md"), "README.md")
    info.size = len(content)
    archive.addfile(info, io.BytesIO(content))
checksum = hashlib.sha256(package.read_bytes()).hexdigest()
package.with_suffix(".gz.sha256").write_text(f"{checksum}  {package.name}\n")
print(package, checksum)
