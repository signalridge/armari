#!/usr/bin/env python3
"""Offline contract test for eval/e2e/mcp_check.py against a mock v0.5+ stdio MCP server."""

import pathlib
import subprocess
import sys
import tempfile
import unittest


MOCK_SERVER = r"""
import json, sys

seen_argv = sys.argv[1:]
for raw in sys.stdin:
    line = raw.strip()
    if not line:
        continue
    req = json.loads(line)
    method = req.get("method")
    rid = req.get("id")
    if method == "notifications/initialized":
        continue
    if method == "initialize":
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "protocolVersion": "2025-11-25",
                "capabilities": {"tools": {"listChanged": True}},
                "serverInfo": {"name": "armari", "version": "0.1.0"},
            },
        }
    elif method == "tools/list":
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "tools": [
                    {"name": "search_papers"},
                    {"name": "search_passages"},
                    {"name": "get_paper"},
                ]
            },
        }
    elif method == "tools/call":
        name = req["params"]["name"]
        args = req["params"]["arguments"]
        if name == "search_papers":
            assert args["page"]["limit"] == 5, f"unexpected search_papers args: {args}"
            assert seen_argv[:5] == ["mcp", "--data", "/tmp/d", "--library-dir", "/tmp/l"], f"unexpected argv: {seen_argv}"
            payload = {"data": [{"paperId": "0194-paper-uuid", "title": "Sample"}], "total": 1}
        elif name == "search_passages":
            assert args["page"]["limit"] == 5, f"unexpected search_passages args: {args}"
            payload = {"data": [{"hitId": "h1", "paperId": "0194-paper-uuid", "text": "Page two body text"}], "totalCandidates": 1}
        elif name == "get_paper":
            assert args == {"selector": {"id": "0194-paper-uuid"}}, f"unexpected get_paper args: {args}"
            payload = {"id": "0194-paper-uuid", "title": "Sample"}
        else:
            raise AssertionError(f"unexpected tool {name}")
        resp = {
            "jsonrpc": "2.0",
            "id": rid,
            "result": {
                "content": [{"type": "text", "text": json.dumps(payload)}],
                "structuredContent": payload,
            },
        }
    else:
        raise AssertionError(f"unexpected method {method}")
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
"""


class TestMCPCheckV05Contract(unittest.TestCase):
    def test_mcp_check_uses_v05_flags_and_schemas(self) -> None:
        e2e_dir = pathlib.Path(__file__).resolve().parent
        mcp_check = e2e_dir / "mcp_check.py"

        with tempfile.TemporaryDirectory() as td:
            wrapper = pathlib.Path(td) / "mock_armari.py"
            wrapper.write_text(f"#!{sys.executable}\n{MOCK_SERVER}", encoding="utf-8")
            wrapper.chmod(0o755)

            proc = subprocess.run(
                [
                    sys.executable,
                    str(mcp_check),
                    "--bin",
                    str(wrapper),
                    "--data",
                    "/tmp/d",
                    "--library-dir",
                    "/tmp/l",
                    "--query",
                    "Page two body text",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=f"stdout={proc.stdout}\nstderr={proc.stderr}")
            self.assertIn('"paperId": "0194-paper-uuid"', proc.stdout)

    def test_mcp_check_rejects_default_off_write_tool(self) -> None:
        e2e_dir = pathlib.Path(__file__).resolve().parent
        mcp_check = e2e_dir / "mcp_check.py"

        with tempfile.TemporaryDirectory() as td:
            wrapper = pathlib.Path(td) / "mock_armari_write.py"
            bad_server = MOCK_SERVER.replace(
                '{"name": "get_paper"},',
                '{"name": "get_paper"}, {"name": "create_note"},',
            )
            wrapper.write_text(f"#!{sys.executable}\n{bad_server}", encoding="utf-8")
            wrapper.chmod(0o755)

            proc = subprocess.run(
                [
                    sys.executable,
                    str(mcp_check),
                    "--bin",
                    str(wrapper),
                    "--data",
                    "/tmp/d",
                    "--library-dir",
                    "/tmp/l",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("create_note", proc.stderr)

    def test_run_e2e_script_uses_isolated_config_and_ui_v2_flows(self) -> None:
        e2e_dir = pathlib.Path(__file__).resolve().parent
        script = (e2e_dir / "run_e2e.sh").read_text(encoding="utf-8")
        self.assertNotIn("defaults delete", script)
        self.assertNotIn('open "armari://', script)
        self.assertIn("scripts/desktop-test.sh", script)
        self.assertIn("Import Folder", script)
        self.assertIn('press --role AXButton --match \'Read\'', script)
        self.assertIn('--data "$DATA_DIR" --library-dir "$LIB_DIR"', script)


if __name__ == "__main__":
    unittest.main()
