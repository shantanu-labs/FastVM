package sandbox

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/network"
	"github.com/shantanuroy/airbox/pkg/storage"
	"github.com/sirupsen/logrus"
)

const (
	defaultPinnedTTL    = 15 * time.Minute
	defaultJobTTL       = 30 * time.Minute
	defaultReapInterval = 30 * time.Second
)

// SandboxManager coordinates hypervisors, network pools, overlay storage, and sandbox lifecycles.
type SandboxManager struct {
	hypervisor        Hypervisor
	netPool           network.NetworkPool
	overlayMgr        *storage.OverlayManager
	logger            *logrus.Logger
	kernelPath        string
	rootfsPath        string
	defaultVcpuCount  int64
	defaultMemSizeMib int64
	pinnedTTL         time.Duration
	jobTTL            time.Duration

	mu              sync.RWMutex
	sandboxes       map[string]*activeEntry
	pinnedInstances map[string]*pinnedEntry
	jobs            map[string]*api.JobInfo
	jobCancels      map[string]context.CancelFunc

	stopReaper chan struct{}
	reaperDone chan struct{}
	closeOnce  sync.Once
}

type activeEntry struct {
	instance  Instance
	tap       *network.TapDevice
	createdAt time.Time
}

type pinnedEntry struct {
	instance   Instance
	tap        *network.TapDevice
	createdAt  time.Time
	lastUsedAt time.Time
	execMu     sync.Mutex
}

// Config holds SandboxManager setup arguments.
type Config struct {
	KernelPath        string
	RootfsPath        string
	OverlayDir        string
	PoolSize          int
	WarmPoolSize      int
	DefaultVcpuCount  int64
	DefaultMemSizeMib int64
	PinnedTTL         time.Duration
	JobTTL            time.Duration
	ReapInterval      time.Duration
	Jailer            JailerConfig
}

// NewManager initializes a new SandboxManager.
func NewManager(cfg Config, logger *logrus.Logger) (*SandboxManager, error) {
	hyp := NewHypervisor(logger)

	if jailerCfg, ok := hyp.(interface {
		ConfigureJailer(JailerConfig)
	}); ok {
		jailerCfg.ConfigureJailer(cfg.Jailer)
	}

	tapUID, tapGID := 0, 0
	if cfg.Jailer.Enabled {
		tapUID = cfg.Jailer.UID
		if tapUID <= 0 {
			tapUID = 1000
		}
		tapGID = cfg.Jailer.GID
		if tapGID <= 0 {
			tapGID = 1000
		}
		if cfg.OverlayDir == "" {
			chrootBase := cfg.Jailer.ChrootBaseDir
			if chrootBase == "" {
				chrootBase = "/srv/jailer"
			}
			cfg.OverlayDir = filepath.Join(chrootBase, "overlays")
		}
	}

	pool, err := network.NewNetlinkPoolWithOwner(cfg.PoolSize, tapUID, tapGID, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to init network pool: %w", err)
	}

	overlayMgr, err := storage.NewOverlayManager(cfg.RootfsPath, cfg.OverlayDir)
	if err != nil {
		return nil, fmt.Errorf("failed to init overlay manager: %w", err)
	}

	vcpus := cfg.DefaultVcpuCount
	if vcpus <= 0 {
		vcpus = 1
	}
	memMib := cfg.DefaultMemSizeMib
	if memMib <= 0 {
		memMib = 256
	}
	pinnedTTL := cfg.PinnedTTL
	if pinnedTTL <= 0 {
		pinnedTTL = defaultPinnedTTL
	}
	jobTTL := cfg.JobTTL
	if jobTTL <= 0 {
		jobTTL = defaultJobTTL
	}
	reapInterval := cfg.ReapInterval
	if reapInterval <= 0 {
		reapInterval = defaultReapInterval
		if pinnedTTL < reapInterval {
			reapInterval = pinnedTTL / 2
		}
		if jobTTL < reapInterval {
			reapInterval = jobTTL / 2
		}
		if reapInterval < 10*time.Millisecond {
			reapInterval = 10 * time.Millisecond
		}
	}

	if prewarmer, ok := hyp.(interface {
		Prewarm(kernelPath, baseRootfs string, netPool network.NetworkPool, count int)
	}); ok {
		warmCount := cfg.WarmPoolSize
		if cfg.PoolSize > 0 && warmCount > cfg.PoolSize/2 {
			warmCount = cfg.PoolSize / 2
		}
		prewarmer.Prewarm(cfg.KernelPath, cfg.RootfsPath, pool, warmCount)
	}

	mgr := &SandboxManager{
		hypervisor:        hyp,
		netPool:           pool,
		overlayMgr:        overlayMgr,
		logger:            logger,
		kernelPath:        cfg.KernelPath,
		rootfsPath:        cfg.RootfsPath,
		defaultVcpuCount:  vcpus,
		defaultMemSizeMib: memMib,
		pinnedTTL:         pinnedTTL,
		jobTTL:            jobTTL,
		sandboxes:         make(map[string]*activeEntry),
		pinnedInstances:   make(map[string]*pinnedEntry),
		jobs:              make(map[string]*api.JobInfo),
		jobCancels:        make(map[string]context.CancelFunc),
		stopReaper:        make(chan struct{}),
		reaperDone:        make(chan struct{}),
	}

	go mgr.reapLoop(reapInterval)
	return mgr, nil
}

// reapLoop periodically evicts idle pinned sandboxes and expired completed jobs
// to prevent unbounded memory, TAP, and rootfs leaks.
func (m *SandboxManager) reapLoop(interval time.Duration) {
	defer close(m.reaperDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopReaper:
			return
		case now := <-ticker.C:
			m.reapExpired(now)
		}
	}
}

func (m *SandboxManager) reapExpired(now time.Time) {
	var expiredSandboxes []struct {
		id    string
		entry *pinnedEntry
	}

	m.mu.Lock()
	for id, entry := range m.pinnedInstances {
		// Never reap a sandbox that is actively executing a request
		if _, active := m.sandboxes[id]; active {
			continue
		}
		if now.Sub(entry.lastUsedAt) >= m.pinnedTTL {
			expiredSandboxes = append(expiredSandboxes, struct {
				id    string
				entry *pinnedEntry
			}{id: id, entry: entry})
			delete(m.pinnedInstances, id)
		}
	}

	for jobID, job := range m.jobs {
		if job.CompletedAt != nil && now.Sub(*job.CompletedAt) >= m.jobTTL {
			delete(m.jobs, jobID)
			delete(m.jobCancels, jobID)
		}
	}
	m.mu.Unlock()

	for _, exp := range expiredSandboxes {
		exp.entry.execMu.Lock()
		_ = exp.entry.instance.Stop()
		if exp.entry.tap != nil {
			m.netPool.ReleaseTap(exp.entry.tap)
		}
		_ = m.overlayMgr.RemoveOverlay(exp.id)
		exp.entry.execMu.Unlock()
		m.logger.Infof("Reaped idle pinned sandbox %s (exceeded TTL %v)", exp.id, m.pinnedTTL)
	}
}

func clampVcpuCount(req, def int64) int64 {
	v := req
	if v <= 0 {
		v = def
	}
	if v < 1 {
		v = 1
	}
	if v > 8 {
		v = 8
	}
	return v
}

func clampMemSizeMib(req, def int64) int64 {
	mem := req
	if mem <= 0 {
		mem = def
	}
	if mem < 128 {
		mem = 128
	}
	if mem > 4096 {
		mem = 4096
	}
	return mem
}

// Execute orchestrates the sub-100ms execution flow.
func (m *SandboxManager) Execute(ctx context.Context, req api.ExecuteRequest) (*api.ExecuteResponse, error) {
	sandboxID := req.SandboxID
	isExplicitSandbox := sandboxID != ""
	if sandboxID == "" {
		sandboxID = "sbx-" + uuid.New().String()[:8]
	}

	timeout := 10 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}

	// If targeting an explicitly pinned or branched sandbox, serialize execution on its bound instance
	if isExplicitSandbox {
		m.mu.RLock()
		pinned, hasPinned := m.pinnedInstances[sandboxID]
		m.mu.RUnlock()

		if hasPinned && pinned != nil && pinned.instance != nil {
			pinned.execMu.Lock()
			defer pinned.execMu.Unlock()

			// Refresh lastUsedAt before and after execution
			m.mu.Lock()
			pinned.lastUsedAt = time.Now()
			m.mu.Unlock()

			execCtx, execCancel := context.WithTimeout(ctx, timeout)
			defer execCancel()
			var (
				resp *api.ExecuteResponse
				err  error
			)
			if langExec, ok := pinned.instance.(interface {
				ExecuteLang(ctx context.Context, language, code, stdin string, env map[string]string) (*api.ExecuteResponse, error)
			}); ok {
				resp, err = langExec.ExecuteLang(execCtx, req.Language, req.Code, req.Stdin, req.Env)
			} else {
				resp, err = pinned.instance.Execute(execCtx, req.Code, req.Stdin, req.Env)
			}

			m.mu.Lock()
			pinned.lastUsedAt = time.Now()
			m.mu.Unlock()

			if err != nil {
				if execCtx.Err() == context.DeadlineExceeded {
					return &api.ExecuteResponse{
						SandboxID: sandboxID,
						IsTimeout: true,
						Error:     "execution exceeded timeout threshold",
					}, nil
				}
				return nil, fmt.Errorf("execution failed: %w", err)
			}
			resp.SandboxID = sandboxID
			return resp, nil
		}
	}

	// 1. Acquire pre-warmed TAP device (zero-CLI)
	tap, err := m.netPool.AcquireTap()
	if err != nil {
		return nil, fmt.Errorf("network allocation failed: %w", err)
	}
	releaseTapOnExit := true
	defer func() {
		if releaseTapOnExit {
			m.netPool.ReleaseTap(tap)
		}
	}()

	// 2. Register snapshot rootfs overlay
	overlayPath, err := m.overlayMgr.CreateOverlay(sandboxID)
	if err != nil {
		return nil, fmt.Errorf("storage overlay failed: %w", err)
	}
	removeOverlayOnExit := true
	defer func() {
		if removeOverlayOnExit {
			_ = m.overlayMgr.RemoveOverlay(sandboxID)
		}
	}()

	// 3. Configure boot context.
	// Pinned sandboxes must outlive the triggering HTTP request, so use context.Background()
	// instead of deriving from the request ctx (which cancels on HTTP response).
	var bootCtx context.Context
	var bootCancel context.CancelFunc
	if isExplicitSandbox {
		bootCtx = context.Background()
	} else {
		bootCtx, bootCancel = context.WithCancel(ctx)
		defer bootCancel()
	}

	// 4. Assemble MicroVM Options
	opts := SandboxOpts{
		SandboxID:  sandboxID,
		KernelPath: m.kernelPath,
		RootfsPath: overlayPath,
		TapDevice:  tap,
		VcpuCount:  clampVcpuCount(req.VcpuCount, m.defaultVcpuCount),
		MemSizeMib: clampMemSizeMib(req.MemSizeMib, m.defaultMemSizeMib),
		Timeout:    timeout,
		Language:   req.Language,
		Code:       req.Code,
		Stdin:      req.Stdin,
		Env:        req.Env,
	}

	// 5. Boot / Restore microVM
	inst, err := m.hypervisor.Start(bootCtx, opts)
	if err != nil {
		return nil, fmt.Errorf("hypervisor boot failed: %w", err)
	}

	now := time.Now()
	var pinned *pinnedEntry
	m.mu.Lock()
	m.sandboxes[sandboxID] = &activeEntry{
		instance:  inst,
		tap:       tap,
		createdAt: now,
	}
	if isExplicitSandbox {
		// Transfer TAP and overlay ownership to the pinnedEntry so they are NOT freed
		// while the pinned microVM is still alive.
		releaseTapOnExit = false
		removeOverlayOnExit = false
		pinned = &pinnedEntry{
			instance:   inst,
			tap:        tap,
			createdAt:  now,
			lastUsedAt: now,
		}
		m.pinnedInstances[sandboxID] = pinned
	}
	m.mu.Unlock()

	if pinned != nil {
		pinned.execMu.Lock()
		defer pinned.execMu.Unlock()
	}

	defer func() {
		m.mu.Lock()
		delete(m.sandboxes, sandboxID)
		p, stillPinned := m.pinnedInstances[sandboxID]
		if stillPinned && p != nil {
			p.lastUsedAt = time.Now()
		}
		m.mu.Unlock()
		if !stillPinned {
			_ = inst.Stop()
		}
	}()

	// 6. Execute payload inside guest over VSOCK with execution timeout
	execCtx, execCancel := context.WithTimeout(ctx, timeout)
	defer execCancel()
	resp, err := inst.Execute(execCtx, req.Code, req.Stdin, req.Env)
	if err != nil {
		if execCtx.Err() == context.DeadlineExceeded {
			return &api.ExecuteResponse{
				SandboxID: sandboxID,
				IsTimeout: true,
				Error:     "execution exceeded timeout threshold",
			}, nil
		}
		return nil, fmt.Errorf("execution failed: %w", err)
	}

	return resp, nil
}

// Branch snapshots a parent sandbox microVM and creates an isolated copy-on-write branch.
func (m *SandboxManager) Branch(ctx context.Context, parentID string, newID string) (*api.BranchResponse, error) {
	start := time.Now()
	if newID == "" {
		newID = "sbx-branch-" + uuid.New().String()[:8]
	}

	m.mu.RLock()
	var parentInst Instance
	var parentPinned *pinnedEntry
	if p, ok := m.pinnedInstances[parentID]; ok {
		parentPinned = p
		parentInst = p.instance
	} else if entry, ok := m.sandboxes[parentID]; ok {
		parentInst = entry.instance
	}
	m.mu.RUnlock()

	if parentInst == nil {
		return nil, fmt.Errorf("sandbox %s not found", parentID)
	}

	if parentPinned != nil {
		parentPinned.execMu.Lock()
		defer parentPinned.execMu.Unlock()
	}

	branchedInst, err := parentInst.Branch(ctx, newID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	m.mu.Lock()
	if parentPinned != nil {
		parentPinned.lastUsedAt = now
	} else {
		m.pinnedInstances[parentID] = &pinnedEntry{
			instance:   parentInst,
			createdAt:  now,
			lastUsedAt: now,
		}
	}
	m.pinnedInstances[newID] = &pinnedEntry{
		instance:   branchedInst,
		createdAt:  now,
		lastUsedAt: now,
	}
	m.mu.Unlock()

	dur := time.Since(start).Milliseconds()
	if dur == 0 {
		dur = 1
	}

	snapPath := ""
	memPath := ""
	if m.hypervisor.Name() == "firecracker" {
		snapPath = fmt.Sprintf("/dev/shm/airbox-overlays/snap-%s.vmstate", newID)
		memPath = fmt.Sprintf("/dev/shm/airbox-overlays/snap-%s.mem", newID)
	}

	return &api.BranchResponse{
		ParentSandboxID: parentID,
		SandboxID:       newID,
		Driver:          m.hypervisor.Name(),
		SnapshotPath:    snapPath,
		MemoryPath:      memPath,
		DurationMs:      dur,
	}, nil
}

// StartJob launches an asynchronous background job inside a microVM and returns immediately (<1ms).
func (m *SandboxManager) StartJob(req api.ExecuteRequest) (*api.JobInfo, error) {
	jobID := "job-" + uuid.New().String()[:8]
	sandboxID := req.SandboxID
	if sandboxID == "" {
		sandboxID = "sbx-" + uuid.New().String()[:8]
	}

	if req.TimeoutMs <= 0 {
		req.TimeoutMs = 60000 // default 60s timeout for background agent jobs
	}
	req.SandboxID = sandboxID
	req.Async = false

	now := time.Now()
	job := &api.JobInfo{
		JobID:     jobID,
		SandboxID: sandboxID,
		Language:  req.Language,
		Status:    "running",
		CreatedAt: now,
	}

	jobCtx, cancel := context.WithCancel(context.Background())

	m.mu.Lock()
	m.jobs[jobID] = job
	m.jobCancels[jobID] = cancel
	cp := *job
	m.mu.Unlock()

	go func() {
		defer cancel()
		start := time.Now()
		resp, err := m.Execute(jobCtx, req)
		completedAt := time.Now()
		dur := completedAt.Sub(start).Milliseconds()
		if dur == 0 {
			dur = 1
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.jobCancels, jobID)

		if job.Status == "cancelled" {
			job.CompletedAt = &completedAt
			job.DurationMs = dur
			return
		}

		job.CompletedAt = &completedAt
		job.DurationMs = dur
		if err != nil {
			if jobCtx.Err() == context.Canceled {
				job.Status = "cancelled"
				return
			}
			job.Status = "failed"
			job.Error = err.Error()
			return
		}

		job.Stdout = resp.Stdout
		job.Stderr = resp.Stderr
		job.ExitCode = resp.ExitCode
		job.IsTimeout = resp.IsTimeout
		job.Error = resp.Error
		if resp.DurationMs > 0 {
			job.DurationMs = resp.DurationMs
		}

		switch {
		case resp.IsTimeout:
			job.Status = "timeout"
		case resp.ExitCode != 0:
			job.Status = "failed"
		default:
			job.Status = "completed"
		}
	}()

	return &cp, nil
}

// GetJob retrieves a snapshot of a background job's status and output.
func (m *SandboxManager) GetJob(jobID string) (*api.JobInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	job, ok := m.jobs[jobID]
	if !ok {
		return nil, fmt.Errorf("job %s not found", jobID)
	}
	cp := *job
	return &cp, nil
}

// ListJobs returns all tracked background jobs.
func (m *SandboxManager) ListJobs() []*api.JobInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*api.JobInfo, 0, len(m.jobs))
	for _, j := range m.jobs {
		cp := *j
		out = append(out, &cp)
	}
	return out
}

// CancelJob terminates a running background job.
func (m *SandboxManager) CancelJob(jobID string) (*api.JobInfo, error) {
	m.mu.Lock()
	job, ok := m.jobs[jobID]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("job %s not found", jobID)
	}
	cancel, hasCancel := m.jobCancels[jobID]
	if job.Status == "running" {
		now := time.Now()
		job.Status = "cancelled"
		job.CompletedAt = &now
	}
	cp := *job
	m.mu.Unlock()

	if hasCancel && cancel != nil {
		cancel()
	}
	return &cp, nil
}

// HypervisorName returns the name of the active hypervisor driver.
func (m *SandboxManager) HypervisorName() string {
	return m.hypervisor.Name()
}

// KvmAvailable checks if KVM is ready.
func (m *SandboxManager) KvmAvailable() bool {
	return m.hypervisor.IsSupported()
}

// AvailableTaps returns the count of free TAP interfaces in the pool.
func (m *SandboxManager) AvailableTaps() int {
	return m.netPool.Available()
}

// ActiveCount returns the total number of live sandboxes (in-flight + pinned, deduplicated).
func (m *SandboxManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	count := len(m.sandboxes)
	for id := range m.pinnedInstances {
		if _, inFlight := m.sandboxes[id]; !inFlight {
			count++
		}
	}
	return count
}

// ListSandboxes returns details on all live sandboxes (both currently executing and pinned/idle).
func (m *SandboxManager) ListSandboxes() []api.SandboxInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	seen := make(map[string]struct{}, len(m.sandboxes)+len(m.pinnedInstances))
	list := make([]api.SandboxInfo, 0, len(m.sandboxes)+len(m.pinnedInstances))

	for id, entry := range m.sandboxes {
		seen[id] = struct{}{}
		tapName := ""
		ip := ""
		if entry.tap != nil {
			tapName = entry.tap.Name
			ip = entry.tap.GuestIP
		}
		list = append(list, api.SandboxInfo{
			ID:        id,
			Driver:    m.hypervisor.Name(),
			Status:    "running",
			TapDevice: tapName,
			IPAddress: ip,
			CreatedAt: entry.createdAt,
		})
	}

	for id, pinned := range m.pinnedInstances {
		if _, ok := seen[id]; ok {
			continue
		}
		tapName := ""
		ip := ""
		if pinned.tap != nil {
			tapName = pinned.tap.Name
			ip = pinned.tap.GuestIP
		}
		list = append(list, api.SandboxInfo{
			ID:        id,
			Driver:    m.hypervisor.Name(),
			Status:    "idle",
			TapDevice: tapName,
			IPAddress: ip,
			CreatedAt: pinned.createdAt,
		})
	}

	return list
}

// DestroySandbox stops and releases an active or pinned sandbox by ID.
func (m *SandboxManager) DestroySandbox(sandboxID string) error {
	m.mu.Lock()
	var inst Instance
	var tap *network.TapDevice
	var pinned *pinnedEntry
	if entry, ok := m.sandboxes[sandboxID]; ok {
		inst = entry.instance
		tap = entry.tap
		delete(m.sandboxes, sandboxID)
	}
	if p, ok := m.pinnedInstances[sandboxID]; ok {
		pinned = p
		if inst == nil {
			inst = p.instance
		}
		if tap == nil {
			tap = p.tap
		}
		delete(m.pinnedInstances, sandboxID)
	}
	m.mu.Unlock()

	if inst == nil {
		return fmt.Errorf("sandbox %s not found", sandboxID)
	}
	if pinned != nil {
		pinned.execMu.Lock()
		defer pinned.execMu.Unlock()
	}
	if tap != nil {
		m.netPool.ReleaseTap(tap)
	}
	_ = m.overlayMgr.RemoveOverlay(sandboxID)
	return inst.Stop()
}

// Close gracefully releases all resources and stops the background TTL reaper.
func (m *SandboxManager) Close() error {
	m.closeOnce.Do(func() {
		close(m.stopReaper)
		<-m.reaperDone

		m.mu.Lock()
		defer m.mu.Unlock()

		for _, cancel := range m.jobCancels {
			if cancel != nil {
				cancel()
			}
		}

		for id, entry := range m.sandboxes {
			_ = entry.instance.Stop()
			if entry.tap != nil {
				m.netPool.ReleaseTap(entry.tap)
			}
			_ = m.overlayMgr.RemoveOverlay(id)
		}
		for id, pinned := range m.pinnedInstances {
			_ = pinned.instance.Stop()
			if pinned.tap != nil {
				m.netPool.ReleaseTap(pinned.tap)
			}
			_ = m.overlayMgr.RemoveOverlay(id)
		}
		m.sandboxes = make(map[string]*activeEntry)
		m.pinnedInstances = make(map[string]*pinnedEntry)
		m.jobs = make(map[string]*api.JobInfo)
		m.jobCancels = make(map[string]context.CancelFunc)

		if closer, ok := m.hypervisor.(interface{ Close() error }); ok {
			_ = closer.Close()
		}

		_ = m.netPool.Close()
		network.CleanupFirewallRules(m.logger)
		m.overlayMgr.CleanupAll()
	})
	return nil
}
