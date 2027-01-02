#!/usr/bin/env python3
"""
FastVM (Airbox) Model Context Protocol (MCP) Server (JSON-RPC 2.0 over stdio).

Zero external dependencies — runs with standard Python 3.
Works out of the box with:
  - Claude Desktop & Claude Code
  - Google Antigravity
  - Cursor, Windsurf, Cline, and any MCP-compatible AI coding agent

Environment variables:
  SANDBOX_API_URL  Base URL of airboxd (default: http://localhost:8080)
  AIRBOX_API_KEY   Optional Bearer API key for authenticated airboxd instances
"""

from __future__ import annotations

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hmac
import json
import os
import sys
import urllib.error
import urllib.request
from typing import Any

PROTOCOL_VERSION = "2024-11-05"
SERVER_INFO = {
    "name": "fastvm-mcp",
    "version": "0.2.0",
}

TOOLS: list[dict[str, Any]] = [
    {
        "name": "fastvm_execute",
        "description": (
            "Execute Python, Bash, sh, or Node.js code inside a sub-20ms hardware-isolated "
            "AWS Firecracker microVM sandbox. Pass sandbox_id to keep a stateful pinned VM "
            "across calls (files in /workspace and Python variables persist)."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "language": {
                    "type": "string",
                    "enum": ["python", "bash", "sh", "node"],
                    "default": "python",
                    "description": "Execution runtime inside the microVM.",
                },
                "code": {
                    "type": "string",
                    "description": "Source code or shell command to execute.",
                },
                "sandbox_id": {
                    "type": "string",
                    "description": "Optional sandbox ID to pin/reuse a stateful microVM.",
                },
                "timeout_ms": {
                    "type": "integer",
                    "default": 10000,
                    "description": "Maximum execution time in milliseconds.",
                },
                "stdin": {
                    "type": "string",
                    "description": "Optional standard input passed to the process.",
                },
                "env": {
                    "type": "object",
                    "additionalProperties": {"type": "string"},
                    "description": "Optional environment variables.",
                },
            },
            "required": ["code"],
        },
    },
    {
        "name": "fastvm_branch",
        "description": (
            "Fork a running stateful microVM sandbox into an isolated copy-on-write branch "
            "(clones /workspace filesystem + Python state without mutating the parent). "
            "Ideal for testing multiple candidate patches in parallel."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "parent_sandbox_id": {
                    "type": "string",
                    "description": "Existing pinned sandbox_id to fork from.",
                },
                "new_sandbox_id": {
                    "type": "string",
                    "description": "Optional ID for the new branched sandbox.",
                },
            },
            "required": ["parent_sandbox_id"],
        },
    },
    {
        "name": "fastvm_start_job",
        "description": (
            "Launch a long-running build, test suite, or script asynchronously in a microVM. "
            "Returns immediately (<1ms) with a job_id that can be polled via fastvm_get_job."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "language": {
                    "type": "string",
                    "enum": ["python", "bash", "sh", "node"],
                    "default": "bash",
                },
                "code": {"type": "string"},
                "sandbox_id": {"type": "string"},
                "timeout_ms": {"type": "integer", "default": 60000},
            },
            "required": ["code"],
        },
    },
    {
        "name": "fastvm_get_job",
        "description": "Poll the status, stdout, stderr, and exit_code of an asynchronous FastVM job.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "job_id": {"type": "string"},
            },
            "required": ["job_id"],
        },
    },
    {
        "name": "fastvm_cancel_job",
        "description": "Cancel a running asynchronous FastVM background job.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "job_id": {"type": "string"},
            },
            "required": ["job_id"],
        },
    },
    {
        "name": "fastvm_list_sandboxes",
        "description": "List all currently running and idle pinned FastVM microVM sandboxes.",
        "inputSchema": {"type": "object", "properties": {}},
    },
    {
        "name": "fastvm_destroy_sandbox",
        "description": "Terminate a pinned or branched FastVM sandbox and release its resources.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "sandbox_id": {"type": "string"},
            },
            "required": ["sandbox_id"],
        },
    },
    {
        "name": "fastvm_health",
        "description": "Check FastVM daemon health, active hypervisor driver, KVM status, and TAP pool capacity.",
        "inputSchema": {"type": "object", "properties": {}},
    },
]


class FastVMClient:
    def __init__(self, base_url: str | None = None, api_key: str | None = None) -> None:
        self.base_url = (
            base_url or os.environ.get("SANDBOX_API_URL", "http://localhost:8080")
        ).rstrip("/")
        self.api_key = api_key if api_key is not None else os.environ.get("AIRBOX_API_KEY")

    def request(
        self,
        method: str,
        path: str,
        payload: dict[str, Any] | None = None,
        timeout_sec: float = 65.0,
    ) -> Any:
        url = f"{self.base_url}{path}"
        data = json.dumps(payload).encode("utf-8") if payload is not None else None
        headers: dict[str, str] = {}
        if data is not None:
            headers["Content-Type"] = "application/json"
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
                body = resp.read().decode("utf-8")
                return json.loads(body) if body else {}
        except urllib.error.HTTPError as e:
            err_body = e.read().decode("utf-8", errors="replace")
            raise RuntimeError(f"FastVM API error ({e.code}) on {path}: {err_body}") from e

    def call_tool(self, name: str, args: dict[str, Any]) -> Any:
        if name == "fastvm_execute":
            payload: dict[str, Any] = {
                "language": args.get("language", "python"),
                "code": args["code"],
            }
            for k in ("sandbox_id", "timeout_ms", "stdin", "env"):
                if args.get(k) is not None:
                    payload[k] = args[k]
            t_ms = int(payload.get("timeout_ms", 10000))
            return self.request("POST", "/v1/execute", payload, timeout_sec=(t_ms / 1000.0) + 10.0)

        if name == "fastvm_branch":
            parent_id = args["parent_sandbox_id"]
            payload = {"new_sandbox_id": args.get("new_sandbox_id", "")}
            return self.request("POST", f"/v1/sandboxes/{parent_id}/branch", payload)

        if name == "fastvm_start_job":
            payload = {
                "language": args.get("language", "bash"),
                "code": args["code"],
                "timeout_ms": args.get("timeout_ms", 60000),
            }
            if args.get("sandbox_id"):
                payload["sandbox_id"] = args["sandbox_id"]
            return self.request("POST", "/v1/jobs", payload)

        if name == "fastvm_get_job":
            return self.request("GET", f"/v1/jobs/{args['job_id']}")

        if name == "fastvm_cancel_job":
            return self.request("DELETE", f"/v1/jobs/{args['job_id']}")

        if name == "fastvm_list_sandboxes":
            return self.request("GET", "/v1/sandboxes")

        if name == "fastvm_destroy_sandbox":
            return self.request("DELETE", f"/v1/sandboxes/{args['sandbox_id']}")

        if name == "fastvm_health":
            return self.request("GET", "/healthz")

        raise ValueError(f"Unknown FastVM MCP tool: {name}")


def handle_rpc(client: FastVMClient, msg: dict[str, Any]) -> dict[str, Any] | None:
    req_id = msg.get("id")
    method = msg.get("method", "")
    params = msg.get("params") or {}

    # Notifications have no id and expect no response
    if req_id is None:
        return None

    if method == "initialize":
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocolVersion": PROTOCOL_VERSION,
                "capabilities": {"tools": {}},
                "serverInfo": SERVER_INFO,
            },
        }

    if method == "ping":
        return {"jsonrpc": "2.0", "id": req_id, "result": {}}

    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS}}

    if method == "tools/call":
        tool_name = params.get("name", "")
        arguments = params.get("arguments") or {}
        try:
            result = client.call_tool(tool_name, arguments)
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [
                        {
                            "type": "text",
                            "text": json.dumps(result, indent=2),
                        }
                    ],
                    "isError": False,
                },
            }
        except Exception as exc:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": str(exc)}],
                    "isError": True,
                },
            }

    return {
        "jsonrpc": "2.0",
        "id": req_id,
        "error": {"code": -32601, "message": f"Method not found: {method}"},
    }


def serve_stdio(client: FastVMClient) -> None:
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError as exc:
            resp = {
                "jsonrpc": "2.0",
                "id": None,
                "error": {"code": -32700, "message": f"Parse error: {exc}"},
            }
            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()
            continue

        resp = handle_rpc(client, msg)
        if resp is not None:
            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()


def serve_http(client: FastVMClient, host: str, port: int, mcp_auth_token: str | None) -> None:
    """Run MCP over Streamable HTTP (POST /mcp) for ChatGPT MCP Connectors and OpenAI Responses API."""

    class MCPHTTPHandler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def _send_json(self, status: int, body: Any) -> None:
            raw = json.dumps(body).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _check_auth(self) -> bool:
            if not mcp_auth_token:
                return True
            auth = self.headers.get("Authorization", "")
            token = ""
            if auth.lower().startswith("bearer "):
                token = auth[7:].strip()
            elif self.headers.get("X-API-Key"):
                token = self.headers.get("X-API-Key", "").strip()
            return bool(token) and hmac.compare_digest(token, mcp_auth_token)

        def do_GET(self) -> None:
            if self.path == "/healthz":
                self._send_json(200, {"status": "ok", "server": SERVER_INFO})
                return
            self._send_json(404, {"error": "not found"})

        def do_POST(self) -> None:
            if self.path not in ("/mcp", "/"):
                self._send_json(404, {"error": "not found"})
                return
            if not self._check_auth():
                self._send_json(401, {"error": "unauthorized"})
                return

            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(min(length, 2 * 1024 * 1024))
            try:
                msg = json.loads(raw.decode("utf-8"))
            except Exception as exc:
                self._send_json(
                    400,
                    {"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": f"Parse error: {exc}"}},
                )
                return

            resp = handle_rpc(client, msg)
            if resp is None:
                self.send_response(202)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            self._send_json(200, resp)

    httpd = ThreadingHTTPServer((host, port), MCPHTTPHandler)
    sys.stderr.write(f"FastVM MCP Streamable HTTP server listening on http://{host}:{port}/mcp\n")
    sys.stderr.flush()
    httpd.serve_forever()


def main() -> None:
    parser = argparse.ArgumentParser(description="FastVM (Airbox) MCP Server (stdio or Streamable HTTP)")
    parser.add_argument("--http", action="store_true", help="Run as Streamable HTTP MCP server (for ChatGPT / remote MCP)")
    parser.add_argument("--host", default="127.0.0.1", help="HTTP bind host (default: 127.0.0.1)")
    parser.add_argument("--port", type=int, default=8081, help="HTTP bind port (default: 8081)")
    args = parser.parse_args()

    client = FastVMClient()
    if args.http:
        serve_http(client, args.host, args.port, client.api_key)
    else:
        serve_stdio(client)


if __name__ == "__main__":
    main()
