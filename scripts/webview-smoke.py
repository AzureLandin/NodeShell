#!/usr/bin/env python3
"""Opt-in macOS Wails WebView smoke test. After `npm run build:wails`:
    python3 scripts/webview-smoke.py [--dist PATH] [--timeout SECONDS]
Builds temp sources+dist with webview-smoke.js in an isolated temp profile;
verifies shell, AppGetVersion, settings dialog, SettingsSet marker and quit."""
import argparse
import json
import os
import pathlib
import re
import shutil
import signal
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
PROBE = pathlib.Path(__file__).resolve().parent / "webview-smoke.js"
DEFAULT_DIST = ROOT / "frontend" / "dist"
MARKER_FONT_SIZE = 19


class SmokeError(RuntimeError):
    pass


def fail(msg):
    raise SmokeError(msg)


def copy_sources(dst):
    for name in ("go.mod", "go.sum"):
        if not (ROOT / name).is_file():
            fail("missing %s" % name)
        shutil.copy2(ROOT / name, dst / name)
    sources = [p for p in sorted(ROOT.glob("*.go")) if not p.name.endswith("_test.go")]
    if not sources:
        fail("no root Go sources")
    for source in sources:
        shutil.copy2(source, dst / source.name)
    if not (ROOT / "internal").is_dir():
        fail("missing internal directory")

    def ignore(directory, names):
        base = pathlib.Path(directory)
        return [
            n
            for n in names
            if (base / n).is_dir() and n == "testdata"
            or (base / n).is_file() and (not n.endswith(".go") or n.endswith("_test.go"))
        ]

    shutil.copytree(ROOT / "internal", dst / "internal", ignore=ignore)


def prepare_dist(dist_root, dst):
    if not (dist_root / "index.html").is_file():
        fail("missing dist/index.html; run build:wails")
    target = dst / "frontend" / "dist"
    shutil.copytree(dist_root, target)
    shutil.copy2(PROBE, target / "webview-smoke.js")
    index = target / "index.html"
    html = index.read_text(encoding="utf-8")
    if "webview-smoke.js" in html:
        fail("dist/index.html already references probe")
    tag = '    <script defer src="/webview-smoke.js"></script>\n'
    updated, count = re.subn(r"</head>", lambda m: tag + m.group(0), html, count=1, flags=re.I)
    if count != 1:
        fail("could not find </head> in dist/index.html")
    index.write_text(updated, encoding="utf-8")


def build_binary(build_root, binary):
    go = shutil.which("go")
    if not go:
        fail("go toolchain not found on PATH")
    binary.parent.mkdir(parents=True, exist_ok=True)
    env = os.environ.copy()
    # Native macOS link needs UniformTypeIdentifiers; preserve caller-provided flags.
    env["CGO_LDFLAGS"] = (env.get("CGO_LDFLAGS", "").strip() + " -framework UniformTypeIdentifiers").strip()
    cmd = [go, "build", "-tags", "desktop,production", "-buildvcs=false", "-o", str(binary), "."]
    try:
        result = subprocess.run(
            cmd,
            cwd=build_root,
            env=env,
            text=True,
            timeout=300,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
    except subprocess.TimeoutExpired:
        fail("go build timed out")
    if result.returncode != 0:
        out = (result.stderr or result.stdout or "").strip()
        fail("go build failed (exit %d):\n%s" % (result.returncode, out[-4000:] or "no output"))


def stop_tree(proc):
    if proc.poll() is not None:
        return
    for sig in (signal.SIGTERM, signal.SIGKILL):
        try:
            os.killpg(proc.pid, sig)
        except ProcessLookupError:
            return
        try:
            proc.wait(timeout=3.0)
            return
        except subprocess.TimeoutExpired:
            pass
    try:
        proc.kill()
        proc.wait()
    except (OSError, subprocess.TimeoutExpired):
        pass


def run_smoke(dist_root, timeout):
    if sys.platform != "darwin":
        fail("this smoke test requires macOS")
    if not dist_root.is_dir():
        fail("dist directory not found: %s" % dist_root)
    if timeout <= 0:
        fail("timeout must be positive")
    with tempfile.TemporaryDirectory(prefix="nodeshell-webview-smoke-") as temporary:
        temp_root = pathlib.Path(temporary)
        build_root = temp_root / "build"
        build_root.mkdir()
        copy_sources(build_root)
        prepare_dist(dist_root, build_root)
        binary = temp_root / "bin" / "nodeshell-webview-smoke"
        build_binary(build_root, binary)
        profile = temp_root / "profile"
        home = profile / "home"
        xdg_config = profile / "xdg-config"
        home.mkdir(parents=True)
        xdg_config.mkdir(parents=True)
        # Only these two variables are passed, both pinned to the temp profile.
        env = {"HOME": str(home), "XDG_CONFIG_HOME": str(xdg_config)}
        proc = subprocess.Popen(
            [str(binary)],
            cwd=profile,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        exit_code = None
        timed_out = False
        try:
            exit_code = proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            timed_out = True
        finally:
            if proc.poll() is None:
                stop_tree(proc)
            if exit_code is None:
                exit_code = proc.poll()
        if timed_out:
            fail("app timed out after %.1fs" % timeout)
        if exit_code != 0:
            fail("app exited with code %s" % exit_code)
        marker_path = home / "Library" / "Application Support" / "nodeshell" / "settings.json"
        if not marker_path.is_file():
            fail("isolated profile has no settings.json marker")
        try:
            marker = json.loads(marker_path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            fail("isolated settings.json marker is not valid JSON")
        got = marker.get("terminalFontSize") if isinstance(marker, dict) else None
        if got != MARKER_FONT_SIZE:
            fail("marker terminalFontSize is %r, want %d" % (got, MARKER_FONT_SIZE))


def main(argv=None):
    parser = argparse.ArgumentParser(description="Run an isolated production Wails WebView smoke test on macOS.")
    parser.add_argument("--dist", default=str(DEFAULT_DIST), help="built frontend/dist (default: %(default)s)")
    parser.add_argument("--timeout", type=float, default=30.0, help="wall-clock timeout (default: %(default)s)")
    args = parser.parse_args(argv)
    try:
        run_smoke(pathlib.Path(args.dist).resolve(), args.timeout)
    except SmokeError as error:
        print("webview-smoke: %s" % error, file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("webview-smoke: interrupted", file=sys.stderr)
        return 130
    print("webview-smoke: passed (shell, AppGetVersion, settings dialog, SettingsSet marker, quit)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
