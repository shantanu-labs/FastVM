//go:build linux
// +build linux

package main

import (
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
)

type vsockConn struct {
	fd int
}

func (c *vsockConn) Read(b []byte) (int, error) {
	n, err := unix.Read(c.fd, b)
	if n < 0 {
		n = 0
	}
	return n, err
}

func (c *vsockConn) Write(b []byte) (int, error) {
	return unix.Write(c.fd, b)
}

func (c *vsockConn) Close() error {
	return unix.Close(c.fd)
}

func (c *vsockConn) LocalAddr() net.Addr                { return nil }
func (c *vsockConn) RemoteAddr() net.Addr               { return nil }
func (c *vsockConn) SetDeadline(t time.Time) error      { return nil }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return nil }

func mountInitFilesystems(log *logrus.Logger) {
	if os.Getpid() != 1 {
		return
	}

	// If booted as /init inside a minimal initrd (e.g. Apple Silicon Virtualization.framework
	// on macOS where ext4 isn't loop-mounted on the host), mount /dev/vda, install ourselves
	// at /sbin/agent-init, chroot into the real Ubuntu rootfs, and re-exec as PID 1.
	if _, err := os.Stat("/etc/os-release"); os.IsNotExist(err) {
		bootstrapRootfsFromInitrd(log)
	}

	_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	_ = os.MkdirAll("/proc", 0755)
	_ = os.MkdirAll("/sys", 0755)
	_ = os.MkdirAll("/dev", 0755)
	_ = os.MkdirAll("/tmp", 01777)

	_ = syscall.Mount("proc", "/proc", "proc", 0, "")
	_ = syscall.Mount("sysfs", "/sys", "sysfs", 0, "")
	_ = syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, "")
	_ = syscall.Mount("tmpfs", "/tmp", "tmpfs", 0, "")
	_ = os.Chmod("/tmp", 01777)

	// Protect PID 1 (agent-init) from guest kernel OOM-killer and cap max threads to contain fork bombs
	_ = os.WriteFile("/proc/1/oom_score_adj", []byte("-1000\n"), 0644)
	_ = os.WriteFile("/proc/sys/kernel/threads-max", []byte("128\n"), 0644)
}

func bootstrapRootfsFromInitrd(log *logrus.Logger) {
	_ = os.MkdirAll("/dev", 0755)
	_ = os.MkdirAll("/mnt", 0755)
	_ = syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, "")

	// Wait briefly for virtio-blk (/dev/vda) to settle
	for i := 0; i < 40; i++ {
		if _, err := os.Stat("/dev/vda"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := syscall.Mount("/dev/vda", "/mnt", "ext4", 0, ""); err != nil {
		log.Warnf("initrd mount /dev/vda failed: %v", err)
		return
	}

	// Copy /init (this binary) into the real rootfs at /sbin/agent-init
	if selfBytes, err := os.ReadFile("/init"); err == nil {
		_ = os.MkdirAll("/mnt/sbin", 0755)
		_ = os.WriteFile("/mnt/sbin/agent-init", selfBytes, 0755)
	}

	if err := syscall.Chroot("/mnt"); err != nil {
		log.Warnf("initrd chroot /mnt failed: %v", err)
		return
	}
	_ = os.Chdir("/")
	_ = syscall.Exec("/sbin/agent-init", []string{"/sbin/agent-init"}, []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	})
}

// prepareWorkspaceDir ensures /workspace exists and is owned by the unprivileged sandbox UID/GID
// so coding agents (e.g. OpenHands) running as nobody (65534:65534) can read and write workspace files.
func prepareWorkspaceDir(uid, gid uint32) {
	if os.Geteuid() != 0 {
		return
	}
	_ = os.MkdirAll("/workspace", 0755)
	if uid > 0 {
		_ = os.Chown("/workspace", int(uid), int(gid))
	}
}

// applySandboxCredentials drops child process privileges to an unprivileged UID/GID
// and places the child in its own process group so timeouts can kill all descendants.
func applySandboxCredentials(cmd *exec.Cmd, uid, gid uint32) {
	attr := &syscall.SysProcAttr{
		Setpgid: true,
	}
	if os.Geteuid() == 0 && uid > 0 {
		attr.Credential = &syscall.Credential{
			Uid: uid,
			Gid: gid,
		}
	}
	cmd.SysProcAttr = attr
}

// killProcessGroup terminates the child process and all processes in its process group.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

func startVsockServer(port int, log *logrus.Logger) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		log.Debugf("AF_VSOCK socket unavailable: %v", err)
		return
	}

	sa := &unix.SockaddrVM{
		CID:  unix.VMADDR_CID_ANY,
		Port: uint32(port),
	}
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		log.Warnf("AF_VSOCK bind on port %d failed: %v", port, err)
		return
	}

	if err := unix.Listen(fd, 64); err != nil {
		_ = unix.Close(fd)
		log.Warnf("AF_VSOCK listen on port %d failed: %v", port, err)
		return
	}

	log.Infof("Listening on AF_VSOCK port %d", port)
	go func() {
		for {
			nfd, _, err := unix.Accept(fd)
			if err != nil {
				continue
			}
			go handleConnection(&vsockConn{fd: nfd}, log)
		}
	}()
}
