package unit

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/sandbox"
	"github.com/sirupsen/logrus"
)

func TestPinnedSandboxRetainsTapAndAppearsInListSandboxes(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr, err := sandbox.NewManager(sandbox.Config{
		PoolSize:   4,
		OverlayDir: t.TempDir(),
	}, log)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	defer mgr.Close()

	if got := mgr.AvailableTaps(); got != 4 {
		t.Fatalf("expected 4 initial TAPs, got %d", got)
	}

	// Execute with explicit sandbox_id -> pins the sandbox
	resp, err := mgr.Execute(context.Background(), api.ExecuteRequest{
		SandboxID: "sbx-pinned-1",
		Language:  "python",
		Code:      "x = 42; print(x)",
		TimeoutMs: 3000,
	})
	if err != nil || resp.ExitCode != 0 {
		t.Fatalf("pinned execute failed: err=%v resp=%+v", err, resp)
	}

	// Pinned sandbox must retain its TAP device (not prematurely released!)
	if got := mgr.AvailableTaps(); got != 3 {
		t.Fatalf("expected 3 available TAPs while pinned sandbox is alive, got %d", got)
	}
	if got := mgr.ActiveCount(); got != 1 {
		t.Fatalf("expected ActiveCount == 1 for pinned sandbox, got %d", got)
	}

	list := mgr.ListSandboxes()
	if len(list) != 1 || list[0].ID != "sbx-pinned-1" || list[0].Status != "idle" {
		t.Fatalf("expected ListSandboxes to contain idle sbx-pinned-1, got %+v", list)
	}
	if list[0].TapDevice == "" || list[0].IPAddress == "" {
		t.Fatalf("expected TAP device and IP metadata on pinned sandbox, got %+v", list[0])
	}

	// Destroy sandbox -> TAP must be returned to the pool
	if err := mgr.DestroySandbox("sbx-pinned-1"); err != nil {
		t.Fatalf("DestroySandbox failed: %v", err)
	}
	if got := mgr.AvailableTaps(); got != 4 {
		t.Fatalf("expected 4 available TAPs after DestroySandbox, got %d", got)
	}
	if got := mgr.ActiveCount(); got != 0 {
		t.Fatalf("expected ActiveCount == 0 after DestroySandbox, got %d", got)
	}
}

func TestPinnedSandboxTTLReaper(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr, err := sandbox.NewManager(sandbox.Config{
		PoolSize:     4,
		OverlayDir:   t.TempDir(),
		PinnedTTL:    150 * time.Millisecond,
		ReapInterval: 30 * time.Millisecond,
	}, log)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	defer mgr.Close()

	_, err = mgr.Execute(context.Background(), api.ExecuteRequest{
		SandboxID: "sbx-ttl-1",
		Language:  "python",
		Code:      "print('hello')",
		TimeoutMs: 3000,
	})
	if err != nil {
		t.Fatalf("pinned execute failed: %v", err)
	}

	if mgr.ActiveCount() != 1 || mgr.AvailableTaps() != 3 {
		t.Fatalf("expected 1 active sandbox and 3 TAPs, got active=%d taps=%d", mgr.ActiveCount(), mgr.AvailableTaps())
	}

	// Wait for TTL reaper to evict the idle pinned sandbox
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.ActiveCount() == 0 && mgr.AvailableTaps() == 4 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected idle pinned sandbox to be reaped after TTL; active=%d taps=%d", mgr.ActiveCount(), mgr.AvailableTaps())
}

func TestJobTTLReaper(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr, err := sandbox.NewManager(sandbox.Config{
		PoolSize:     4,
		OverlayDir:   t.TempDir(),
		JobTTL:       150 * time.Millisecond,
		ReapInterval: 30 * time.Millisecond,
	}, log)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	defer mgr.Close()

	job, err := mgr.StartJob(api.ExecuteRequest{
		Language: "python",
		Code:     "print('done')",
	})
	if err != nil {
		t.Fatalf("StartJob failed: %v", err)
	}

	// Wait for job completion
	for i := 0; i < 100; i++ {
		j, err := mgr.GetJob(job.JobID)
		if err == nil && j.Status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Wait for TTL reaper to evict the completed job
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := mgr.GetJob(job.JobID); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected completed job %s to be evicted after JobTTL", job.JobID)
}

func TestPerSandboxConcurrencySerialization(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr, err := sandbox.NewManager(sandbox.Config{
		PoolSize:   6,
		OverlayDir: t.TempDir(),
	}, log)
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	defer mgr.Close()

	// Initialize shared state in pinned sandbox
	_, err = mgr.Execute(context.Background(), api.ExecuteRequest{
		SandboxID: "sbx-serial-1",
		Language:  "python",
		Code:      "counter = 0",
		TimeoutMs: 3000,
	})
	if err != nil {
		t.Fatalf("init execute failed: %v", err)
	}

	const workers = 5
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, execErr := mgr.Execute(context.Background(), api.ExecuteRequest{
				SandboxID: "sbx-serial-1",
				Language:  "python",
				Code:      "counter += 1",
				TimeoutMs: 3000,
			})
			if execErr != nil {
				errCh <- execErr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent execute error: %v", e)
	}

	// Verify all 5 increments were serialized with zero lost updates
	finalResp, err := mgr.Execute(context.Background(), api.ExecuteRequest{
		SandboxID: "sbx-serial-1",
		Language:  "python",
		Code:      "print(counter)",
		TimeoutMs: 3000,
	})
	if err != nil {
		t.Fatalf("final read failed: %v", err)
	}
	if strings.TrimSpace(finalResp.Stdout) != "5" {
		t.Fatalf("expected serialized counter == 5, got %q (stderr: %s)", finalResp.Stdout, finalResp.Stderr)
	}
}
