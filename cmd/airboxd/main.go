package main

import (
	"context"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/shantanuroy/airbox/pkg/sandbox"
	"github.com/sirupsen/logrus"
)

func main() {
	var (
		port                string
		kernelPath          string
		rootfsPath          string
		overlayDir          string
		tapPoolSize         int
		warmPoolSize        int
		defaultVcpus        int64
		defaultMemMib       int64
		sandboxTTL          time.Duration
		jobTTL              time.Duration
		logLevel            string
		apiKey              string
		maxBodyBytes        int64
		rateLimitRPS        float64
		rateLimitBurst      int
		jailerEnabled       bool
		jailerBin           string
		jailerUID           int
		jailerGID           int
		jailerChrootBaseDir string
		jailerCgroupVersion string
		jailerParentCgroup  string
	)

	flag.StringVar(&port, "port", "8080", "Port for the Airbox API daemon to listen on")
	flag.StringVar(&kernelPath, "kernel", "assets/vmlinux", "Path to uncompressed vmlinux kernel")
	flag.StringVar(&rootfsPath, "rootfs", "assets/rootfs.ext4", "Path to base rootfs ext4 image")
	flag.StringVar(&overlayDir, "overlay-dir", "", "Directory for ephemeral tmpfs/ext4 overlays")
	flag.IntVar(&tapPoolSize, "tap-pool-size", 100, "Number of pre-warmed TAP network devices")
	flag.IntVar(&warmPoolSize, "warm-pool-size", 10, "Number of pre-warmed Firecracker microVMs (0 for cold-boot mode)")
	flag.Int64Var(&defaultVcpus, "vcpus", 1, "Default vCPU count per microVM (1-8)")
	flag.Int64Var(&defaultMemMib, "mem-mib", 256, "Default memory in MiB per microVM (128-4096)")
	flag.DurationVar(&sandboxTTL, "sandbox-ttl", 15*time.Minute, "Idle TTL before pinned/branched sandboxes are automatically reaped")
	flag.DurationVar(&jobTTL, "job-ttl", 30*time.Minute, "Retention TTL for completed/cancelled background jobs")
	flag.StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&apiKey, "api-key", "", "API key for Bearer/X-API-Key authentication (defaults to AIRBOX_API_KEY env var)")
	flag.Int64Var(&maxBodyBytes, "max-body-bytes", api.DefaultMaxBodyBytes, "Maximum allowed HTTP request body size in bytes")
	flag.Float64Var(&rateLimitRPS, "rate-limit-rps", 100, "Per-IP rate limit in requests per second (0 to disable)")
	flag.IntVar(&rateLimitBurst, "rate-limit-burst", 200, "Per-IP rate limit burst capacity")
	flag.BoolVar(&jailerEnabled, "jailer", false, "Run Firecracker microVMs inside the Firecracker jailer (chroot + UID/GID drop + cgroups)")
	flag.StringVar(&jailerBin, "jailer-bin", "/usr/local/bin/jailer", "Path to the Firecracker jailer binary")
	flag.IntVar(&jailerUID, "jailer-uid", 1000, "Unprivileged UID for jailed Firecracker processes")
	flag.IntVar(&jailerGID, "jailer-gid", 1000, "Unprivileged GID for jailed Firecracker processes")
	flag.StringVar(&jailerChrootBaseDir, "jailer-chroot-base", "/srv/jailer", "Base directory for Firecracker jailer chroots")
	flag.StringVar(&jailerCgroupVersion, "jailer-cgroup-version", "2", "Cgroup version for Firecracker jailer (1 or 2)")
	flag.StringVar(&jailerParentCgroup, "jailer-parent-cgroup", "airbox", "Parent cgroup for jailed Firecracker microVMs")
	flag.Parse()

	if apiKey == "" {
		apiKey = os.Getenv("AIRBOX_API_KEY")
	}

	log := logrus.New()
	log.SetFormatter(&logrus.TextFormatter{
		FullTimestamp:   true,
		TimestampFormat: "2006-01-02 15:04:05.000",
	})

	lvl, err := logrus.ParseLevel(logLevel)
	if err == nil {
		log.SetLevel(lvl)
	}

	log.Infof("Initializing Airbox Sub-100ms Sandbox Daemon (Kernel: %s, Rootfs: %s)", kernelPath, rootfsPath)

	if apiKey == "" {
		log.Warn("SECURITY WARNING: --api-key / AIRBOX_API_KEY is not set; HTTP API is unauthenticated!")
	}

	// Initialize Sandbox Manager (Hypervisor driver, TAP pool, Overlay storage)
	cfg := sandbox.Config{
		KernelPath:        kernelPath,
		RootfsPath:        rootfsPath,
		OverlayDir:        overlayDir,
		PoolSize:          tapPoolSize,
		WarmPoolSize:      warmPoolSize,
		DefaultVcpuCount:  defaultVcpus,
		DefaultMemSizeMib: defaultMemMib,
		PinnedTTL:         sandboxTTL,
		JobTTL:            jobTTL,
		Jailer: sandbox.JailerConfig{
			Enabled:       jailerEnabled,
			BinaryPath:    jailerBin,
			UID:           jailerUID,
			GID:           jailerGID,
			ChrootBaseDir: jailerChrootBaseDir,
			CgroupVersion: jailerCgroupVersion,
			ParentCgroup:  jailerParentCgroup,
		},
	}

	mgr, err := sandbox.NewManager(cfg, log)
	if err != nil {
		log.Fatalf("Failed to initialize sandbox manager: %v", err)
	}
	defer mgr.Close()

	log.Infof("Sandbox Manager ready using driver [%s], KVM ready: %v, TAP pool: %d, Jailer: %v",
		mgr.HypervisorName(), mgr.KvmAvailable(), mgr.AvailableTaps(), jailerEnabled)

	// Initialize API Server with security middleware
	secCfg := api.SecurityConfig{
		APIKey:         apiKey,
		MaxBodyBytes:   maxBodyBytes,
		RateLimitRPS:   rateLimitRPS,
		RateLimitBurst: rateLimitBurst,
	}
	apiServer := api.NewServerWithSecurity(mgr, log, secCfg)
	router := apiServer.Routes()

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Start HTTP Server in background goroutine
	go func() {
		log.Infof("Airbox daemon listening on http://0.0.0.0:%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server failure: %v", err)
		}
	}()

	// Graceful shutdown on OS signals (Ctrl+C, SIGTERM)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info("Shutting down Airbox daemon gracefully...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Errorf("Server forced shutdown: %v", err)
	}

	log.Info("Airbox daemon exited successfully")
}
