//go:build darwin && arm64 && cgo
// +build darwin,arm64,cgo

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Code-Hex/vz/v3"
	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/network"
	"github.com/shantanuroy/airbox/pkg/storage"
	"github.com/sirupsen/logrus"
)

const vzGuestVsockPort uint32 = 5000

// VZHypervisor runs native hardware-isolated ARM64 Linux microVMs on Apple Silicon
// using Apple's Virtualization.framework (no Docker, no Linux cloud VM, no sudo).
type VZHypervisor struct {
	logger       *logrus.Logger
	warmPool     chan *VZInstance
	warmEnabled  bool
	baseRootfs   string
	kernelPath   string
	initrdPath   string
	overlayDir   string
	slotSeq      uint64
	bootMu       sync.Mutex
	closed       atomic.Bool
	replenishWG  sync.WaitGroup
	fallbackOnce sync.Once
	fallback     *MockHypervisor
}

// NewHypervisor creates the Apple Silicon Virtualization.framework hypervisor on darwin/arm64.
func NewHypervisor(logger *logrus.Logger) Hypervisor {
	return &VZHypervisor{
		logger:   logger,
		warmPool: make(chan *VZInstance, 16),
	}
}

func (h *VZHypervisor) getFallback() *MockHypervisor {
	h.fallbackOnce.Do(func() {
		h.fallback = NewMockHypervisor(h.logger)
	})
	return h.fallback
}

func (h *VZHypervisor) Name() string {
	return "apple-vz"
}

func (h *VZHypervisor) IsSupported() bool {
	return true
}

func resolveInitrdPath(kernelPath string) string {
	candidate := filepath.Join(filepath.Dir(kernelPath), "initrd.img")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

// Prewarm boots a warm pool of native Apple Silicon Linux ARM64 microVMs at daemon startup.
func (h *VZHypervisor) Prewarm(kernelPath, baseRootfs string, netPool network.NetworkPool, count int) {
	if kernelPath == "" || baseRootfs == "" {
		return
	}
	if _, err := os.Stat(kernelPath); err != nil {
		h.logger.Infof("Apple VZ kernel %s not found; falling back to mock-local driver", kernelPath)
		return
	}
	if _, err := os.Stat(baseRootfs); err != nil {
		h.logger.Infof("Apple VZ rootfs %s not found; falling back to mock-local driver", baseRootfs)
		return
	}

	h.kernelPath = kernelPath
	h.baseRootfs = baseRootfs
	h.initrdPath = resolveInitrdPath(kernelPath)
	h.overlayDir = filepath.Join(os.TempDir(), "airbox-overlays")
	_ = os.MkdirAll(h.overlayDir, 0755)

	if count <= 0 {
		h.warmEnabled = false
		return
	}
	if count > cap(h.warmPool) {
		count = cap(h.warmPool)
	}
	h.warmEnabled = true

	h.logger.Infof("Pre-warming %d native Apple Silicon Linux ARM64 microVMs (Virtualization.framework)...", count)
	for i := 0; i < count; i++ {
		inst, err := h.bootWarmSlot(i)
		if err != nil {
			h.logger.Warnf("Failed to pre-warm Apple VZ slot %d: %v", i, err)
			continue
		}
		h.warmPool <- inst
	}
	h.logger.Infof("Pre-warmed %d Apple Silicon microVMs ready in pool", len(h.warmPool))
}

func (h *VZHypervisor) bootWarmSlot(slot int) (*VZInstance, error) {
	seq := atomic.AddUint64(&h.slotSeq, 1)
	vmID := fmt.Sprintf("vz-slot-%d-%d", slot, seq)
	overlayPath := filepath.Join(h.overlayDir, fmt.Sprintf("rootfs-%s.ext4", vmID))
	if err := storage.MaterializeOverlay(h.baseRootfs, overlayPath); err != nil {
		return nil, err
	}

	opts := SandboxOpts{
		SandboxID:  vmID,
		KernelPath: h.kernelPath,
		RootfsPath: overlayPath,
		VcpuCount:  1,
		MemSizeMib: 256,
		Timeout:    10 * time.Second,
	}

	inst, err := h.bootColdInstance(context.Background(), opts)
	if err != nil {
		_ = os.Remove(overlayPath)
		return nil, err
	}
	inst.slot = slot
	inst.pooled = true
	inst.ownsRootfs = true

	if err := inst.waitVsockReady(8 * time.Second); err != nil {
		_ = inst.terminate()
		return nil, err
	}
	return inst, nil
}

// VZInstance represents a live hardware-isolated ARM64 Linux microVM on Apple Silicon.
type VZInstance struct {
	id         string
	vm         *vz.VirtualMachine
	sockDev    *vz.VirtioSocketDevice
	opts       SandboxOpts
	logger     *logrus.Entry
	hyp        *VZHypervisor
	slot       int
	pooled     bool
	ownsRootfs bool
	stopOnce   sync.Once
}

func (h *VZHypervisor) Start(ctx context.Context, opts SandboxOpts) (Instance, error) {
	if h.warmEnabled {
		select {
		case inst := <-h.warmPool:
			inst.id = opts.SandboxID
			inst.opts.Language = opts.Language
			inst.opts.Timeout = opts.Timeout
			return inst, nil
		default:
		}

		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case inst := <-h.warmPool:
			inst.id = opts.SandboxID
			inst.opts.Language = opts.Language
			inst.opts.Timeout = opts.Timeout
			return inst, nil
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Fall back to local mock hypervisor when kernel/rootfs assets aren't present (e.g. unit tests)
	if opts.KernelPath == "" {
		return h.getFallback().Start(ctx, opts)
	}
	if _, err := os.Stat(opts.KernelPath); err != nil {
		return h.getFallback().Start(ctx, opts)
	}
	if h.baseRootfs != "" {
		if _, err := os.Stat(opts.RootfsPath); os.IsNotExist(err) {
			if err := storage.MaterializeOverlay(h.baseRootfs, opts.RootfsPath); err != nil {
				return nil, err
			}
		}
	} else if _, err := os.Stat(opts.RootfsPath); err != nil {
		return h.getFallback().Start(ctx, opts)
	}

	inst, err := h.bootColdInstance(ctx, opts)
	if err != nil {
		// Unentitled binaries (such as `go test` executables without codesign) gracefully
		// fall back to the local mock hypervisor.
		if strings.Contains(err.Error(), "entitlement") {
			h.logger.Warnf("Apple VZ entitlement missing in current binary; falling back to mock-local driver")
			return h.getFallback().Start(ctx, opts)
		}
		return nil, err
	}
	if err := inst.waitVsockReady(8 * time.Second); err != nil {
		_ = inst.terminate()
		return nil, err
	}
	return inst, nil
}

func (h *VZHypervisor) bootColdInstance(ctx context.Context, opts SandboxOpts) (*VZInstance, error) {
	log := h.logger.WithField("sandbox_id", opts.SandboxID)

	initrd := h.initrdPath
	if initrd == "" {
		initrd = resolveInitrdPath(opts.KernelPath)
	}

	bootOpts := []vz.LinuxBootLoaderOption{}
	cmdLine := "console=hvc0 rdinit=/init quiet loglevel=0"
	if h.logger.Level >= logrus.DebugLevel {
		cmdLine = "console=hvc0 rdinit=/init loglevel=7"
	}
	if initrd != "" {
		bootOpts = append(bootOpts,
			vz.WithCommandLine(cmdLine),
			vz.WithInitrd(initrd),
		)
	} else {
		bootOpts = append(bootOpts,
			vz.WithCommandLine("console=hvc0 root=/dev/vda rw init=/sbin/agent-init quiet loglevel=0"),
		)
	}

	bootLoader, err := vz.NewLinuxBootLoader(opts.KernelPath, bootOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create VZ LinuxBootLoader: %w", err)
	}

	vcpus := opts.VcpuCount
	if vcpus < 1 {
		vcpus = 1
	}
	memMib := opts.MemSizeMib
	if memMib < 256 {
		memMib = 256
	}

	vmCfg, err := vz.NewVirtualMachineConfiguration(bootLoader, uint(vcpus), uint64(memMib)*1024*1024)
	if err != nil {
		return nil, fmt.Errorf("failed to create VZ VM config: %w", err)
	}

	// 1. Rootfs virtio-blk device (APFS CoW-cloned ext4)
	diskAttach, err := vz.NewDiskImageStorageDeviceAttachment(opts.RootfsPath, false)
	if err != nil {
		return nil, fmt.Errorf("failed to attach rootfs %s: %w", opts.RootfsPath, err)
	}
	blkDev, err := vz.NewVirtioBlockDeviceConfiguration(diskAttach)
	if err != nil {
		return nil, fmt.Errorf("failed to create virtio-blk config: %w", err)
	}
	vmCfg.SetStorageDevicesVirtualMachineConfiguration([]vz.StorageDeviceConfiguration{blkDev})

	// 2. Native virtio-vsock device (zero-network host <-> guest IPC)
	sockCfg, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, fmt.Errorf("failed to create virtio-vsock config: %w", err)
	}
	vmCfg.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{sockCfg})

	// 3. Entropy device for fast guest crypto/random readiness
	entropyCfg, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err == nil {
		vmCfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{entropyCfg})
	}

	// 4. Attach virtio-console (hvc0) so kernel console writes never stall;
	// route to a temp log file in debug mode or /dev/null in normal mode.
	if r, _, pipeErr := os.Pipe(); pipeErr == nil {
		var outFile *os.File
		var fErr error
		if h.logger.Level >= logrus.DebugLevel {
			outFile, fErr = os.Create(filepath.Join(os.TempDir(), fmt.Sprintf("vz-console-%s.log", opts.SandboxID)))
		} else {
			outFile, fErr = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		}
		if fErr == nil {
			if serialAttach, sErr := vz.NewFileHandleSerialPortAttachment(r, outFile); sErr == nil {
				if serialCfg, cErr := vz.NewVirtioConsoleDeviceSerialPortConfiguration(serialAttach); cErr == nil {
					vmCfg.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{serialCfg})
				}
			}
		}
	}

	// Note: No NIC attached by default -> air-gapped microVM with zero SSRF/host network access!
	valid, err := vmCfg.Validate()
	if err != nil || !valid {
		return nil, fmt.Errorf("invalid VZ VM config (valid=%v): %w", valid, err)
	}

	h.bootMu.Lock()
	vm, err := vz.NewVirtualMachine(vmCfg)
	if err != nil {
		h.bootMu.Unlock()
		return nil, fmt.Errorf("failed to create VZ VirtualMachine: %w", err)
	}

	if err := vm.Start(); err != nil {
		h.bootMu.Unlock()
		return nil, fmt.Errorf("failed to start VZ microVM: %w", err)
	}
	h.bootMu.Unlock()

	sockDevs := vm.SocketDevices()
	if len(sockDevs) == 0 {
		_ = vm.Stop()
		return nil, fmt.Errorf("no virtio-vsock device exposed on VZ microVM")
	}

	log.Infof("Apple Silicon VZ microVM %s booted (vcpus=%d, mem=%dMiB, airgapped=true)", opts.SandboxID, vcpus, memMib)
	return &VZInstance{
		id:      opts.SandboxID,
		vm:      vm,
		sockDev: sockDevs[0],
		opts:    opts,
		logger:  log,
		hyp:     h,
	}, nil
}

type vzGuestPayload struct {
	Language  string            `json:"language"`
	Code      string            `json:"code"`
	Stdin     string            `json:"stdin,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
}

func (inst *VZInstance) waitVsockReady(maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		conn, err := inst.sockDev.Connect(vzGuestVsockPort)
		if err != nil {
			time.Sleep(15 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(1 * time.Second))
		_ = json.NewEncoder(conn).Encode(vzGuestPayload{Language: "python", Code: "pass", TimeoutMs: 1000})
		var resp api.ExecuteResponse
		decErr := json.NewDecoder(conn).Decode(&resp)
		_ = conn.Close()
		if decErr == nil {
			return nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("Apple VZ vsock readiness timed out on %s", inst.id)
}

func (inst *VZInstance) ID() string {
	return inst.id
}

func (inst *VZInstance) Execute(ctx context.Context, code string, stdin string, env map[string]string) (*api.ExecuteResponse, error) {
	return inst.ExecuteLang(ctx, inst.opts.Language, code, stdin, env)
}

func (inst *VZInstance) ExecuteLang(ctx context.Context, language string, code string, stdin string, env map[string]string) (*api.ExecuteResponse, error) {
	start := time.Now()
	if language == "" {
		language = inst.opts.Language
	}
	if language == "" {
		language = "python"
	}

	var conn net.Conn
	var err error
	for i := 0; i < 100; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		conn, err = inst.sockDev.Connect(vzGuestVsockPort)
		if err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil || conn == nil {
		return nil, fmt.Errorf("failed to connect to Apple VZ guest vsock: %w", err)
	}
	defer conn.Close()

	execStart := time.Now()
	var timeoutMs int64
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
		timeoutMs = time.Until(deadline).Milliseconds()
	} else if inst.opts.Timeout > 0 {
		_ = conn.SetDeadline(execStart.Add(inst.opts.Timeout))
		timeoutMs = inst.opts.Timeout.Milliseconds()
	} else {
		_ = conn.SetDeadline(execStart.Add(10 * time.Second))
		timeoutMs = 10000
	}
	if timeoutMs <= 0 {
		timeoutMs = 1
	}

	payload := vzGuestPayload{
		Language:  language,
		Code:      code,
		Stdin:     stdin,
		Env:       env,
		TimeoutMs: timeoutMs,
	}

	if err := json.NewEncoder(conn).Encode(payload); err != nil {
		return nil, fmt.Errorf("failed to send payload over Apple VZ vsock: %w", err)
	}

	var resp api.ExecuteResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to read response from Apple VZ guest: %w", err)
	}

	resp.SandboxID = inst.id
	dur := time.Since(start).Milliseconds()
	if dur == 0 {
		dur = 1
	}
	resp.DurationMs = dur
	return &resp, nil
}

func (inst *VZInstance) Branch(ctx context.Context, newID string) (Instance, error) {
	inst.logger.Infof("Branching Apple VZ microVM %s -> %s via Pause + APFS CoW Clone", inst.id, newID)

	// 1. Flush guest filesystem and export Python state
	_, _ = inst.ExecuteLang(ctx, "sh", "sync", "", nil)
	var exportedStateB64 string
	if expResp, err := inst.ExecuteLang(ctx, "python", "__airbox_export__", "", nil); err == nil {
		exportedStateB64 = strings.TrimSpace(expResp.Stdout)
	}

	// 2. Pause parent microVM for disk-consistent APFS CoW clone (<1ms!)
	paused := false
	if inst.vm.CanPause() {
		if err := inst.vm.Pause(); err == nil {
			paused = true
		}
	}

	overlayDir := inst.hyp.overlayDir
	if overlayDir == "" {
		overlayDir = filepath.Join(os.TempDir(), "airbox-overlays")
	}
	branchRootfs := filepath.Join(overlayDir, fmt.Sprintf("rootfs-%s.ext4", newID))
	cloneErr := storage.CloneOverlay(inst.opts.RootfsPath, branchRootfs)

	if paused {
		_ = inst.vm.Resume()
	}
	if cloneErr != nil {
		return nil, fmt.Errorf("failed to APFS-clone rootfs for branch %s: %w", newID, cloneErr)
	}

	branchOpts := inst.opts
	branchOpts.SandboxID = newID
	branchOpts.RootfsPath = branchRootfs
	branchOpts.Language = "python"

	branchedInst, err := inst.hyp.bootColdInstance(context.Background(), branchOpts)
	if err != nil {
		_ = os.Remove(branchRootfs)
		return nil, fmt.Errorf("failed to boot branched Apple VZ microVM %s: %w", newID, err)
	}
	branchedInst.ownsRootfs = true

	if err := branchedInst.waitVsockReady(8 * time.Second); err != nil {
		_ = branchedInst.terminate()
		return nil, err
	}
	if exportedStateB64 != "" {
		_, _ = branchedInst.ExecuteLang(ctx, "python", "__airbox_restore__:"+exportedStateB64, "", nil)
	}
	return branchedInst, nil
}

func (inst *VZInstance) Stop() error {
	// Security: never recycle dirty VMs back into the warm pool.
	if inst.pooled && inst.hyp != nil {
		slot := inst.slot
		hyp := inst.hyp
		_ = inst.terminate()

		if !hyp.closed.Load() {
			hyp.replenishWG.Add(1)
			go func() {
				defer hyp.replenishWG.Done()
				if hyp.closed.Load() {
					return
				}
				replacement, err := hyp.bootWarmSlot(slot)
				if err != nil {
					hyp.logger.Warnf("Failed to replenish Apple VZ warm slot %d: %v", slot, err)
					return
				}
				if hyp.closed.Load() {
					_ = replacement.terminate()
					return
				}
				select {
				case hyp.warmPool <- replacement:
				default:
					_ = replacement.terminate()
				}
			}()
		}
		return nil
	}
	return inst.terminate()
}

func (inst *VZInstance) terminate() error {
	inst.stopOnce.Do(func() {
		if inst.vm != nil && inst.vm.CanStop() {
			_ = inst.vm.Stop()
		}
		if inst.pooled || inst.ownsRootfs {
			_ = os.Remove(inst.opts.RootfsPath)
		}
	})
	return nil
}

func (h *VZHypervisor) Close() error {
	h.closed.Store(true)
	if h.fallback != nil {
		_ = h.fallback.Close()
	}
	drain := func() {
		for {
			select {
			case inst := <-h.warmPool:
				_ = inst.terminate()
			default:
				return
			}
		}
	}
	drain()
	h.replenishWG.Wait()
	drain()
	return nil
}
