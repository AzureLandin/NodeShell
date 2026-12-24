#!/usr/bin/env bash
set -euo pipefail
exe="$1"
python3 - "$exe" <<'PY'
import json
import os
import select
import subprocess
import sys
import time

exe = sys.argv[1]
proc = subprocess.Popen(
    [exe, "--mcp"],
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
)

deadline = time.monotonic() + 30.0


def fail(msg: str) -> None:
    try:
        proc.kill()
    except OSError:
        pass
    try:
        _, err_tail = proc.communicate(timeout=2)
    except Exception:
        err_tail = b""
    if err_tail:
        msg += f"\n--- stderr ---\n{err_tail.decode('utf-8', 'replace')}"
    sys.stderr.write(msg + "\n")
    sys.exit(1)


carry = bytearray()


def read_line() -> str:
    while True:
        newline = carry.find(b"\n")
        if newline >= 0:
            raw = bytes(carry[:newline])
            del carry[: newline + 1]
            return raw.decode("utf-8", "strict").rstrip("\r\n")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            fail("MCP process timed out waiting for response")
        ready, _, _ = select.select([proc.stdout], [], [], remaining)
        if not ready:
            fail("MCP process timed out waiting for response")
        chunk = os.read(proc.stdout.fileno(), 4096)
        if not chunk:
            fail("MCP stdout closed before expected response arrived")
        carry.extend(chunk)


def send(obj: dict) -> None:
    assert proc.stdin is not None
    proc.stdin.write((json.dumps(obj, separators=(",", ":")) + "\n").encode("utf-8"))
    proc.stdin.flush()


frames = []
try:
    send({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "initialize",
        "params": {
            "protocolVersion": "2024-11-05",
            "capabilities": {},
            "clientInfo": {"name": "ci", "version": "1"},
        },
    })
    frames.append(read_line())

    send({"jsonrpc": "2.0", "method": "notifications/initialized"})
    send({"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}})
    send({"jsonrpc": "2.0", "id": 3, "method": "ping", "params": {}})
    send({
        "jsonrpc": "2.0",
        "id": 4,
        "method": "tools/call",
        "params": {"name": "list_sessions", "arguments": {}},
    })

    # Wait for all three replies (including the read-only tool call); communicate closes stdin.
    for _ in range(3):
        frames.append(read_line())

    unread_tail = bytes(carry)
    remaining = max(0.1, deadline - time.monotonic())
    extra_out, stderr_bytes = proc.communicate(timeout=remaining)
    extra_out = unread_tail + extra_out
except subprocess.TimeoutExpired:
    fail("MCP process timed out during shutdown")
except Exception as exc:
    fail(f"MCP smoke transport error: {exc}")

if proc.returncode != 0:
    fail(f"MCP exit {proc.returncode}: {stderr_bytes.decode('utf-8', 'replace')}")
if stderr_bytes:
    fail(f"MCP stderr not empty: {stderr_bytes.decode('utf-8', 'replace')}")
if extra_out.strip():
    fail(f"unexpected extra stdout frames: {extra_out.decode('utf-8', 'replace')}")

by_id = {}
for idx, raw in enumerate(frames, start=1):
    try:
        msg = json.loads(raw)
    except json.JSONDecodeError as exc:
        fail(f"frame {idx} is not valid JSON: {exc}: {raw!r}")
    if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0":
        fail(f"frame {idx} is not a JSON-RPC 2.0 object: {msg!r}")
    if "error" in msg:
        fail(f"frame {idx} returned JSON-RPC error: {msg!r}")
    msg_id = msg.get("id")
    if msg_id in by_id:
        fail(f"duplicate response id {msg_id!r}")
    by_id[msg_id] = msg

if set(by_id.keys()) != {1, 2, 3, 4}:
    fail(f"unexpected response id set: {sorted(by_id.keys(), key=str)}")

init_res = by_id[1].get("result") or {}
if init_res.get("protocolVersion") != "2024-11-05":
    fail(f"protocol mismatch: {init_res!r}")

tools = (by_id[2].get("result") or {}).get("tools")
if not isinstance(tools, list) or len(tools) != 14:
    count = len(tools) if isinstance(tools, list) else type(tools).__name__
    fail(f"expected 14 tools, got {count}")
names = [t.get("name") for t in tools if isinstance(t, dict) and isinstance(t.get("name"), str) and t.get("name")]
if len(names) != 14 or len(set(names)) != 14:
    fail(f"invalid tool names in tools/list: {names!r}")

if by_id[3].get("result") != {}:
    fail(f"unexpected ping result: {by_id[3]!r}")

call_res = by_id[4].get("result") or {}
if call_res.get("isError"):
    fail(f"list_sessions returned tool error: {call_res!r}")
content = call_res.get("content")
if not isinstance(content, list) or not content or content[0].get("type") != "text":
    fail(f"unexpected list_sessions content: {call_res!r}")
try:
    sessions = json.loads(content[0].get("text", ""))
except json.JSONDecodeError as exc:
    fail(f"list_sessions text is not valid JSON: {exc}: {content[0]!r}")
if sessions != []:
    fail(f"expected empty session list, got {sessions!r}")

print("MCP smoke OK")
PY
