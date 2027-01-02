# FastVM Integrations: Claude, Antigravity, ChatGPT / OpenAI & Cursor

FastVM ships a **zero-dependency MCP server** (`integrations/mcp/fastvm_mcp_server.py`) plus native **OpenAI / ChatGPT** tool schemas so any modern AI coding assistant can execute code in sub-20ms hardware-isolated Firecracker microVMs and branch sandbox state mid-task.

---

## 1. Claude Code & Claude Desktop (MCP)

### Claude Code (1-line setup)
```bash
claude mcp add fastvm \
  -e SANDBOX_API_URL=http://localhost:8080 \
  -e AIRBOX_API_KEY=your-secret-key \
  -- python3 /absolute/path/to/FastVM/integrations/mcp/fastvm_mcp_server.py
```

### Claude Desktop (`~/Library/Application Support/Claude/claude_desktop_config.json`)
```json
{
  "mcpServers": {
    "fastvm": {
      "command": "python3",
      "args": ["/absolute/path/to/FastVM/integrations/mcp/fastvm_mcp_server.py"],
      "env": {
        "SANDBOX_API_URL": "http://localhost:8080",
        "AIRBOX_API_KEY": "your-secret-key"
      }
    }
  }
}
```

---

## 2. Google Antigravity (MCP)

Add FastVM to your Antigravity MCP server configuration (`~/.gemini/antigravity/mcp_config.json`):

```json
{
  "mcpServers": {
    "fastvm": {
      "command": "python3",
      "args": ["/absolute/path/to/FastVM/integrations/mcp/fastvm_mcp_server.py"],
      "env": {
        "SANDBOX_API_URL": "http://localhost:8080",
        "AIRBOX_API_KEY": "your-secret-key"
      }
    }
  }
}
```

Once connected, Antigravity can directly invoke `fastvm_execute`, `fastvm_branch`, `fastvm_start_job`, `fastvm_get_job`, `fastvm_list_sandboxes`, and `fastvm_destroy_sandbox`.

---

## 3. OpenAI Codex CLI (MCP)

### 1-line setup
```bash
codex mcp add fastvm \
  --env SANDBOX_API_URL=http://localhost:8080 \
  --env AIRBOX_API_KEY=your-secret-key \
  -- python3 /absolute/path/to/FastVM/integrations/mcp/fastvm_mcp_server.py
```

Or add directly to `~/.codex/config.toml`:
```toml
[mcp_servers.fastvm]
command = "python3"
args = ["/absolute/path/to/FastVM/integrations/mcp/fastvm_mcp_server.py"]

[mcp_servers.fastvm.env]
SANDBOX_API_URL = "http://localhost:8080"
AIRBOX_API_KEY = "your-secret-key"
```

---

## 4. ChatGPT (Native MCP Connector, Custom GPTs & OpenAI Python SDK)

### Option A: ChatGPT Native MCP Connector (Streamable HTTP)
ChatGPT's MCP connector connects over HTTPS (Streamable HTTP):
```bash
export SANDBOX_API_URL="http://localhost:8080"
export AIRBOX_API_KEY="your-secret-key"
python3 integrations/mcp/fastvm_mcp_server.py --http --host 0.0.0.0 --port 8081
```
Expose `http://localhost:8081/mcp` over HTTPS (e.g., `cloudflared tunnel --url http://localhost:8081` or Caddy/Nginx), then in **ChatGPT → Settings → Apps & Connectors → Developer Mode → Create**:
* **MCP Server URL:** `https://<your-https-host>/mcp`
* **Authentication:** Bearer Token (`your-secret-key`)

### Option B: ChatGPT Custom GPT Actions
1. Expose your `airboxd` endpoint over HTTPS with `--api-key`.
2. In **ChatGPT → Create a GPT → Configure → Actions → Import**, paste [`integrations/openai/openapi.yaml`](../openai/openapi.yaml).
3. Under **Authentication**, choose **API Key → Bearer** and enter your `AIRBOX_API_KEY`.

### Option C: OpenAI Python SDK (Function Calling)
```python
from openai import OpenAI
from integrations.openai.fastvm_tools import FastVMOpenAITools

client = OpenAI()
fastvm = FastVMOpenAITools(base_url="http://localhost:8080", api_key="your-secret-key")

resp = client.chat.completions.create(
    model="gpt-4o",
    messages=[{"role": "user", "content": "Run a Python benchmark in FastVM and print the kernel version."}],
    tools=fastvm.tools,
)

for call in resp.choices[0].message.tool_calls or []:
    output = fastvm.handle_tool_call(call.function.name, call.function.arguments)
    print(output)
```

---

## Exposed MCP & OpenAI Tools

| Tool | Purpose |
| :--- | :--- |
| `fastvm_execute` | Execute Python, Bash, sh, or Node.js in a Firecracker microVM (stateless or pinned `sandbox_id`) |
| `fastvm_branch` | CoW fork a pinned microVM (`/workspace` + Python state) for parallel patch testing |
| `fastvm_start_job` | Dispatch non-blocking background builds/tests (`<1ms` HTTP 202) |
| `fastvm_get_job` | Poll status, stdout, stderr, and exit code of a background job |
| `fastvm_cancel_job` | Terminate a running background job |
| `fastvm_list_sandboxes` | List active and idle pinned microVMs |
| `fastvm_destroy_sandbox` | Terminate a pinned or branched microVM and release resources |
| `fastvm_health` | Inspect hypervisor driver, KVM availability, and TAP pool capacity |
