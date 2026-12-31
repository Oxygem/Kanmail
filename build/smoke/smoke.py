#!/usr/bin/env python3
"""Launch a built Kanmail on a fresh profile and check that its UI renders.

Usage: smoke.py <executable> <output dir>

The output dir gets screenshot.png and kanmail.log. Exits non-zero if the app
quits, never reports that its frontend rendered or logs a frontend error. Meant for CI runners: it
takes a screenshot of the whole screen.
"""

import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

PROFILE = "smoke"
APP_DIR = f"com.oxygem.kanmail-{PROFILE}"
READY = "Frontend ready"
FRONTEND_ERROR = "Frontend error"
READY_TIMEOUT = 90
SETTLE_TIME = 10


def config_dir(env):
    if sys.platform == "win32":
        return Path(env["APPDATA"]) / APP_DIR
    if sys.platform == "darwin":
        return Path(env["HOME"]) / "Library" / "Application Support" / APP_DIR
    return Path(env["XDG_CONFIG_HOME"]) / APP_DIR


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


def main():
    executable = Path(sys.argv[1]).resolve()
    out = Path(sys.argv[2]).resolve()
    out.mkdir(parents=True, exist_ok=True)

    work = Path(tempfile.mkdtemp(prefix="smoke-"))
    tmp = work / "tmp"
    tmp.mkdir()

    env = dict(os.environ, KANMAIL_PROFILE=PROFILE, TMPDIR=str(tmp), TMP=str(tmp), TEMP=str(tmp))
    if sys.platform.startswith("linux"):
        env["XDG_CONFIG_HOME"] = str(work / "config")
        env["XDG_CACHE_HOME"] = str(work / "cache")

    # Keep CI launches out of analytics
    settings = config_dir(env)
    shutil.rmtree(settings, ignore_errors=True)
    settings.mkdir(parents=True)
    (settings / "settings.json").write_text(json.dumps({"system": {"shareAnalytics": False}}))

    failure = None
    with open(out / "output.log", "wb") as output:
        process = subprocess.Popen([str(executable)], env=env, stdout=output, stderr=subprocess.STDOUT)
        try:
            deadline = time.monotonic() + READY_TIMEOUT
            while READY not in read_logs(tmp):
                if process.poll() is not None:
                    failure = f"app exited with code {process.returncode} before the UI rendered"
                    break
                if time.monotonic() > deadline:
                    failure = f"UI did not render within {READY_TIMEOUT}s"
                    break
                time.sleep(1)

            if not failure:
                time.sleep(SETTLE_TIME)
                if process.poll() is not None:
                    failure = f"app exited with code {process.returncode} after the UI rendered"

            try:
                screenshot(out / "screenshot.png")
            except (OSError, subprocess.SubprocessError) as e:
                failure = failure or f"screenshot failed: {e}"
        finally:
            process.kill()
            process.wait()

    logs = read_logs(tmp)
    (out / "kanmail.log").write_text(logs)
    print(logs)
    print((out / "output.log").read_text(errors="replace"))

    if not failure and FRONTEND_ERROR in logs:
        failure = "the UI reported errors, see the log"

    if failure:
        sys.exit(f"Smoke test failed: {failure}")
    print("Smoke test passed")


if __name__ == "__main__":
    main()
