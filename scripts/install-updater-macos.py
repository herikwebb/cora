#!/usr/bin/python3 -I
"""Install the verified CORA updater and register a per-user macOS LaunchAgent."""
import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import tempfile

LABEL = "com.github.herikwebb.cora-update"
HOME = Path.home()
UPDATER = HOME / ".local/bin/cora-update"
PLIST = HOME / "Library/LaunchAgents" / (LABEL + ".plist")
LOG = HOME / "Library/Logs/cora-update.log"


def configuration():
    return {
        "Label": LABEL,
        "ProgramArguments": [str(UPDATER), "update"],
        "EnvironmentVariables": {"PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"},
        "RunAtLoad": True,
        "StartCalendarInterval": {"Hour": 8, "Minute": 30},
        "StandardOutPath": str(LOG),
        "StandardErrorPath": str(LOG),
    }


def main():
    if sys.platform != "darwin" or os.getuid() == 0:
        sys.exit("Run as your regular macOS user.")
    os.umask(0o077)
    config = configuration()
    env = dict(os.environ, **config["EnvironmentVariables"])
    if not shutil.which("gh", path=env["PATH"]):
        sys.exit("Install GitHub CLI in a standard Homebrew location first.")
    if PLIST.is_symlink() or UPDATER.is_symlink():
        sys.exit("Refusing to overwrite a symlink.")
    if PLIST.exists() and plistlib.loads(PLIST.read_bytes()).get("ProgramArguments") != config["ProgramArguments"]:
        sys.exit(f"Unexpected existing agent at {PLIST}")
    UPDATER.parent.mkdir(parents=True, exist_ok=True)
    PLIST.parent.mkdir(parents=True, exist_ok=True)
    LOG.parent.mkdir(parents=True, exist_ok=True)
    domain = f"gui/{os.getuid()}"
    with tempfile.TemporaryDirectory(dir=UPDATER.parent) as directory:
        staged = Path(directory) / "cora-update"
        shutil.copyfile(Path(__file__).with_name("cora-update"), staged)
        staged.chmod(0o755)
        if UPDATER.exists() and not PLIST.exists() and UPDATER.read_bytes() != staged.read_bytes():
            sys.exit(f"Refusing to overwrite an unrelated file at {UPDATER}")
        subprocess.run([str(staged), "install"], env=env, check=True)
        staged.replace(UPDATER)
    if subprocess.run(["launchctl", "print", f"{domain}/{LABEL}"],
                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
        subprocess.run(["launchctl", "bootout", f"{domain}/{LABEL}"], check=True)
    PLIST.write_bytes(plistlib.dumps(config))
    subprocess.run(["launchctl", "bootstrap", domain, str(PLIST)], check=True)
    print(f"Enabled {LABEL} at login and daily at 08:30 local time. Log: {LOG}")


if __name__ == "__main__":
    main()
