package unit

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/sandbox"
	"github.com/sirupsen/logrus"
)

func TestOpenHandsStatefulLifecycleAndMCTSBranching(t *testing.T) {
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

	server := api.NewServer(mgr, log)
	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	execReq := func(sbxID, lang, code string) api.ExecuteResponse {
		t.Helper()
		body, _ := json.Marshal(api.ExecuteRequest{
			SandboxID: sbxID,
			Language:  lang,
			Code:      code,
			TimeoutMs: 5000,
		})
		resp, err := http.Post(ts.URL+"/v1/execute", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /v1/execute failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected status %d", resp.StatusCode)
		}
		var out api.ExecuteResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		return out
	}

	// 1. Initialize stateful Python session in pinned OpenHands sandbox
	res1 := execReq("oh-session-1", "python", "step = 4; plan = ['build', 'test']")
	if res1.ExitCode != 0 {
		t.Fatalf("step 1 failed: %+v", res1)
	}

	// 2. Interleave a Bash command on the SAME pinned sandbox ID
	resBash := execReq("oh-session-1", "bash", "echo -n 'bash-ok'")
	if resBash.ExitCode != 0 || resBash.Stdout != "bash-ok" {
		t.Fatalf("expected bash-ok on pinned sandbox, got %q (exit %d, stderr %q)", resBash.Stdout, resBash.ExitCode, resBash.Stderr)
	}

	// 3. Branch parent sandbox into an MCTS child branch
	branchBody, _ := json.Marshal(api.BranchRequest{NewSandboxID: "oh-mcts-branch-1"})
	bResp, err := http.Post(ts.URL+"/v1/sandboxes/oh-session-1/branch", "application/json", bytes.NewReader(branchBody))
	if err != nil {
		t.Fatalf("branch request failed: %v", err)
	}
	defer bResp.Body.Close()
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on branch, got %d", bResp.StatusCode)
	}

	// 4. Mutate state in child branch
	resBranch := execReq("oh-mcts-branch-1", "python", "step += 10; plan.append('deploy'); print(step, len(plan))")
	if strings.TrimSpace(resBranch.Stdout) != "14 3" {
		t.Fatalf("expected branched state '14 3', got %q (stderr: %s)", resBranch.Stdout, resBranch.Stderr)
	}

	// 5. Verify parent sandbox state was not mutated by child branch
	resParent := execReq("oh-session-1", "python", "print(step, len(plan))")
	if strings.TrimSpace(resParent.Stdout) != "4 2" {
		t.Fatalf("expected parent state '4 2' to remain isolated, got %q", resParent.Stdout)
	}

	// 6. Terminate sandboxes via DELETE /v1/sandboxes/{id}
	for _, id := range []string{"oh-mcts-branch-1", "oh-session-1"} {
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/sandboxes/"+id, nil)
		delResp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("DELETE /v1/sandboxes/%s failed: %v", id, err)
		}
		delResp.Body.Close()
		if delResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on DELETE /v1/sandboxes/%s, got %d", id, delResp.StatusCode)
		}
	}
}

func TestOpenHandsPythonAdapterAndMCTSDemo(t *testing.T) {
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

	server := api.NewServer(mgr, log)
	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	demoScript := filepath.Join("..", "..", "integrations", "openhands", "examples", "mcts_branching_demo.py")
	cmd := exec.Command("python3", demoScript, "--url", ts.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("OpenHands MCTS demo script failed: %v\nOutput:\n%s", err, string(out))
	}

	outputStr := string(out)
	if !strings.Contains(outputStr, "[oh-branch-patch-2] -> PASS") {
		t.Errorf("expected oh-branch-patch-2 to PASS in demo output, got:\n%s", outputStr)
	}
	if !strings.Contains(outputStr, "Winning MCTS branch selected: oh-branch-patch-2") {
		t.Errorf("expected winning branch oh-branch-patch-2, got:\n%s", outputStr)
	}
}

func TestOpenHandsAPIKeyAuthAndFileOperations(t *testing.T) {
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

	const testAPIKey = "oh-secret-test-key"
	server := api.NewServerWithSecurity(mgr, log, api.SecurityConfig{
		APIKey:       testAPIKey,
		MaxBodyBytes: api.DefaultMaxBodyBytes,
	})
	ts := httptest.NewServer(server.Routes())
	defer ts.Close()

	workDir := t.TempDir()
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))

	pyTest := `
import os, pathlib, sys, tempfile, zipfile
sys.path.insert(0, sys.argv[1])
from integrations.openhands import (
    FastVMRuntime,
    FileEditAction,
    FileReadAction,
    FileWriteAction,
    IPythonRunCellAction,
)

url = sys.argv[2]
api_key = sys.argv[3]
work_dir = pathlib.Path(sys.argv[4])

# 1. Verify unauthenticated runtime is rejected with HTTP 401
unauth = FastVMRuntime(base_url=url, api_key="")
try:
    unauth.connect_sync()
    raise AssertionError("expected 401 for unauthenticated FastVMRuntime")
except RuntimeError as e:
    assert "401" in str(e), f"expected 401 error, got: {e}"

# 2. Verify authenticated runtime works via AIRBOX_API_KEY env var & propagates key to branch()
os.environ["AIRBOX_API_KEY"] = api_key
rt = FastVMRuntime(base_url=url, sandbox_id="oh-auth-test")
try:
    rt.connect_sync()
    rt.run_ipython(IPythonRunCellAction(code="val = 10"))
    child = rt.branch("oh-auth-branch")
    try:
        obs = child.run_ipython(IPythonRunCellAction(code="val += 5; print(val)"))
        assert obs.content.strip() == "15", f"unexpected branch output: {obs.content!r}"
    finally:
        child.close()

    # 3. Verify write, edit (old_str/new_str), read, list_files
    target_file = str(work_dir / "app.py")
    rt.write(FileWriteAction(path=target_file, content="def greet():\n    return 'hello'\n"))
    edit_obs = rt.edit(FileEditAction(path=target_file, old_str="'hello'", new_str="'fastvm'"))
    assert "'fastvm'" in edit_obs.content, f"edit failed: {edit_obs}"
    read_obs = rt.read(FileReadAction(path=target_file))
    assert "'fastvm'" in read_obs.content, f"read failed: {read_obs}"

    entries = rt.list_files(str(work_dir))
    assert "app.py" in entries, f"app.py missing from list_files: {entries}"

    # 4. Verify copy_to (recursive directory) and copy_from (returns valid .zip)
    src_dir = pathlib.Path(tempfile.mkdtemp(prefix="oh-src-"))
    (src_dir / "nested").mkdir()
    (src_dir / "nested" / "data.txt").write_text("copied-content")
    dest_dir = str(work_dir / "copied")
    rt.copy_to(str(src_dir), dest_dir, recursive=True)

    zip_path = rt.copy_from(dest_dir)
    try:
        with zipfile.ZipFile(zip_path, "r") as zf:
            names = zf.namelist()
            assert "nested/data.txt" in names, f"missing nested/data.txt in {names}"
            assert zf.read("nested/data.txt").decode() == "copied-content"
    finally:
        zip_path.unlink(missing_ok=True)
finally:
    rt.close()

print("OPENHANDS_AUTH_AND_FS_OK")
`

	cmd := exec.Command("python3", "-c", pyTest, repoRoot, ts.URL, testAPIKey, workDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("OpenHands auth & file ops test failed: %v\nOutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "OPENHANDS_AUTH_AND_FS_OK") {
		t.Fatalf("expected OPENHANDS_AUTH_AND_FS_OK, got:\n%s", string(out))
	}
}
