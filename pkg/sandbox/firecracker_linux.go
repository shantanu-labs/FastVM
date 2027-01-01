//go:build linux
// +build linux

package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/firecracker-microvm/firecracker-go-sdk/client/models"
	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/network"
	"github.com/shantanuroy/airbox/pkg/storage"
	"github.com/sirupsen/logrus"
)

// FirecrackerHypervisor manages microVMs on Linux using AWS Firecracker.
type FirecrackerHypervisor struct {
	logger       *logrus.Logger
	warmPool     chan *FirecrackerInstance
	warmEnabled  bool
	baseRootfs   string
	kernelPath   string
	netPool      network.NetworkPool
	jailer       JailerConfig
	slotSeq      uint64
	closed       atomic.Bool
	replenishWG  sync.WaitGroup
	fallbackOnce sync.Once
	fallback     *MockHypervisor
}

// ConfigureJailer sets the Firecracker jailer configuration (chroot, UID/GID drop, cgroups).
func (h *FirecrackerHypervisor) ConfigureJailer(cfg JailerConfig) {
	h.jailer = cfg
	if cfg.Enabled {
		h.logger.Infof("Firecracker jailer enabled (bin=%s, uid=%d, gid=%d, chroot=%s, cgroup=v%s)",
			cfg.BinaryPath, cfg.UID, cfg.GID, cfg.ChrootBaseDir, cfg.CgroupVersion)
	}
}

func (h *FirecrackerHypervisor) getFallback() *MockHypervisor {
	h.fallbackOnce.Do(func() {
		h.fallback = NewMockHypervisor(h.logger)
	})
	return h.fallback
}

// NewHypervisor creates the platform-specific hypervisor (Firecracker on Linux).
func NewHypervisor(logger *logrus.Logger) Hypervisor {
	return &FirecrackerHypervisor{
		logger:   logger,
		warmPool: make(chan *FirecrackerInstance, 32),
	}
}

func (h *FirecrackerHypervisor) Name() string {
	return "firecracker"
}

func (h *FirecrackerHypervisor) IsSupported() bool {
	// Verify KVM read/write access
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// Prewarm boots a pool of warm Firecracker microVMs at daemon startup for sub-80ms execution.
func (h *FirecrackerHypervisor) Prewarm(kernelPath, baseRootfs string, netPool network.NetworkPool, count int) {
	if _, err := os.Stat(kernelPath); err != nil {
		return
	}
	if _, err := os.Stat(baseRootfs); err != nil {
		return
	}
	h.kernelPath = kernelPath
	h.baseRootfs = baseRootfs
	h.netPool = netPool
	if count <= 0 {
		h.warmEnabled = false
		h.logger.Infof("Warm microVM pool disabled (--warm-pool-size=0); running in cold-boot mode")
		return
	}
	h.warmEnabled = true

	h.logger.Infof("Pre-warming %d Firecracker microVMs for sub-80ms SLA...", count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		tap, err := netPool.AcquireTap()
		if err != nil {
			break
		}
		wg.Add(1)
		go func(slot int, tapDev *network.TapDevice) {
			defer wg.Done()
			inst, err := h.bootWarmSlot(slot, tapDev)
			if err != nil {
				h.logger.Warnf("Failed to pre-warm Firecracker slot %d: %v", slot, err)
				netPool.ReleaseTap(tapDev)
				return
			}
			h.warmPool <- inst
		}(i, tap)
	}
	wg.Wait()
	h.logger.Infof("Pre-warmed %d Firecracker microVMs ready in pool", len(h.warmPool))
}

func (h *FirecrackerHypervisor) bootWarmSlot(slot int, tapDev *network.TapDevice) (*FirecrackerInstance, error) {
	seq := atomic.AddUint64(&h.slotSeq, 1)
	vmID := fmt.Sprintf("fc-slot-%d-%d", slot, seq)
	// Keep jailed rootfs overlays on the same filesystem as ChrootBaseDir with a canonical
	// filename ("rootfs.ext4") so NaiveChrootStrategy hard-linking and Firecracker LoadSnapshot
	// restore use identical in-chroot paths across parent and branched VMs.
	overlayDir := "/dev/shm/airbox-overlays"
	overlayPath := fmt.Sprintf("%s/rootfs-%s.ext4", overlayDir, vmID)
	if h.jailer.Enabled {
		chrootBase := h.jailer.ChrootBaseDir
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		overlayDir = filepath.Join(chrootBase, "overlays", vmID)
		overlayPath = filepath.Join(overlayDir, "rootfs.ext4")
	}
	if err := storage.MaterializeOverlay(h.baseRootfs, overlayPath); err != nil {
		return nil, err
	}
	if h.jailer.Enabled {
		uid := h.jailer.UID
		if uid <= 0 {
			uid = 1000
		}
		gid := h.jailer.GID
		if gid <= 0 {
			gid = 1000
		}
		_ = os.Chown(overlayPath, uid, gid)
		_ = os.Chmod(overlayPath, 0660)
	}

	opts := SandboxOpts{
		SandboxID:  vmID,
		KernelPath: h.kernelPath,
		RootfsPath: overlayPath,
		TapDevice:  tapDev,
		VcpuCount:  1,
		MemSizeMib: 256,
		Timeout:    10 * time.Second,
	}

	inst, err := h.bootColdInstance(context.Background(), opts)
	if err != nil {
		_ = os.Remove(overlayPath)
		return nil, err
	}
	inst.hyp = h
	inst.slot = slot
	inst.pooled = true

	// Verify VSOCK readiness and warm up the in-guest Python interpreter
	if err := inst.waitVsockReady(5 * time.Second); err != nil {
		_ = inst.terminate()
		return nil, err
	}
	return inst, nil
}

// FirecrackerInstance represents a live Firecracker VM.
type FirecrackerInstance struct {
	id            string
	machine       *firecracker.Machine
	ctx           context.Context
	cancel        context.CancelFunc
	socketPath    string
	vsockPath     string
	jailDir       string
	snapMemPath   string
	snapStatePath string
	ownsRootfs    bool
	ownsTap       bool
	opts          SandboxOpts
	logger        *logrus.Entry
	hyp           *FirecrackerHypervisor
	slot          int
	pooled        bool
	broken        bool
}

func (h *FirecrackerHypervisor) Start(ctx context.Context, opts SandboxOpts) (Instance, error) {
	if h.warmEnabled {
		// Fast path: acquire a pre-warmed Firecracker microVM from the pool
		select {
		case inst := <-h.warmPool:
			inst.id = opts.SandboxID
			inst.opts.Language = opts.Language
			inst.opts.Timeout = opts.Timeout
			inst.broken = false
			return inst, nil
		default:
		}

		// If warm pool is temporarily busy, wait briefly for a warm VM before falling back to cold boot
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case inst := <-h.warmPool:
			inst.id = opts.SandboxID
			inst.opts.Language = opts.Language
			inst.opts.Timeout = opts.Timeout
			inst.broken = false
			return inst, nil
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// If running in an unprivileged CI/test environment without KVM, Firecracker binary,
	// or a kernel image, fall back to the local Python worker hypervisor for unit/adversarial tests.
	if opts.KernelPath == "" || !h.IsSupported() {
		return h.getFallback().Start(ctx, opts)
	}
	if _, err := os.Stat(opts.KernelPath); err != nil {
		return h.getFallback().Start(ctx, opts)
	}
	if _, err := exec.LookPath("firecracker"); err != nil {
		return h.getFallback().Start(ctx, opts)
	}

	// Cold boot fallback: materialize overlay if not yet present
	if h.baseRootfs != "" {
		if _, err := os.Stat(opts.RootfsPath); os.IsNotExist(err) {
			if err := storage.MaterializeOverlay(h.baseRootfs, opts.RootfsPath); err != nil {
				return nil, err
			}
		}
	}
	return h.bootColdInstance(ctx, opts)
}

func (h *FirecrackerHypervisor) bootColdInstance(ctx context.Context, opts SandboxOpts) (*FirecrackerInstance, error) {
	log := h.logger.WithField("sandbox_id", opts.SandboxID)

	vmCtx, vmCancel := context.WithCancel(ctx)
	socketPath := fmt.Sprintf("/tmp/firecracker-%s.sock", opts.SandboxID)
	vsockPath := fmt.Sprintf("/tmp/vhost-%s.sock", opts.SandboxID)
	_ = os.Remove(socketPath)
	_ = os.Remove(vsockPath)

	// 1. Root Filesystem Drive
	rootDrive := models.Drive{
		DriveID:      firecracker.String("rootfs"),
		PathOnHost:   &opts.RootfsPath,
		IsRootDevice: firecracker.Bool(true),
		IsReadOnly:   firecracker.Bool(false),
		IoEngine:     firecracker.String(models.DriveIoEngineAsync),
	}

	// 2. Network Interface (Dedicated TAP) + Strict iptables SSRF Lockdown
	var netInterfaces []firecracker.NetworkInterface
	kernelArgs := "quiet loglevel=0 8250.nr_uarts=0 noapic reboot=k panic=1 pci=off i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd random.trust_cpu=on init=/sbin/agent-init"
	if opts.TapDevice != nil {
		_ = network.SetupFirewallRules("", opts.TapDevice.Name, h.logger)
		netInterfaces = append(netInterfaces, firecracker.NetworkInterface{
			StaticConfiguration: &firecracker.StaticNetworkConfiguration{
				MacAddress:  opts.TapDevice.MacAddress,
				HostDevName: opts.TapDevice.Name,
			},
		})
		kernelArgs = fmt.Sprintf("%s airbox_ip=%s%s airbox_gw=%s",
			kernelArgs, opts.TapDevice.GuestIP, opts.TapDevice.SubnetMask, opts.TapDevice.HostIP)
	}

	// 3. Guest VSOCK Device
	// When running under Firecracker jailer, the vsock UDS path inside the chroot is relative
	// ("vhost.sock"), while the host connects to <chrootBase>/<fcBinName>/<jailID>/root/vhost.sock.
	guestVsockPath := vsockPath
	jailDir := ""
	var jailerCfg *firecracker.JailerConfig
	if h.jailer.Enabled {
		fcBin, err := exec.LookPath("firecracker")
		if err != nil {
			fcBin = "/usr/local/bin/firecracker"
		}
		jailerBin := h.jailer.BinaryPath
		if jailerBin == "" {
			jailerBin = "/usr/local/bin/jailer"
		}
		chrootBase := h.jailer.ChrootBaseDir
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		cgroupVer := h.jailer.CgroupVersion
		if cgroupVer == "" {
			cgroupVer = "2"
		}
		uid := h.jailer.UID
		if uid <= 0 {
			uid = 1000
		}
		gid := h.jailer.GID
		if gid <= 0 {
			gid = 1000
		}

		jailID := sanitizeJailID(opts.SandboxID)
		jailDir = filepath.Join(chrootBase, filepath.Base(fcBin), jailID)
		guestVsockPath = "vhost.sock"
		vsockPath = filepath.Join(jailDir, "root", "vhost.sock")
		socketPath = "firecracker.sock"

		// Ensure rootfs overlay is readable/writable by the jailed UID/GID and on the same FS as chrootBase
		if opts.RootfsPath != "" {
			_ = os.Chown(opts.RootfsPath, uid, gid)
			_ = os.Chmod(opts.RootfsPath, 0660)
		}

		numaNode := 0
		jailerCfg = &firecracker.JailerConfig{
			ID:             jailID,
			UID:            &uid,
			GID:            &gid,
			NumaNode:       &numaNode,
			ExecFile:       fcBin,
			JailerBinary:   jailerBin,
			ChrootBaseDir:  chrootBase,
			CgroupVersion:  cgroupVer,
			Daemonize:      false,
			ChrootStrategy: firecracker.NewNaiveChrootStrategy(filepath.Base(opts.KernelPath)),
		}
	}

	vsockDev := firecracker.VsockDevice{
		ID:   "vhost-vsock",
		Path: guestVsockPath,
		CID:  3,
	}

	// 4. Assemble Firecracker Config (explicitly enable seccomp filtering)
	cfg := firecracker.Config{
		SocketPath:        socketPath,
		KernelImagePath:   opts.KernelPath,
		KernelArgs:        kernelArgs,
		Drives:            []models.Drive{rootDrive},
		NetworkInterfaces: netInterfaces,
		VsockDevices:      []firecracker.VsockDevice{vsockDev},
		MachineCfg: models.MachineConfiguration{
			VcpuCount:  firecracker.Int64(opts.VcpuCount),
			MemSizeMib: firecracker.Int64(opts.MemSizeMib),
			Smt:        firecracker.Bool(false),
		},
		Seccomp:   firecracker.SeccompConfig{Enabled: true},
		JailerCfg: jailerCfg,
		LogLevel:  "Error",
	}

	var machineOpts []firecracker.Opt
	if jailerCfg == nil {
		cmd := firecracker.VMCommandBuilder{}.
			WithSocketPath(socketPath).
			Build(vmCtx)
		machineOpts = append(machineOpts, firecracker.WithProcessRunner(cmd))
	}

	machine, err := firecracker.NewMachine(vmCtx, cfg, machineOpts...)
	if err != nil {
		vmCancel()
		return nil, fmt.Errorf("failed to init firecracker machine: %w", err)
	}

	if err := machine.Start(vmCtx); err != nil {
		vmCancel()
		return nil, fmt.Errorf("failed to boot microVM: %w", err)
	}

	log.Infof("Firecracker microVM %s booted successfully (jailed=%v)", opts.SandboxID, jailerCfg != nil)

	return &FirecrackerInstance{
		id:         opts.SandboxID,
		machine:    machine,
		ctx:        vmCtx,
		cancel:     vmCancel,
		socketPath: socketPath,
		vsockPath:  vsockPath,
		jailDir:    jailDir,
		opts:       opts,
		logger:     log,
		hyp:        h,
	}, nil
}

// sanitizeJailID ensures the Firecracker jailer ID only contains alphanumeric characters and hyphens (<=64 chars).
func sanitizeJailID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "airbox-vm"
	}
	return b.String()
}

func (inst *FirecrackerInstance) waitVsockReady(maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("unix", inst.vsockPath, 25*time.Millisecond)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = c.SetDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := c.Write([]byte("CONNECT 5000\n")); err != nil {
			_ = c.Close()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		r := bufio.NewReader(c)
		line, err := r.ReadString('\n')
		if err == nil && strings.HasPrefix(line, "OK ") {
			// Send a quick warmup ping to initialize Python inside the guest
			_ = json.NewEncoder(c).Encode(GuestPayload{Language: "python", Code: "pass"})
			var resp api.ExecuteResponse
			_ = json.NewDecoder(r).Decode(&resp)
			_ = c.Close()
			return nil
		}
		_ = c.Close()
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("vsock readiness timed out on %s", inst.vsockPath)
}

func (inst *FirecrackerInstance) ID() string {
	return inst.id
}

// GuestPayload format sent over VSOCK to agent-init inside guest.
type GuestPayload struct {
	Language  string            `json:"language"`
	Code      string            `json:"code"`
	Stdin     string            `json:"stdin,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
}

func (inst *FirecrackerInstance) Execute(ctx context.Context, code string, stdin string, env map[string]string) (*api.ExecuteResponse, error) {
	return inst.ExecuteLang(ctx, inst.opts.Language, code, stdin, env)
}

func (inst *FirecrackerInstance) ExecuteLang(ctx context.Context, language string, code string, stdin string, env map[string]string) (*api.ExecuteResponse, error) {
	start := time.Now()
	if language == "" {
		language = inst.opts.Language
	}

	// Connect to Firecracker VSOCK unix domain socket and perform "CONNECT 5000\n" handshake
	var conn net.Conn
	var reader *bufio.Reader
	var err error

	for i := 0; i < 500; i++ {
		if ctx.Err() != nil {
			inst.broken = true
			return nil, ctx.Err()
		}
		c, dialErr := net.DialTimeout("unix", inst.vsockPath, 20*time.Millisecond)
		if dialErr != nil {
			err = dialErr
			time.Sleep(3 * time.Millisecond)
			continue
		}

		_ = c.SetDeadline(time.Now().Add(50 * time.Millisecond))
		if _, writeErr := c.Write([]byte("CONNECT 5000\n")); writeErr != nil {
			_ = c.Close()
			err = writeErr
			time.Sleep(3 * time.Millisecond)
			continue
		}

		r := bufio.NewReader(c)
		line, readErr := r.ReadString('\n')
		if readErr == nil && strings.HasPrefix(line, "OK ") {
			conn = c
			reader = r
			err = nil
			break
		}

		_ = c.Close()
		err = fmt.Errorf("vsock handshake pending: %v (%s)", readErr, strings.TrimSpace(line))
		time.Sleep(3 * time.Millisecond)
	}

	if err != nil || conn == nil {
		inst.broken = true
		return nil, fmt.Errorf("failed to connect to guest VSOCK socket %s: %w", inst.vsockPath, err)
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

	payload := GuestPayload{
		Language:  language,
		Code:      code,
		Stdin:     stdin,
		Env:       env,
		TimeoutMs: timeoutMs,
	}

	if err := json.NewEncoder(conn).Encode(payload); err != nil {
		inst.broken = true
		return nil, fmt.Errorf("failed to send payload to guest agent: %w", err)
	}

	var resp api.ExecuteResponse
	if err := json.NewDecoder(reader).Decode(&resp); err != nil {
		inst.broken = true
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to read response from guest agent: %w", err)
	}

	resp.SandboxID = inst.id
	dur := time.Since(start).Milliseconds()
	if dur == 0 {
		dur = 1
	}
	resp.DurationMs = dur
	return &resp, nil
}

// restoreFromSnapshot boots a new Firecracker microVM directly from a previously
// created VM state & memory snapshot via Firecracker's native LoadSnapshot API.
func (h *FirecrackerHypervisor) restoreFromSnapshot(
	ctx context.Context,
	opts SandboxOpts,
	memFilePath string,
	snapshotPath string,
	jailDir string,
) (*FirecrackerInstance, error) {
	log := h.logger.WithField("sandbox_id", opts.SandboxID)
	vmCtx, vmCancel := context.WithCancel(ctx)

	socketPath := fmt.Sprintf("/tmp/firecracker-%s.sock", opts.SandboxID)
	vsockPath := fmt.Sprintf("/tmp/vhost-%s.sock", opts.SandboxID)
	_ = os.Remove(socketPath)
	_ = os.Remove(vsockPath)

	var jailerCfg *firecracker.JailerConfig
	loadMemPath := memFilePath
	loadSnapPath := snapshotPath

	if h.jailer.Enabled {
		fcBin, err := exec.LookPath("firecracker")
		if err != nil {
			fcBin = "/usr/local/bin/firecracker"
		}
		jailerBin := h.jailer.BinaryPath
		if jailerBin == "" {
			jailerBin = "/usr/local/bin/jailer"
		}
		chrootBase := h.jailer.ChrootBaseDir
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		cgroupVer := h.jailer.CgroupVersion
		if cgroupVer == "" {
			cgroupVer = "2"
		}
		uid := h.jailer.UID
		if uid <= 0 {
			uid = 1000
		}
		gid := h.jailer.GID
		if gid <= 0 {
			gid = 1000
		}

		jailID := sanitizeJailID(opts.SandboxID)
		if jailDir == "" {
			jailDir = filepath.Join(chrootBase, filepath.Base(fcBin), jailID)
		}
		vsockPath = filepath.Join(jailDir, "root", "vhost.sock")
		socketPath = "firecracker.sock"
		loadMemPath = filepath.Base(memFilePath)
		loadSnapPath = filepath.Base(snapshotPath)

		numaNode := 0
		jailerCfg = &firecracker.JailerConfig{
			ID:             jailID,
			UID:            &uid,
			GID:            &gid,
			NumaNode:       &numaNode,
			ExecFile:       fcBin,
			JailerBinary:   jailerBin,
			ChrootBaseDir:  chrootBase,
			CgroupVersion:  cgroupVer,
			Daemonize:      false,
			ChrootStrategy: firecracker.NewNaiveChrootStrategy(filepath.Base(opts.KernelPath)),
		}
	}

	cfg := firecracker.Config{
		SocketPath:        socketPath,
		KernelImagePath:   opts.KernelPath,
		Seccomp:           firecracker.SeccompConfig{Enabled: true},
		JailerCfg:         jailerCfg,
		LogLevel:          "Error",
		DisableValidation: true,
	}

	machineOpts := []firecracker.Opt{
		firecracker.WithSnapshot(loadMemPath, loadSnapPath, func(sc *firecracker.SnapshotConfig) {
			sc.ResumeVM = true
		}),
	}
	if jailerCfg == nil {
		cmd := firecracker.VMCommandBuilder{}.
			WithSocketPath(socketPath).
			Build(vmCtx)
		machineOpts = append(machineOpts, firecracker.WithProcessRunner(cmd))
	}

	machine, err := firecracker.NewMachine(vmCtx, cfg, machineOpts...)
	if err != nil {
		vmCancel()
		return nil, fmt.Errorf("failed to init snapshot-restored machine: %w", err)
	}

	if err := machine.Start(vmCtx); err != nil {
		vmCancel()
		return nil, fmt.Errorf("failed to load Firecracker snapshot: %w", err)
	}

	log.Infof("Restored Firecracker microVM %s via LoadSnapshot (jailed=%v)", opts.SandboxID, jailerCfg != nil)
	return &FirecrackerInstance{
		id:            opts.SandboxID,
		machine:       machine,
		ctx:           vmCtx,
		cancel:        vmCancel,
		socketPath:    socketPath,
		vsockPath:     vsockPath,
		jailDir:       jailDir,
		snapMemPath:   memFilePath,
		snapStatePath: snapshotPath,
		ownsRootfs:    true,
		opts:          opts,
		logger:        log,
		hyp:           h,
	}, nil
}

func (inst *FirecrackerInstance) Branch(ctx context.Context, newID string) (Instance, error) {
	inst.logger.Infof("Branching Firecracker microVM %s -> %s via PauseVM + CreateSnapshot + CoW Rootfs", inst.id, newID)

	// 1. Flush guest filesystem buffers and export Python interpreter state before pausing VM
	_, _ = inst.ExecuteLang(ctx, "sh", "sync", "", nil)
	var exportedStateB64 string
	if expResp, err := inst.ExecuteLang(ctx, "python", "__airbox_export__", "", nil); err == nil {
		exportedStateB64 = strings.TrimSpace(expResp.Stdout)
	}

	// 2. Pause the parent Firecracker microVM so disk & memory state are consistent
	if err := inst.machine.PauseVM(ctx); err != nil {
		return nil, fmt.Errorf("failed to pause microVM %s for snapshot: %w", inst.id, err)
	}

	// 3. Create Firecracker VM state & memory snapshot + CoW clone of the parent's rootfs overlay
	snapDir := "/dev/shm/airbox-overlays"
	var memFilePath, snapshotPath, hostMemPath, hostSnapPath, branchRootfs string
	if inst.jailDir != "" {
		// Inside jailer chroot, paths are relative to <jailDir>/root/
		memFilePath = fmt.Sprintf("snap-%s.mem", newID)
		snapshotPath = fmt.Sprintf("snap-%s.vmstate", newID)
		hostMemPath = filepath.Join(inst.jailDir, "root", memFilePath)
		hostSnapPath = filepath.Join(inst.jailDir, "root", snapshotPath)
		chrootBase := inst.hyp.jailer.ChrootBaseDir
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		branchRootfs = filepath.Join(chrootBase, "overlays", newID, "rootfs.ext4")
	} else {
		_ = os.MkdirAll(snapDir, 0755)
		memFilePath = fmt.Sprintf("%s/snap-%s.mem", snapDir, newID)
		snapshotPath = fmt.Sprintf("%s/snap-%s.vmstate", snapDir, newID)
		hostMemPath = memFilePath
		hostSnapPath = snapshotPath
		branchRootfs = fmt.Sprintf("%s/rootfs-%s.ext4", snapDir, newID)
	}
	_ = os.Remove(hostMemPath)
	_ = os.Remove(hostSnapPath)

	snapErr := inst.machine.CreateSnapshot(ctx, memFilePath, snapshotPath)

	// Clone the paused parent's rootfs ext4 overlay so ALL filesystem edits are preserved
	var rootfsCloneErr error
	if snapErr == nil && inst.opts.RootfsPath != "" {
		rootfsCloneErr = storage.CloneOverlay(inst.opts.RootfsPath, branchRootfs)
	}

	// 4. Resume the parent Firecracker microVM immediately after snapshot + disk clone
	if resumeErr := inst.machine.ResumeVM(ctx); resumeErr != nil {
		inst.logger.Warnf("Failed to resume parent microVM %s after snapshot: %v", inst.id, resumeErr)
	}
	if snapErr != nil {
		return nil, fmt.Errorf("failed to create Firecracker snapshot for %s: %w", inst.id, snapErr)
	}
	if rootfsCloneErr != nil {
		_ = os.Remove(hostMemPath)
		_ = os.Remove(hostSnapPath)
		return nil, fmt.Errorf("failed to clone parent rootfs for branch %s: %w", newID, rootfsCloneErr)
	}

	// 5. Try native Firecracker LoadSnapshot restore in chroot-isolated jailer mode.
	// In jailed mode each microVM runs in its own chroot with canonical paths (rootfs.ext4,
	// vhost.sock), so LoadSnapshot restores exact memory, processes, and CoW disk without
	// colliding with the still-running parent VM.
	if inst.jailDir != "" && inst.hyp != nil && inst.hyp.jailer.Enabled {
		fcBin, err := exec.LookPath("firecracker")
		if err != nil {
			fcBin = "/usr/local/bin/firecracker"
		}
		chrootBase := inst.hyp.jailer.ChrootBaseDir
		if chrootBase == "" {
			chrootBase = "/srv/jailer"
		}
		uid, gid := inst.hyp.jailer.UID, inst.hyp.jailer.GID
		if uid <= 0 {
			uid = 1000
		}
		if gid <= 0 {
			gid = 1000
		}
		childJailID := sanitizeJailID(newID)
		childJailDir := filepath.Join(chrootBase, filepath.Base(fcBin), childJailID)
		childRoot := filepath.Join(childJailDir, "root")
		_ = os.MkdirAll(childRoot, 0700)

		childMem := filepath.Join(childRoot, filepath.Base(hostMemPath))
		childSnap := filepath.Join(childRoot, filepath.Base(hostSnapPath))
		childRootfs := filepath.Join(childRoot, "rootfs.ext4")
		_ = storage.CloneOverlay(hostMemPath, childMem)
		_ = storage.CloneOverlay(hostSnapPath, childSnap)
		_ = os.Link(branchRootfs, childRootfs)
		_ = os.Chown(childMem, uid, gid)
		_ = os.Chown(childSnap, uid, gid)
		_ = os.Chown(childRootfs, uid, gid)
		_ = os.Chown(childRoot, uid, gid)

		// Clean up parent chroot's temporary snapshot files now that child has its own copies
		_ = os.Remove(hostMemPath)
		_ = os.Remove(hostSnapPath)

		branchOpts := inst.opts
		branchOpts.SandboxID = newID
		branchOpts.RootfsPath = branchRootfs
		branchOpts.Language = "python"

		if restored, err := inst.hyp.restoreFromSnapshot(context.Background(), branchOpts, childMem, childSnap, childJailDir); err == nil {
			if waitErr := restored.waitVsockReady(2 * time.Second); waitErr == nil {
				inst.logger.Infof("Branched microVM %s -> %s via native LoadSnapshot", inst.id, newID)
				return restored, nil
			}
			_ = restored.terminate()
		} else {
			inst.logger.Warnf("LoadSnapshot restore for %s fell back to CoW rootfs boot: %v", newID, err)
			_ = os.RemoveAll(childJailDir)
		}
	}

	// 6. Non-jailed (or fallback) path: boot a dedicated Firecracker microVM from the cloned
	// CoW rootfs overlay (preserving all filesystem changes) and hydrate Python state.
	// Use context.Background() so the branched microVM outlives the POST /branch HTTP request.
	var branchTap *network.TapDevice
	ownsTap := false
	if inst.hyp != nil && inst.hyp.netPool != nil {
		if tap, err := inst.hyp.netPool.AcquireTap(); err == nil {
			branchTap = tap
			ownsTap = true
		}
	}

	branchOpts := inst.opts
	branchOpts.SandboxID = newID
	branchOpts.RootfsPath = branchRootfs
	branchOpts.TapDevice = branchTap
	branchOpts.Language = "python"

	branchedInst, err := inst.hyp.bootColdInstance(context.Background(), branchOpts)
	if err != nil {
		if ownsTap && branchTap != nil {
			inst.hyp.netPool.ReleaseTap(branchTap)
		}
		_ = os.Remove(branchRootfs)
		_ = os.Remove(hostMemPath)
		_ = os.Remove(hostSnapPath)
		return nil, fmt.Errorf("failed to boot branched microVM %s: %w", newID, err)
	}
	branchedInst.ownsRootfs = true
	branchedInst.ownsTap = ownsTap
	branchedInst.snapMemPath = hostMemPath
	branchedInst.snapStatePath = hostSnapPath

	if err := branchedInst.waitVsockReady(5 * time.Second); err != nil {
		_ = branchedInst.terminate()
		return nil, fmt.Errorf("branched microVM %s vsock readiness failed: %w", newID, err)
	}

	if exportedStateB64 != "" {
		_, _ = branchedInst.ExecuteLang(ctx, "python", "__airbox_restore__:"+exportedStateB64, "", nil)
	}

	inst.logger.Infof("Branched microVM %s -> %s with CoW rootfs (%s) + snapshot (%s)", inst.id, newID, branchRootfs, hostSnapPath)
	return branchedInst, nil
}

func (inst *FirecrackerInstance) Stop() error {
	// Security: NEVER recycle a used microVM back into the warm pool.
	// Always terminate the dirty VM to prevent cross-request filesystem, memory,
	// process, and Python state leakage, then asynchronously replenish the slot
	// with a brand-new clean microVM.
	if inst.pooled && inst.hyp != nil {
		slot := inst.slot
		tapDev := inst.opts.TapDevice
		hyp := inst.hyp
		_ = inst.terminate()

		if !hyp.closed.Load() {
			hyp.replenishWG.Add(1)
			go func() {
				defer hyp.replenishWG.Done()
				if hyp.closed.Load() {
					if hyp.netPool != nil && tapDev != nil {
						hyp.netPool.ReleaseTap(tapDev)
					}
					return
				}
				replacement, err := hyp.bootWarmSlot(slot, tapDev)
				if err != nil {
					hyp.logger.Warnf("Failed to replenish clean warm Firecracker slot %d: %v", slot, err)
					if hyp.netPool != nil && tapDev != nil {
						hyp.netPool.ReleaseTap(tapDev)
					}
					return
				}
				if hyp.closed.Load() {
					_ = replacement.terminate()
					if hyp.netPool != nil && tapDev != nil {
						hyp.netPool.ReleaseTap(tapDev)
					}
					return
				}
				select {
				case hyp.warmPool <- replacement:
				default:
					_ = replacement.terminate()
					if hyp.netPool != nil && tapDev != nil {
						hyp.netPool.ReleaseTap(tapDev)
					}
				}
			}()
		} else if hyp.netPool != nil && tapDev != nil {
			hyp.netPool.ReleaseTap(tapDev)
		}
		return nil
	}

	return inst.terminate()
}

func (h *FirecrackerHypervisor) Close() error {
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

func (inst *FirecrackerInstance) terminate() error {
	inst.logger.Infof("Stopping Firecracker microVM %s", inst.id)

	if err := inst.machine.StopVMM(); err != nil {
		inst.logger.Warnf("VM graceful StopVMM returned: %v", err)
	}

	_ = inst.machine.Wait(inst.ctx)
	inst.cancel()

	if inst.jailDir != "" {
		_ = os.RemoveAll(inst.jailDir)
	} else {
		_ = os.Remove(inst.socketPath)
		_ = os.Remove(inst.vsockPath)
	}
	if inst.snapMemPath != "" {
		_ = os.Remove(inst.snapMemPath)
	}
	if inst.snapStatePath != "" {
		_ = os.Remove(inst.snapStatePath)
	}
	if inst.pooled || inst.ownsRootfs {
		_ = os.Remove(inst.opts.RootfsPath)
		if inst.jailDir != "" {
			_ = os.Remove(filepath.Dir(inst.opts.RootfsPath))
		}
	}
	if inst.ownsTap && inst.hyp != nil && inst.hyp.netPool != nil && inst.opts.TapDevice != nil {
		inst.hyp.netPool.ReleaseTap(inst.opts.TapDevice)
		inst.ownsTap = false
	}
	return nil
}
