package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// ExecutionRequest represents the payload from the host over VSOCK.
type ExecutionRequest struct {
	Language  string            `json:"language"`
	Code      string            `json:"code"`
	Stdin     string            `json:"stdin,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
}

const maxOutputBytes = 1 << 20 // 1 MiB cap per stdout/stderr stream

type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := l.max - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		l.truncated = true
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	if l.truncated {
		return l.buf.String() + "\n[output truncated at 1 MiB]"
	}
	return l.buf.String()
}

// ExecutionResponse returns outputs and execution stats back to the host.
type ExecutionResponse struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// pyWorker manages a pre-initialized Python 3 interpreter inside the guest microVM
// to avoid paying Python's ~25ms interpreter startup cost on every sub-100ms request.
type pyWorker struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	uid    uint32
	gid    uint32
}

var guestPyWorker = &pyWorker{uid: 65534, gid: 65534}

const pyLoopScript = `
import sys, json, io, os, pickle, traceback, contextlib, marshal, types, resource

# Enforce kernel-level resource limits on the unprivileged worker process
# so fork bombs, FD exhaustion, and disk-fill attacks are contained even on the fast path.
for _lim_name, _lim_val in (
    ("RLIMIT_NPROC", (32, 32)),
    ("RLIMIT_NOFILE", (256, 256)),
    ("RLIMIT_FSIZE", (64 * 1024 * 1024, 64 * 1024 * 1024)),
):
    _lim = getattr(resource, _lim_name, None)
    if _lim is not None:
        try:
            resource.setrlimit(_lim, _lim_val)
        except Exception:
            pass

MAX_OUT = 1024 * 1024
STATE_FILE = "/tmp/airbox_py_state.pkl"
ns = {"__name__": "__main__"}
def _hydrate_ns(raw_dict):
    for rk, rv in raw_dict.items():
        if isinstance(rv, tuple) and len(rv) == 4 and rv[0] == "__airbox_func__":
            ns[rk] = types.FunctionType(marshal.loads(rv[1]), ns, rv[2], rv[3])
        else:
            ns[rk] = rv

if os.path.exists(STATE_FILE):
    try:
        with open(STATE_FILE, "rb") as f:
            _hydrate_ns(pickle.load(f))
    except Exception:
        pass

while True:
    line = sys.stdin.readline()
    if not line:
        break
    try:
        req = json.loads(line)
    except Exception:
        continue
    code = req.get("code", "")
    if code == "__airbox_export__":
        b64 = ""
        if os.path.exists(STATE_FILE):
            try:
                import base64
                with open(STATE_FILE, "rb") as f:
                    b64 = base64.b64encode(f.read()).decode("ascii")
            except Exception:
                pass
        sys.stdout.write(json.dumps({"stdout": b64, "stderr": "", "exit_code": 0, "error": ""}) + "\n")
        sys.stdout.flush()
        continue
    if code.startswith("__airbox_restore__:"):
        b64 = code.split(":", 1)[1].strip()
        if b64:
            try:
                import base64
                raw = base64.b64decode(b64)
                with open(STATE_FILE, "wb") as f:
                    f.write(raw)
                ns.clear()
                ns["__name__"] = "__main__"
                _hydrate_ns(pickle.loads(raw))
            except Exception as e:
                sys.stdout.write(json.dumps({"stdout": "", "stderr": str(e), "exit_code": 1, "error": str(e)}) + "\n")
                sys.stdout.flush()
                continue
        sys.stdout.write(json.dumps({"stdout": "ok", "stderr": "", "exit_code": 0, "error": ""}) + "\n")
        sys.stdout.flush()
        continue
    out_buf = io.StringIO()
    err_buf = io.StringIO()
    exit_code = 0
    err_str = ""
    with contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
        try:
            exec(compile(code, "<sandbox>", "exec"), ns)
            save_dict = {}
            for k, v in list(ns.items()):
                if k.startswith("__"):
                    continue
                if isinstance(v, types.FunctionType):
                    try:
                        save_dict[k] = ("__airbox_func__", marshal.dumps(v.__code__), v.__name__, v.__defaults__)
                    except Exception:
                        pass
                    continue
                try:
                    pickle.dumps(v)
                    save_dict[k] = v
                except Exception:
                    pass
            try:
                with open(STATE_FILE, "wb") as f:
                    pickle.dump(save_dict, f)
            except Exception:
                pass
        except SystemExit as e:
            if isinstance(e.code, int):
                exit_code = e.code
            elif e.code is None:
                exit_code = 0
            else:
                exit_code = 1
                err_buf.write(str(e.code) + "\n")
            if exit_code != 0:
                err_str = f"exit status {exit_code}"
        except BaseException:
            traceback.print_exc(file=err_buf)
            exit_code = 1
            err_str = "exit status 1"
    out_val = out_buf.getvalue()
    err_val = err_buf.getvalue()
    if len(out_val) > MAX_OUT:
        out_val = out_val[:MAX_OUT] + "\n[output truncated at 1 MiB]"
    if len(err_val) > MAX_OUT:
        err_val = err_val[:MAX_OUT] + "\n[output truncated at 1 MiB]"
    resp = {
        "stdout": out_val,
        "stderr": err_val,
        "exit_code": exit_code,
        "error": err_str,
    }
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`

func (w *pyWorker) ensureStarted() error {
	if w.cmd != nil && w.cmd.Process != nil {
		return nil
	}
	cmd := exec.Command("python3", "-u", "-c", pyLoopScript)
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
	}
	applySandboxCredentials(cmd, w.uid, w.gid)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w.cmd = cmd
	w.stdin = stdin
	w.stdout = bufio.NewReader(stdoutPipe)
	return nil
}

func (w *pyWorker) resetLocked() {
	if w.cmd != nil {
		killProcessGroup(w.cmd)
		_ = w.cmd.Wait()
		w.cmd = nil
		w.stdin = nil
		w.stdout = nil
	}
}

func (w *pyWorker) eval(code string, timeout time.Duration) (ExecutionResponse, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStarted(); err != nil {
		return ExecutionResponse{}, false
	}

	start := time.Now()
	payload, _ := json.Marshal(map[string]string{"code": code})
	if _, err := w.stdin.Write(append(payload, '\n')); err != nil {
		w.resetLocked()
		return ExecutionResponse{}, false
	}

	type readResult struct {
		line []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func(r *bufio.Reader) {
		line, err := r.ReadBytes('\n')
		ch <- readResult{line: line, err: err}
	}(w.stdout)

	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var line []byte
	select {
	case res := <-ch:
		if res.err != nil {
			w.resetLocked()
			return ExecutionResponse{}, false
		}
		line = res.line
	case <-timer.C:
		w.resetLocked()
		dur := time.Since(start).Milliseconds()
		if dur == 0 {
			dur = 1
		}
		return ExecutionResponse{
			ExitCode:   124,
			DurationMs: dur,
			Error:      "execution exceeded timeout threshold",
		}, true
	}

	var resp ExecutionResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return ExecutionResponse{}, false
	}
	dur := time.Since(start).Milliseconds()
	if dur == 0 {
		dur = 1
	}
	resp.DurationMs = dur
	return resp, true
}

var (
	sandboxUID uint32 = 65534
	sandboxGID uint32 = 65534
)

func main() {
	var (
		socketPath    string
		port          int
		guestIP       string
		gatewayIP     string
		dnsServer     string
		autoConfigNet bool
		uidFlag       uint
		gidFlag       uint
	)

	flag.StringVar(&socketPath, "socket", "/tmp/agent-init.sock", "UNIX socket path fallback")
	flag.IntVar(&port, "port", 5000, "Port to listen on")
	flag.BoolVar(&autoConfigNet, "auto-net", false, "Auto configure guest network interface")
	flag.StringVar(&guestIP, "guest-ip", "172.16.0.2/30", "Guest IP and CIDR mask")
	flag.StringVar(&gatewayIP, "gateway-ip", "172.16.0.1", "Host gateway IP")
	flag.StringVar(&dnsServer, "dns", "1.1.1.1", "Public DNS server")
	flag.UintVar(&uidFlag, "sandbox-uid", 65534, "Unprivileged UID for executing user payloads (default: nobody)")
	flag.UintVar(&gidFlag, "sandbox-gid", 65534, "Unprivileged GID for executing user payloads (default: nogroup)")
	flag.Parse()

	sandboxUID = uint32(uidFlag)
	sandboxGID = uint32(gidFlag)
	guestPyWorker.uid = sandboxUID
	guestPyWorker.gid = sandboxGID

	log := logrus.New()
	log.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})
	mountInitFilesystems(log)
	prepareWorkspaceDir(sandboxUID, sandboxGID)
	log.Info("Starting Airbox in-guest agent-init daemon...")

	// Pre-warm in-guest Python interpreter
	guestPyWorker.mu.Lock()
	_ = guestPyWorker.ensureStarted()
	guestPyWorker.mu.Unlock()

	// Check /proc/cmdline for airbox_ip and airbox_gw when booted as PID 1 init
	if cmdline, err := os.ReadFile("/proc/cmdline"); err == nil {
		for _, token := range strings.Fields(string(cmdline)) {
			if strings.HasPrefix(token, "airbox_ip=") {
				guestIP = strings.TrimPrefix(token, "airbox_ip=")
				autoConfigNet = true
			} else if strings.HasPrefix(token, "airbox_gw=") {
				gatewayIP = strings.TrimPrefix(token, "airbox_gw=")
				autoConfigNet = true
			}
		}
	}

	// 1. Start AF_VSOCK listener immediately (for Firecracker virtio-vsock)
	startVsockServer(port, log)

	// 2. Optionally configure guest network interfaces
	if autoConfigNet {
		configureNetwork(guestIP, gatewayIP, dnsServer, log)
	}

	// 3. Start listener (Unix domain socket or TCP fallback)
	_ = os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		// Fallback to TCP if unix domain socket fails
		listener, err = net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
		if err != nil {
			log.Fatalf("Failed to bind agent-init listener: %v", err)
		}
		log.Infof("Listening on TCP :%d", port)
	} else {
		log.Infof("Listening on UNIX socket %s", socketPath)
	}
	defer listener.Close()

	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Warnf("Accept connection error: %v", err)
			continue
		}

		go handleConnection(conn, log)
	}
}

func handleConnection(conn net.Conn, log *logrus.Logger) {
	defer conn.Close()

	var req ExecutionRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		log.Warnf("Failed to decode payload: %v", err)
		_ = json.NewEncoder(conn).Encode(ExecutionResponse{
			ExitCode: 1,
			Error:    fmt.Sprintf("invalid payload: %v", err),
		})
		return
	}

	resp := runPayload(req, log)
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		log.Warnf("Failed to send response back to host: %v", err)
	}
}

func runPayload(req ExecutionRequest, log *logrus.Logger) ExecutionResponse {
	start := time.Now()
	lang := strings.ToLower(req.Language)
	if lang == "" {
		lang = "python"
	}

	timeout := 10 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}

	// Fast path for Python inside the pre-warmed unprivileged in-guest interpreter.
	// Resource limits (RLIMIT_NPROC, RLIMIT_NOFILE, RLIMIT_FSIZE) and execution timeouts
	// are enforced by the kernel and worker supervisor rather than brittle string matching.
	if (lang == "python" || lang == "python3") && req.Stdin == "" && len(req.Env) == 0 {
		if resp, ok := guestPyWorker.eval(req.Code, timeout); ok {
			return resp
		}
	}

	var cmd *exec.Cmd
	baseEnv := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
	}
	switch lang {
	case "python", "python3":
		cmd = exec.Command("sh", "-c", `ulimit -u 32 2>/dev/null || true; ulimit -n 256 2>/dev/null || true; exec python3 -c "$AIRBOX_CODE"`)
		cmd.Env = append(baseEnv, "AIRBOX_CODE="+req.Code)
	case "bash":
		cmd = exec.Command("sh", "-c", `ulimit -u 32 2>/dev/null || true; ulimit -n 256 2>/dev/null || true; exec bash -c "$AIRBOX_CODE"`)
		cmd.Env = append(baseEnv, "AIRBOX_CODE="+req.Code)
	case "sh":
		cmd = exec.Command("sh", "-c", `ulimit -u 32 2>/dev/null || true; ulimit -n 256 2>/dev/null || true; exec sh -c "$AIRBOX_CODE"`)
		cmd.Env = append(baseEnv, "AIRBOX_CODE="+req.Code)
	case "node", "javascript":
		cmd = exec.Command("sh", "-c", `ulimit -u 32 2>/dev/null || true; ulimit -n 256 2>/dev/null || true; exec node -e "$AIRBOX_CODE"`)
		cmd.Env = append(baseEnv, "AIRBOX_CODE="+req.Code)
	default:
		cmd = exec.Command("sh", "-c", `ulimit -u 32 2>/dev/null || true; ulimit -n 256 2>/dev/null || true; exec sh -c "$AIRBOX_CODE"`)
		cmd.Env = append(baseEnv, "AIRBOX_CODE="+req.Code)
	}

	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	applySandboxCredentials(cmd, sandboxUID, sandboxGID)

	stdoutBuf := &limitedBuffer{max: maxOutputBytes}
	stderrBuf := &limitedBuffer{max: maxOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}

	if err := cmd.Start(); err != nil {
		return ExecutionResponse{
			ExitCode:   1,
			DurationMs: max(1, time.Since(start).Milliseconds()),
			Error:      err.Error(),
		}
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var err error
	timedOut := false
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err = <-waitCh:
	case <-timer.C:
		timedOut = true
		killProcessGroup(cmd)
		<-waitCh
	}

	durationMs := time.Since(start).Milliseconds()
	if durationMs == 0 {
		durationMs = 1
	}

	if timedOut {
		return ExecutionResponse{
			Stdout:     stdoutBuf.String(),
			Stderr:     stderrBuf.String(),
			ExitCode:   124,
			DurationMs: durationMs,
			Error:      "execution exceeded timeout threshold",
		}
	}

	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
			if exitCode <= 0 {
				exitCode = 137 // Killed by signal (e.g. SIGKILL / OOM-killer)
			}
		} else {
			exitCode = 1
		}
	}

	errStr := ""
	if err != nil {
		errStr = err.Error()
	}

	return ExecutionResponse{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		ExitCode:   exitCode,
		DurationMs: durationMs,
		Error:      errStr,
	}
}

func configureNetwork(guestIP, gatewayIP, dnsServer string, log *logrus.Logger) {
	log.Infof("Configuring guest network interface: IP=%s, Gateway=%s, DNS=%s", guestIP, gatewayIP, dnsServer)

	commands := [][]string{
		{"ip", "addr", "add", guestIP, "dev", "eth0"},
		{"ip", "link", "set", "eth0", "up"},
		{"ip", "route", "add", "default", "via", gatewayIP, "dev", "eth0"},
	}

	for _, cmdArgs := range commands {
		cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
		if out, err := cmd.CombinedOutput(); err != nil {
			log.Warnf("Network command %v failed: %v (%s)", cmdArgs, err, string(out))
		}
	}

	// Set DNS resolver
	resolvConf := fmt.Sprintf("nameserver %s\n", dnsServer)
	if err := os.WriteFile("/etc/resolv.conf", []byte(resolvConf), 0644); err != nil {
		log.Warnf("Failed to write /etc/resolv.conf: %v", err)
	}
}
