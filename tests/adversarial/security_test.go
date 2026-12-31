package adversarial

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/sandbox"
	"github.com/sirupsen/logrus"
)

func setupTestManager(t *testing.T) *sandbox.SandboxManager {
	log := logrus.New()
	log.SetLevel(logrus.WarnLevel)

	kernelPath := "assets/vmlinux"
	rootfsPath := "assets/rootfs.ext4"
	if _, err := os.Stat(kernelPath); os.IsNotExist(err) {
		if _, err2 := os.Stat("../../assets/vmlinux"); err2 == nil {
			kernelPath = "../../assets/vmlinux"
			rootfsPath = "../../assets/rootfs.ext4"
		}
	}

	cfg := sandbox.Config{
		KernelPath: kernelPath,
		RootfsPath: rootfsPath,
		PoolSize:   4,
	}

	mgr, err := sandbox.NewManager(cfg, log)
	if err != nil {
		t.Fatalf("failed to create test manager: %v", err)
	}
	return mgr
}

// TestAdversarialTimeout verifies that rogue sleep commands are terminated promptly.
func TestAdversarialTimeout(t *testing.T) {
	mgr := setupTestManager(t)
	defer mgr.Close()

	ctx := context.Background()
	req := api.ExecuteRequest{
		Language:  "python",
		Code:      "import time\ntime.sleep(60)\n",
		TimeoutMs: 500, // 500ms max timeout limit
	}

	start := time.Now()
	resp, err := mgr.Execute(ctx, req)
	duration := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected execution error: %v", err)
	}

	if !resp.IsTimeout {
		t.Errorf("expected execution to be marked as timeout, got: %+v", resp)
	}

	if duration > 3*time.Second {
		t.Errorf("execution was not terminated promptly, took %v", duration)
	}
}

// TestAdversarialExitCode verifies that non-zero exit codes are captured cleanly.
func TestAdversarialExitCode(t *testing.T) {
	mgr := setupTestManager(t)
	defer mgr.Close()

	ctx := context.Background()
	req := api.ExecuteRequest{
		Language:  "python",
		Code:      "import sys\nsys.exit(42)\n",
		TimeoutMs: 2000,
	}

	resp, err := mgr.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execution error: %v", err)
	}

	if resp.ExitCode != 42 {
		t.Errorf("expected exit code 42, got %d", resp.ExitCode)
	}
}

// TestAdversarialStderrCapture verifies that error exceptions are returned to caller.
func TestAdversarialStderrCapture(t *testing.T) {
	mgr := setupTestManager(t)
	defer mgr.Close()

	ctx := context.Background()
	req := api.ExecuteRequest{
		Language:  "python",
		Code:      "raise ValueError('malicious payload detected')",
		TimeoutMs: 2000,
	}

	resp, err := mgr.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execution error: %v", err)
	}

	if resp.ExitCode == 0 {
		t.Errorf("expected non-zero exit code on python exception")
	}

	if len(resp.Stderr) == 0 {
		t.Errorf("expected exception in stderr, got empty")
	}
}

// TestAdversarialCrossRequestStateIsolation verifies that stateless requests do not leak
// Python globals or environment variables to subsequent requests.
func TestAdversarialCrossRequestStateIsolation(t *testing.T) {
	mgr := setupTestManager(t)
	defer mgr.Close()

	ctx := context.Background()

	// Request 1: mutate Python globals and environment
	req1 := api.ExecuteRequest{
		Language:  "python",
		Code:      "import os\nsecret_token = 'tenant-a-secret'\nos.environ['TENANT_A_SECRET'] = 'leaked'\nprint('ok')",
		Env:       map[string]string{"INJECTED_SECRET": "alpha-123"},
		TimeoutMs: 3000,
	}
	resp1, err := mgr.Execute(ctx, req1)
	if err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}
	if resp1.ExitCode != 0 {
		t.Fatalf("request 1 non-zero exit (%d): %s", resp1.ExitCode, resp1.Stderr)
	}

	// Request 2: verify neither globals nor env leaked from Request 1
	req2 := api.ExecuteRequest{
		Language: "python",
		Code: strings.Join([]string{
			"import os",
			"assert 'secret_token' not in globals(), 'global variable leaked across requests!'",
			"assert os.environ.get('TENANT_A_SECRET') is None, 'os.environ mutated across requests!'",
			"assert os.environ.get('INJECTED_SECRET') is None, 'request env leaked across requests!'",
			"print('isolated')",
		}, "\n"),
		TimeoutMs: 3000,
	}
	resp2, err := mgr.Execute(ctx, req2)
	if err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}
	if resp2.ExitCode != 0 || strings.TrimSpace(resp2.Stdout) != "isolated" {
		t.Fatalf("cross-request isolation violated: exit=%d stdout=%q stderr=%q",
			resp2.ExitCode, resp2.Stdout, resp2.Stderr)
	}
}
