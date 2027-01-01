"""
FastVM (Airbox) Runtime Adapter for OpenHands (formerly OpenDevin).

Provides sub-20ms hardware-isolated AWS Firecracker MicroVM execution
and millisecond speculative state branching (`runtime.branch()`) for
Tree-of-Thoughts / Monte Carlo Tree Search (MCTS) coding agents.
"""

from __future__ import annotations

import base64
from dataclasses import dataclass
import importlib.util
import io
import json
import os
from pathlib import Path
import tarfile
import tempfile
import urllib.error
import urllib.request
import uuid
from typing import Any

try:
    from openhands.events.action import (
        CmdRunAction,
        FileEditAction,
        FileReadAction,
        FileWriteAction,
        IPythonRunCellAction,
    )
    from openhands.events.observation import (
        CmdOutputObservation,
        ErrorObservation,
        FileEditObservation,
        FileReadObservation,
        FileWriteObservation,
        IPythonRunCellObservation,
    )
    from openhands.runtime.base import Runtime as _BaseRuntime

    OPENHANDS_AVAILABLE = True
except ImportError:
    OPENHANDS_AVAILABLE = (
        importlib.util.find_spec("openhands.sdk") is not None
        or importlib.util.find_spec("openhands") is not None
    )

    @dataclass
    class CmdRunAction:  # type: ignore[no-redef]
        command: str
        timeout: int = 30

    @dataclass
    class IPythonRunCellAction:  # type: ignore[no-redef]
        code: str
        timeout: int = 30

    @dataclass
    class FileReadAction:  # type: ignore[no-redef]
        path: str

    @dataclass
    class FileWriteAction:  # type: ignore[no-redef]
        path: str
        content: str

    @dataclass
    class FileEditAction:  # type: ignore[no-redef]
        path: str
        content: str = ""
        start: int = 1
        end: int = -1
        old_str: str | None = None
        new_str: str | None = None

    @dataclass
    class CmdOutputObservation:  # type: ignore[no-redef]
        content: str
        command: str
        exit_code: int = 0

    @dataclass
    class IPythonRunCellObservation:  # type: ignore[no-redef]
        content: str
        code: str
        exit_code: int = 0

    @dataclass
    class FileReadObservation:  # type: ignore[no-redef]
        content: str
        path: str

    @dataclass
    class FileWriteObservation:  # type: ignore[no-redef]
        content: str
        path: str

    @dataclass
    class FileEditObservation:  # type: ignore[no-redef]
        content: str
        path: str

    @dataclass
    class ErrorObservation:  # type: ignore[no-redef]
        content: str

    class _BaseRuntime:  # type: ignore[no-redef]
        def __init__(self, *args: Any, **kwargs: Any) -> None:
            pass


class FastVMRuntime(_BaseRuntime):
    """
    OpenHands Runtime backed by FastVM (Airbox) Firecracker MicroVMs.

    Features:
    - Sub-20ms warm Firecracker MicroVM execution over AF_VSOCK
    - Stateful Python & Bash execution bound to a pinned `sandbox_id`
    - Speculative state branching (`runtime.branch()`) via Firecracker VM snapshots
    - Zero-overhead background jobs (`runtime.start_job()`) via `/v1/jobs`
    """

    def __init__(
        self,
        base_url: str | None = None,
        sandbox_id: str | None = None,
        default_timeout_ms: int = 30000,
        api_key: str | None = None,
        *args: Any,
        **kwargs: Any,
    ) -> None:
        if OPENHANDS_AVAILABLE and hasattr(super(), "__init__"):
            try:
                super().__init__(*args, **kwargs)
            except TypeError:
                pass
        self.base_url = (
            base_url or os.environ.get("SANDBOX_API_URL", "http://localhost:8080")
        ).rstrip("/")
        self.sandbox_id = sandbox_id or f"oh-{uuid.uuid4().hex[:8]}"
        self.default_timeout_ms = default_timeout_ms
        self.api_key = api_key if api_key is not None else os.environ.get("AIRBOX_API_KEY")

    def _request(
        self,
        method: str,
        path: str,
        payload: dict[str, Any] | None = None,
        timeout_sec: float = 35.0,
    ) -> dict[str, Any]:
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

    async def connect(self) -> None:
        """Pin a pre-warmed Firecracker MicroVM from the FastVM pool (<12ms)."""
        self.connect_sync()

    def connect_sync(self) -> dict[str, Any]:
        """Synchronous helper to initialize and pin the MicroVM sandbox."""
        return self._exec("python", "pass", timeout_ms=5000)

    def _exec(
        self,
        language: str,
        code: str,
        timeout_ms: int | None = None,
        env: dict[str, str] | None = None,
        stdin: str | None = None,
    ) -> dict[str, Any]:
        t_ms = timeout_ms or self.default_timeout_ms
        payload: dict[str, Any] = {
            "sandbox_id": self.sandbox_id,
            "language": language,
            "code": code,
            "timeout_ms": t_ms,
        }
        if env:
            payload["env"] = env
        if stdin:
            payload["stdin"] = stdin
        return self._request(
            "POST", "/v1/execute", payload=payload, timeout_sec=(t_ms / 1000.0) + 5.0
        )

    def run(self, action: CmdRunAction) -> CmdOutputObservation:
        """Execute a shell command inside the pinned Firecracker MicroVM."""
        timeout_ms = getattr(action, "timeout", 30) * 1000
        res = self._exec("bash", action.command, timeout_ms=timeout_ms)
        stdout = res.get("stdout") or ""
        stderr = res.get("stderr") or ""
        output = stdout + stderr
        return CmdOutputObservation(
            content=output,
            command=action.command,
            exit_code=int(res.get("exit_code", 0)),
        )

    def run_ipython(self, action: IPythonRunCellAction) -> IPythonRunCellObservation:
        """Execute a stateful Python cell inside the warm in-guest interpreter."""
        timeout_ms = getattr(action, "timeout", 30) * 1000
        res = self._exec("python", action.code, timeout_ms=timeout_ms)
        stdout = res.get("stdout") or ""
        stderr = res.get("stderr") or ""
        output = stdout + stderr
        return IPythonRunCellObservation(
            content=output,
            code=action.code,
        )

    def read(self, action: FileReadAction) -> FileReadObservation | ErrorObservation:
        """Read a file from the MicroVM rootfs overlay."""
        code = (
            "import pathlib, sys\n"
            f"p = pathlib.Path({action.path!r})\n"
            "if not p.exists():\n"
            "    sys.stderr.write(f'File not found: {p}\\n')\n"
            "    sys.exit(1)\n"
            "sys.stdout.write(p.read_text())\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            return ErrorObservation(content=res.get("stderr") or "Failed to read file")
        return FileReadObservation(content=res.get("stdout", ""), path=action.path)

    def write(self, action: FileWriteAction) -> FileWriteObservation | ErrorObservation:
        """Write a file into the MicroVM rootfs overlay."""
        b64 = base64.b64encode(action.content.encode("utf-8")).decode("ascii")
        code = (
            "import base64, pathlib\n"
            f"p = pathlib.Path({action.path!r})\n"
            "p.parent.mkdir(parents=True, exist_ok=True)\n"
            f"p.write_bytes(base64.b64decode({b64!r}))\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            return ErrorObservation(content=res.get("stderr") or "Failed to write file")
        return FileWriteObservation(content="", path=action.path)

    def edit(self, action: FileEditAction) -> FileEditObservation | ErrorObservation:
        """Edit an existing file via str_replace (old_str/new_str), line range, or full content."""
        old_str = getattr(action, "old_str", None)
        new_str = getattr(action, "new_str", None)
        content = getattr(action, "content", "")
        start = getattr(action, "start", 1)
        end = getattr(action, "end", -1)

        payload_json = json.dumps(
            {
                "path": action.path,
                "old_str": old_str,
                "new_str": new_str,
                "content": content,
                "start": start,
                "end": end,
            }
        )
        code = (
            "import json, pathlib, sys\n"
            f"cfg = json.loads({payload_json!r})\n"
            "p = pathlib.Path(cfg['path'])\n"
            "p.parent.mkdir(parents=True, exist_ok=True)\n"
            "text = p.read_text() if p.exists() else ''\n"
            "if cfg['old_str'] is not None:\n"
            "    if cfg['old_str'] not in text:\n"
            "        sys.stderr.write('old_str not found in file\\n')\n"
            "        sys.exit(1)\n"
            "    updated = text.replace(cfg['old_str'], cfg['new_str'] or '', 1)\n"
            "elif cfg['start'] > 1 or cfg['end'] != -1:\n"
            "    lines = text.splitlines(keepends=True)\n"
            "    s = max(0, int(cfg['start']) - 1)\n"
            "    e = len(lines) if int(cfg['end']) == -1 else int(cfg['end'])\n"
            "    rep = cfg['content']\n"
            "    if rep and not rep.endswith('\\n'):\n"
            "        rep += '\\n'\n"
            "    updated = ''.join(lines[:s]) + rep + ''.join(lines[e:])\n"
            "else:\n"
            "    updated = cfg['content']\n"
            "p.write_text(updated)\n"
            "sys.stdout.write(updated)\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            return ErrorObservation(content=res.get("stderr") or "Failed to edit file")
        return FileEditObservation(content=res.get("stdout", ""), path=action.path)

    def list_files(self, path: str | None = None) -> list[str]:
        """List files and directories under `path` (default `/workspace`)."""
        target = path or "/workspace"
        code = (
            "import json, pathlib, sys\n"
            f"p = pathlib.Path({target!r})\n"
            "if not p.exists() or not p.is_dir():\n"
            "    sys.stdout.write('[]')\n"
            "else:\n"
            "    items = []\n"
            "    for child in sorted(p.iterdir(), key=lambda c: c.name):\n"
            "        items.append(child.name + ('/' if child.is_dir() else ''))\n"
            "    sys.stdout.write(json.dumps(items))\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            return []
        try:
            return list(json.loads(res.get("stdout") or "[]"))
        except json.JSONDecodeError:
            return []

    def copy_to(self, host_path: str, sandbox_path: str, recursive: bool = False) -> None:
        """Copy a local file or directory (when recursive=True) into the MicroVM sandbox."""
        src = Path(host_path)
        if not src.exists():
            raise FileNotFoundError(f"Host path does not exist: {host_path}")

        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            if src.is_dir():
                if not recursive:
                    raise IsADirectoryError(
                        f"{host_path} is a directory; pass recursive=True to copy directories"
                    )
                for item in sorted(src.rglob("*")):
                    rel = item.relative_to(src)
                    tf.add(item, arcname=str(rel), recursive=False)
            else:
                tf.add(src, arcname=src.name)

        b64 = base64.b64encode(buf.getvalue()).decode("ascii")
        code = (
            "import base64, io, os, pathlib, tarfile\n"
            f"dest = pathlib.Path({sandbox_path!r})\n"
            "dest.mkdir(parents=True, exist_ok=True)\n"
            f"raw = base64.b64decode({b64!r})\n"
            "with tarfile.open(fileobj=io.BytesIO(raw), mode='r:gz') as tf:\n"
            "    dest_resolved = dest.resolve()\n"
            "    for m in tf.getmembers():\n"
            "        target = (dest_resolved / m.name).resolve()\n"
            "        if not str(target).startswith(str(dest_resolved)):\n"
            "            raise ValueError(f'Unsafe archive path: {m.name}')\n"
            "    tf.extractall(dest_resolved)\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            raise RuntimeError(f"copy_to failed: {res.get('stderr') or res.get('error')}")

    def copy_from(self, path: str) -> Path:
        """Archive a file or directory from the sandbox into a local temporary .zip file."""
        code = (
            "import base64, io, pathlib, sys, zipfile\n"
            f"src = pathlib.Path({path!r})\n"
            "if not src.exists():\n"
            "    sys.stderr.write(f'Path not found: {src}\\n')\n"
            "    sys.exit(1)\n"
            "buf = io.BytesIO()\n"
            "with zipfile.ZipFile(buf, 'w', zipfile.ZIP_DEFLATED) as zf:\n"
            "    if src.is_dir():\n"
            "        for item in sorted(src.rglob('*')):\n"
            "            if item.is_file():\n"
            "                zf.write(item, arcname=str(item.relative_to(src)))\n"
            "    else:\n"
            "        zf.write(src, arcname=src.name)\n"
            "sys.stdout.write(base64.b64encode(buf.getvalue()).decode('ascii'))\n"
        )
        res = self._exec("python", code)
        if res.get("exit_code", 0) != 0:
            raise RuntimeError(f"copy_from failed: {res.get('stderr') or res.get('error')}")

        zip_bytes = base64.b64decode((res.get("stdout") or "").strip())
        tmp = tempfile.NamedTemporaryFile(prefix="fastvm-copy-", suffix=".zip", delete=False)
        try:
            tmp.write(zip_bytes)
        finally:
            tmp.close()
        return Path(tmp.name)

    def branch(self, new_sandbox_id: str | None = None) -> "FastVMRuntime":
        """
        Snapshot and fork the running Firecracker MicroVM into an isolated CoW branch.

        Enables Tree-of-Thoughts / MCTS coding agents to explore multiple candidate
        code patches in parallel without mutating the parent sandbox state.
        """
        resp = self._request(
            "POST",
            f"/v1/sandboxes/{self.sandbox_id}/branch",
            payload={"new_sandbox_id": new_sandbox_id or ""},
        )
        child_id = resp["sandbox_id"]
        return FastVMRuntime(
            base_url=self.base_url,
            sandbox_id=child_id,
            default_timeout_ms=self.default_timeout_ms,
            api_key=self.api_key,
        )

    def start_job(
        self, code: str, language: str = "python", timeout_ms: int = 60000
    ) -> dict[str, Any]:
        """Dispatch an asynchronous background job (<1ms HTTP 202 Accepted)."""
        return self._request(
            "POST",
            "/v1/jobs",
            payload={
                "sandbox_id": self.sandbox_id,
                "language": language,
                "code": code,
                "timeout_ms": timeout_ms,
            },
        )

    def get_job(self, job_id: str) -> dict[str, Any]:
        """Poll status and output of a background job."""
        return self._request("GET", f"/v1/jobs/{job_id}")

    def cancel_job(self, job_id: str) -> dict[str, Any]:
        """Cancel a running background job."""
        return self._request("DELETE", f"/v1/jobs/{job_id}")

    def close(self) -> None:
        """Terminate the pinned sandbox and return resources to the FastVM pool."""
        try:
            self._request("DELETE", f"/v1/sandboxes/{self.sandbox_id}", timeout_sec=5.0)
        except Exception:
            pass
