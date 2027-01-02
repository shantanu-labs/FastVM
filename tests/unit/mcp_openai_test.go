package unit

import (
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/sandbox"
	"github.com/sirupsen/logrus"
)

func TestMCPServerAndOpenAIToolsEndToEnd(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr, err := sandbox.NewManager(sandbox.Config{
		PoolSize:   10,
		OverlayDir: t.TempDir(),
	}, log)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	defer mgr.Close()

	const apiKey = "mcp-openai-secret-key"
	server := api.NewServerWithSecurity(mgr, log, api.SecurityConfig{
		APIKey:       apiKey,
		MaxBodyBytes: api.DefaultMaxBodyBytes,
	})
	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))

	pyTest := `
import json, os, subprocess, sys
repo_root, url, api_key = sys.argv[1], sys.argv[2], sys.argv[3]
sys.path.insert(0, repo_root)

# 1. Test MCP server over stdio JSON-RPC 2.0 (Claude / Antigravity / Cursor)
env = os.environ.copy()
env["SANDBOX_API_URL"] = url
env["AIRBOX_API_KEY"] = api_key
mcp_script = os.path.join(repo_root, "integrations", "mcp", "fastvm_mcp_server.py")

requests = [
    {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
    {"jsonrpc": "2.0", "method": "notifications/initialized"},
    {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
    {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {
        "name": "fastvm_execute",
        "arguments": {"sandbox_id": "mcp-parent", "language": "python", "code": "n = 21; print(n)"}
    }},
    {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {
        "name": "fastvm_branch",
        "arguments": {"parent_sandbox_id": "mcp-parent", "new_sandbox_id": "mcp-child"}
    }},
    {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {
        "name": "fastvm_execute",
        "arguments": {"sandbox_id": "mcp-child", "language": "python", "code": "n *= 2; print(n)"}
    }},
    {"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {"name": "fastvm_list_sandboxes", "arguments": {}}},
    {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {"name": "fastvm_destroy_sandbox", "arguments": {"sandbox_id": "mcp-child"}}},
    {"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": {"name": "fastvm_destroy_sandbox", "arguments": {"sandbox_id": "mcp-parent"}}},
]
stdin_payload = "\n".join(json.dumps(r) for r in requests) + "\n"
proc = subprocess.run([sys.executable, mcp_script], input=stdin_payload, text=True, capture_output=True, env=env, check=True)
responses = {r["id"]: r for r in (json.loads(line) for line in proc.stdout.strip().splitlines())}

assert responses[1]["result"]["serverInfo"]["name"] == "fastvm-mcp"
tool_names = [t["name"] for t in responses[2]["result"]["tools"]]
assert "fastvm_execute" in tool_names and "fastvm_branch" in tool_names and len(tool_names) == 8
assert responses[3]["result"]["isError"] is False
assert json.loads(responses[3]["result"]["content"][0]["text"])["stdout"].strip() == "21"
assert json.loads(responses[4]["result"]["content"][0]["text"])["sandbox_id"] == "mcp-child"
assert json.loads(responses[5]["result"]["content"][0]["text"])["stdout"].strip() == "42"
listed_ids = [s["id"] for s in json.loads(responses[6]["result"]["content"][0]["text"])]
assert "mcp-parent" in listed_ids and "mcp-child" in listed_ids

# 2. Test MCP server over Streamable HTTP (ChatGPT MCP Connector / OpenAI Responses API)
import socket, time, urllib.request, urllib.error
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
http_port = sock.getsockname()[1]
sock.close()

http_proc = subprocess.Popen(
    [sys.executable, mcp_script, "--http", "--host", "127.0.0.1", "--port", str(http_port)],
    env=env,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
)
try:
    for _ in range(40):
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{http_port}/healthz", timeout=1) as r:
                if r.status == 200:
                    break
        except Exception:
            time.sleep(0.05)

    # Unauthenticated POST /mcp must return 401
    bad_req = urllib.request.Request(
        f"http://127.0.0.1:{http_port}/mcp",
        data=json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/list"}).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    try:
        urllib.request.urlopen(bad_req, timeout=2)
        raise AssertionError("expected 401 on unauthenticated HTTP MCP")
    except urllib.error.HTTPError as e:
        assert e.code == 401, f"expected 401, got {e.code}"

    # Authenticated POST /mcp tools/call must succeed
    good_req = urllib.request.Request(
        f"http://127.0.0.1:{http_port}/mcp",
        data=json.dumps({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "tools/call",
            "params": {"name": "fastvm_execute", "arguments": {"language": "python", "code": "print('chatgpt-mcp-ok')"}},
        }).encode(),
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {api_key}"},
        method="POST",
    )
    with urllib.request.urlopen(good_req, timeout=5) as r:
        body = json.loads(r.read().decode())
        assert body["result"]["isError"] is False
        assert json.loads(body["result"]["content"][0]["text"])["stdout"].strip() == "chatgpt-mcp-ok"
finally:
    http_proc.terminate()
    http_proc.wait(timeout=5)

# 3. Test OpenAI / ChatGPT function-calling helper
from integrations.openai.fastvm_tools import FastVMOpenAITools, FASTVM_OPENAI_TOOLS
assert len(FASTVM_OPENAI_TOOLS) == 8
assert FASTVM_OPENAI_TOOLS[0]["type"] == "function"

oai = FastVMOpenAITools(base_url=url, api_key=api_key)
res = json.loads(oai.handle_tool_call("fastvm_execute", json.dumps({"language": "python", "code": "print('gpt-ok')"})))
assert res["stdout"].strip() == "gpt-ok"

print("MCP_AND_OPENAI_INTEGRATIONS_OK")
`

	cmd := exec.Command("python3", "-c", pyTest, repoRoot, ts.URL, apiKey)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("MCP & OpenAI integration test failed: %v\nOutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "MCP_AND_OPENAI_INTEGRATIONS_OK") {
		t.Fatalf("expected MCP_AND_OPENAI_INTEGRATIONS_OK, got:\n%s", string(out))
	}
}
