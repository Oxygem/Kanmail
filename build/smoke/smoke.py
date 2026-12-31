#!/usr/bin/env python3
"""Launch a built Kanmail against a fake mail server and check the board loads.

Usage: smoke.py <executable> <mailserver> <output dir> [--previous <executable>]

<mailserver> is the built build/smoke/mailserver. With --previous, that older
build is run first on the same profile, to check the new one upgrades its data.

The output dir gets screenshot.png and kanmail.log. Exits non-zero if the app
quits, never shows every column's emails or logs a frontend error.

Meant for CI runners: it trusts a throwaway CA system wide (macOS and Windows)
and takes a screenshot of the whole screen.
"""

import argparse
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

PROFILE = "smoke"
APP_DIR = f"com.oxygem.kanmail-{PROFILE}"
# Must match build/smoke/mailserver
ACCOUNT_USERNAME = "smoke@example.com"
ACCOUNT_PASSWORD = "smoke"
# Column -> number of emails in it
COLUMNS = {"inbox": 6, "Todo": 4, "Done": 5}

FRONTEND_ERROR = "Frontend error"
LOADED_TIMEOUT = 90
SETTLE_TIME = 10
# Older builds don't log what they've loaded, so they just get this long to sync
PREVIOUS_RUN_TIME = 45


def config_dir(env):
    if sys.platform == "win32":
        return Path(env["APPDATA"]) / APP_DIR
    if sys.platform == "darwin":
        return Path(env["HOME"]) / "Library" / "Application Support" / APP_DIR
    return Path(env["XDG_CONFIG_HOME"]) / APP_DIR


def settings(port):
    server = {"host": "localhost", "username": ACCOUNT_USERNAME, "password": ACCOUNT_PASSWORD, "ssl": True}
    folders = ["inbox", "sent", "drafts", "archive", "trash", "junk", "flagged", "important"]
    return {
        "accounts": [
            {
                "name": "Smoke",
                "imapSettings": {**server, "port": port},
                # Nothing sends, so nothing listens here
                "smtpSettings": {**server, "port": 1},
                "folders": {name: "INBOX" if name == "inbox" else name.title() for name in folders},
            }
        ],
        "columnGroups": [{"name": "Default", "columns": list(COLUMNS)}],
        # Keep CI launches out of analytics
        "system": {"shareAnalytics": False, "hideDefaultMailAppPrompt": True},
    }


def trust(ca):
    if sys.platform == "darwin":
        command = ["sudo", "security", "add-trusted-cert", "-d", "-r", "trustRoot"]
        subprocess.run([*command, "-k", "/Library/Keychains/System.keychain", str(ca)], check=True, timeout=60)
    elif sys.platform == "win32":
        subprocess.run(["certutil", "-addstore", "-f", "Root", str(ca)], check=True, timeout=60)
    # Linux: the app is pointed at it with SSL_CERT_FILE


def screenshot(path):
    if sys.platform == "win32":
        script = (
            "Add-Type -AssemblyName System.Windows.Forms,System.Drawing;"
            "$b = [System.Windows.Forms.SystemInformation]::VirtualScreen;"
            "$i = New-Object System.Drawing.Bitmap $b.Width, $b.Height;"
            "[System.Drawing.Graphics]::FromImage($i).CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size);"
            f"$i.Save('{path}')"
        )
        command = ["powershell", "-NoProfile", "-Command", script]
    elif sys.platform == "darwin":
        command = ["screencapture", "-x", str(path)]
    else:
        command = ["import", "-window", "root", str(path)]
    subprocess.run(command, check=True, timeout=30)


def read_logs(tmp):
    return "".join(p.read_text(errors="replace") for p in tmp.glob("kanmail*") if p.is_file())


def missing_columns(logs):
    """Columns whose latest logged thread count isn't what the server holds"""
    counts = {}
    for line in logs.splitlines():
        if '"Column loaded"' in line:
            entry = json.loads(line)
            counts[entry["folder"]] = entry["threads"]
    return {name: counts.get(name, 0) for name, expected in COLUMNS.items() if counts.get(name) != expected}


def launch(executable, env, tmp, output):
    tmp.mkdir()
    env = dict(env, TMPDIR=str(tmp), TMP=str(tmp), TEMP=str(tmp))
    return subprocess.Popen(
        [str(executable)], env=env, stdout=output, stderr=subprocess.STDOUT, start_new_session=True
    )


def stop(process):
    if sys.platform == "win32":
        # The webview runs in child processes, which would keep the profile locked
        subprocess.run(["taskkill", "/T", "/F", "/PID", str(process.pid)], check=False)
    else:
        # An AppImage runs the app as a child, which would outlive its launcher
        # and take over the next launch
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
    process.wait()


def run_previous(executable, env, work, out):
    with open(out / "previous-output.log", "wb") as output:
        process = launch(executable, env, work / "previous", output)
        try:
            time.sleep(PREVIOUS_RUN_TIME)
            if process.poll() is not None:
                return f"previous version exited with code {process.returncode}"
        finally:
            stop(process)
            logs = read_logs(work / "previous")
            (out / "previous-kanmail.log").write_text(logs)
    return None


def run(executable, env, work, out):
    failure = None
    with open(out / "output.log", "wb") as output:
        process = launch(executable, env, work / "new", output)
        try:
            deadline = time.monotonic() + LOADED_TIMEOUT
            while missing := missing_columns(read_logs(work / "new")):
                if process.poll() is not None:
                    failure = f"app exited with code {process.returncode} before the board loaded"
                    break
                if time.monotonic() > deadline:
                    failure = f"board did not load within {LOADED_TIMEOUT}s, columns showed {missing}"
                    break
                time.sleep(1)

            if not failure:
                time.sleep(SETTLE_TIME)
                if process.poll() is not None:
                    failure = f"app exited with code {process.returncode} after the board loaded"

            try:
                screenshot(out / "screenshot.png")
            except (OSError, subprocess.SubprocessError) as e:
                failure = failure or f"screenshot failed: {e}"
        finally:
            stop(process)

    logs = read_logs(work / "new")
    (out / "kanmail.log").write_text(logs)
    print(logs)
    print((out / "output.log").read_text(errors="replace"))

    if not failure and FRONTEND_ERROR in logs:
        failure = "the UI reported errors, see the log"
    return failure


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("executable", type=Path)
    parser.add_argument("mailserver", type=Path)
    parser.add_argument("out", type=Path)
    parser.add_argument("--previous", type=Path)
    args = parser.parse_args()

    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    work = Path(tempfile.mkdtemp(prefix="smoke-"))

    env = dict(os.environ, KANMAIL_PROFILE=PROFILE)
    if sys.platform.startswith("linux"):
        env["XDG_CONFIG_HOME"] = str(work / "config")
        env["XDG_CACHE_HOME"] = str(work / "cache")

    ca = work / "ca.pem"
    server = subprocess.Popen(
        [str(args.mailserver.resolve()), "-ca", str(ca)], stdout=subprocess.PIPE, text=True
    )
    try:
        port = int(server.stdout.readline())
        trust(ca)
        if sys.platform.startswith("linux"):
            env["SSL_CERT_FILE"] = str(ca)

        directory = config_dir(env)
        shutil.rmtree(directory, ignore_errors=True)
        directory.mkdir(parents=True)
        (directory / "settings.json").write_text(json.dumps(settings(port)))

        failure = None
        if args.previous:
            failure = run_previous(args.previous.resolve(), env, work, out)
        failure = failure or run(args.executable.resolve(), env, work, out)
    finally:
        server.kill()
        server.wait()

    if failure:
        sys.exit(f"Smoke test failed: {failure}")
    print("Smoke test passed")


if __name__ == "__main__":
    main()
