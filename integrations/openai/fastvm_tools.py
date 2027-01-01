"""
FastVM (Airbox) Tool Integration for OpenAI / ChatGPT (Chat Completions & Responses API).

Drop-in function-calling schemas (`FASTVM_OPENAI_TOOLS`) and dispatcher (`FastVMOpenAITools`)
so GPT-4o / o3 / Codex agents can execute code in sub-20ms Firecracker microVMs and fork
stateful branches.
"""

from __future__ import annotations

import json
from typing import Any

from integrations.mcp.fastvm_mcp_server import FastVMClient, TOOLS


def _to_openai_tools() -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    for t in TOOLS:
        out.append(
            {
                "type": "function",
                "function": {
                    "name": t["name"],
                    "description": t["description"],
                    "parameters": t["inputSchema"],
                },
            }
        )
    return out


FASTVM_OPENAI_TOOLS: list[dict[str, Any]] = _to_openai_tools()


class FastVMOpenAITools:
    """Executes OpenAI function tool calls against a FastVM (airboxd) server."""

    def __init__(self, base_url: str | None = None, api_key: str | None = None) -> None:
        self.client = FastVMClient(base_url=base_url, api_key=api_key)

    @property
    def tools(self) -> list[dict[str, Any]]:
        return FASTVM_OPENAI_TOOLS

    def handle_tool_call(self, name: str, arguments: str | dict[str, Any]) -> str:
        """Dispatch an OpenAI tool call and return a JSON string for the tool message content."""
        args = json.loads(arguments) if isinstance(arguments, str) else arguments
        result = self.client.call_tool(name, args)
        return json.dumps(result)
