#!/usr/bin/env python3
"""Minimal stdio MCP client for E2E verification of the v0.5+ `armari mcp` contract."""

import argparse
import json
import subprocess
import sys
from typing import Any


def rpc_send(proc: subprocess.Popen[bytes], msg: dict[str, Any]) -> None:
    line = json.dumps(msg, ensure_ascii=False) + "\n"
    assert proc.stdin is not None
    proc.stdin.write(line.encode("utf-8"))
    proc.stdin.flush()


def rpc_recv(proc: subprocess.Popen[bytes]) -> dict[str, Any]:
    assert proc.stdout is not None
    while True:
        raw = proc.stdout.readline()
        if not raw:
            stderr = proc.stderr.read().decode("utf-8", errors="replace") if proc.stderr else ""
            raise RuntimeError(f"EOF from armari mcp; stderr={stderr}")
        text = raw.decode("utf-8", errors="replace").strip()
        if not text:
            continue
        return json.loads(text)


def extract_first_paper_id(sp_resp: dict[str, Any]) -> str | None:
    result = sp_resp.get("result") or {}
    sc = result.get("structuredContent") or {}
    items = sc.get("data") or []
    if items:
        return items[0].get("paperId")
    for content in result.get("content", []):
        if content.get("type") == "text":
            try:
                parsed = json.loads(content["text"])
                arr = parsed.get("data") or []
                if arr:
                    return arr[0].get("paperId")
            except Exception:
                pass
    return None


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", default="build/darwin-arm64/armari.app/Contents/MacOS/armari")
    ap.add_argument("--data", required=True, help="application data directory (--data)")
    ap.add_argument("--library-dir", required=True, help="attachment library directory (--library-dir)")
    ap.add_argument("--library", default="", help="optional named library (--library / -L)")
    ap.add_argument("--query", default="Page two body text")
    args = ap.parse_args()

    cmd = [args.bin, "mcp", "--data", args.data, "--library-dir", args.library_dir]
    if args.library:
        cmd.extend(["--library", args.library])

    proc = subprocess.Popen(
        cmd,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        rpc_send(
            proc,
            {
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {
                    "protocolVersion": "2025-11-25",
                    "capabilities": {},
                    "clientInfo": {"name": "armari-e2e", "version": "0.5.0"},
                },
            },
        )
        init_resp = rpc_recv(proc)
        print("=== initialize ===")
        print(json.dumps(init_resp, indent=2, ensure_ascii=False))
        if "error" in init_resp:
            print(f"ERROR: initialize failed: {init_resp['error']}", file=sys.stderr)
            return 1

        rpc_send(proc, {"jsonrpc": "2.0", "method": "notifications/initialized"})

        rpc_send(proc, {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}})
        list_resp = rpc_recv(proc)
        tools = [t.get("name") for t in (list_resp.get("result") or {}).get("tools", [])]
        print("=== tools/list ===")
        print(json.dumps({"tools": tools}, indent=2, ensure_ascii=False))
        for required_tool in ("search_papers", "search_passages", "get_paper"):
            if required_tool not in tools:
                print(f"ERROR: expected default-on tool {required_tool!r} in tools/list", file=sys.stderr)
                return 1
        for default_off_tool in ("import_file", "create_note"):
            if default_off_tool in tools:
                print(f"ERROR: write tool {default_off_tool!r} must default OFF in tools/list", file=sys.stderr)
                return 1

        rpc_send(
            proc,
            {
                "jsonrpc": "2.0",
                "id": 3,
                "method": "tools/call",
                "params": {
                    "name": "search_papers",
                    "arguments": {"query": args.query, "page": {"limit": 5}},
                },
            },
        )
        sp_resp = rpc_recv(proc)
        print("=== search_papers ===")
        print(json.dumps(sp_resp, indent=2, ensure_ascii=False))
        if sp_resp.get("result", {}).get("isError") or "error" in sp_resp:
            print("ERROR: search_papers returned error", file=sys.stderr)
            return 1

        rpc_send(
            proc,
            {
                "jsonrpc": "2.0",
                "id": 4,
                "method": "tools/call",
                "params": {
                    "name": "search_passages",
                    "arguments": {"query": args.query, "page": {"limit": 5}},
                },
            },
        )
        pas_resp = rpc_recv(proc)
        print("=== search_passages ===")
        print(json.dumps(pas_resp, indent=2, ensure_ascii=False))
        if pas_resp.get("result", {}).get("isError") or "error" in pas_resp:
            print("ERROR: search_passages returned error", file=sys.stderr)
            return 1

        paper_id = extract_first_paper_id(sp_resp)
        if not paper_id:
            print("WARNING: could not extract paperId for get_paper", file=sys.stderr)
            return 2

        rpc_send(
            proc,
            {
                "jsonrpc": "2.0",
                "id": 5,
                "method": "tools/call",
                "params": {
                    "name": "get_paper",
                    "arguments": {"selector": {"id": paper_id}},
                },
            },
        )
        gp_resp = rpc_recv(proc)
        print("=== get_paper ===")
        print(json.dumps(gp_resp, indent=2, ensure_ascii=False))
        if gp_resp.get("result", {}).get("isError") or "error" in gp_resp:
            print("ERROR: get_paper returned error", file=sys.stderr)
            return 1
    finally:
        if proc.stdin:
            proc.stdin.close()
        proc.wait(timeout=5)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
