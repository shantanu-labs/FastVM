//go:build linux
// +build linux

package network

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/sirupsen/logrus"
)

const (
	airboxInputChain   = "AIRBOX-INPUT"
	airboxForwardChain = "AIRBOX-FORWARD"
)

var (
	configuredTaps sync.Map
	chainsInitMu   sync.Mutex
	chainsInitDone bool
)

// blockedIPv4CIDRs are private, link-local, metadata, CGNAT, loopback, and reserved ranges
// that microVMs must never be able to reach.
var blockedIPv4CIDRs = []string{
	"169.254.0.0/16", // Link-local & AWS/GCP/Azure IMDS (169.254.169.254)
	"100.64.0.0/10",  // RFC 6598 CGNAT / Tailscale / cloud internal
	"10.0.0.0/8",     // RFC 1918
	"172.16.0.0/12",  // RFC 1918 (also isolates sibling microVMs on 172.16.x.x)
	"192.168.0.0/16", // RFC 1918
	"127.0.0.0/8",    // Loopback
	"224.0.0.0/4",    // Multicast
	"240.0.0.0/4",    // Reserved
}

// detectDefaultIface finds the host's default route interface (e.g. ens4 on GCP, eth0 on AWS).
func detectDefaultIface() string {
	out, err := exec.Command("sh", "-c", "ip route show default | awk '/default/ {print $5; exit}'").Output()
	if err == nil {
		iface := strings.TrimSpace(string(out))
		if iface != "" {
			return iface
		}
	}
	return "eth0"
}

func runTool(bin string, args []string, log *logrus.Logger) {
	if out, err := exec.Command(bin, args...).CombinedOutput(); err != nil {
		log.Warnf("%s %v warning: %v (%s)", bin, args, err, strings.TrimSpace(string(out)))
	}
}

func ensureChain(bin string, chain string) {
	_ = exec.Command(bin, "-N", chain).Run()
}

// ensureRule checks if an iptables/ip6tables rule exists (-C) before inserting/appending it.
func ensureRule(bin string, table string, action string, chain string, ruleArgs []string, log *logrus.Logger) {
	checkArgs := []string{}
	if table != "" {
		checkArgs = append(checkArgs, "-t", table)
	}
	checkArgs = append(checkArgs, "-C", chain)
	checkArgs = append(checkArgs, ruleArgs...)
	if err := exec.Command(bin, checkArgs...).Run(); err == nil {
		return
	}

	applyArgs := []string{}
	if table != "" {
		applyArgs = append(applyArgs, "-t", table)
	}
	applyArgs = append(applyArgs, action, chain)
	applyArgs = append(applyArgs, ruleArgs...)
	runTool(bin, applyArgs, log)
}

func ensureAirboxChains(log *logrus.Logger) {
	chainsInitMu.Lock()
	defer chainsInitMu.Unlock()
	if chainsInitDone {
		return
	}

	for _, bin := range []string{"iptables", "ip6tables"} {
		if _, err := exec.LookPath(bin); err != nil {
			continue
		}
		ensureChain(bin, airboxInputChain)
		ensureChain(bin, airboxForwardChain)
		ensureRule(bin, "", "-I", "INPUT", []string{"-j", airboxInputChain}, log)
		ensureRule(bin, "", "-I", "FORWARD", []string{"-j", airboxForwardChain}, log)
	}

	chainsInitDone = true
}

// SetupFirewallRules applies strict IPv4 and IPv6 egress/SSRF lockdown for a microVM TAP device.
func SetupFirewallRules(egressIface string, tapName string, log *logrus.Logger) error {
	if _, loaded := configuredTaps.LoadOrStore(tapName, true); loaded {
		return nil
	}
	if egressIface == "" {
		egressIface = detectDefaultIface()
	}

	ensureAirboxChains(log)

	// 1. Enable IPv4 forwarding and disable IPv6 on the TAP device to prevent IPv6 bypasses
	_ = exec.Command("sysctl", "-w", "net.ipv4.ip_forward=1").Run()
	_ = os.WriteFile(fmt.Sprintf("/proc/sys/net/ipv6/conf/%s/disable_ipv6", tapName), []byte("1\n"), 0644)

	// 2. Configure NAT masquerading for outbound IPv4 internet traffic
	ensureRule("iptables", "nat", "-A", "POSTROUTING", []string{"-o", egressIface, "-j", "MASQUERADE"}, log)

	// 3. Protect Host: drop all direct IPv4/IPv6 traffic targeting the host from this TAP
	ensureRule("iptables", "", "-A", airboxInputChain, []string{"-i", tapName, "-j", "DROP"}, log)

	// 4. Block all IPv4 private, CGNAT, link-local, metadata, loopback, and reserved CIDRs first
	for _, cidr := range blockedIPv4CIDRs {
		ensureRule("iptables", "", "-I", airboxForwardChain, []string{"-i", tapName, "-d", cidr, "-j", "DROP"}, log)
	}

	// 5. Allow established return traffic and public IPv4 egress; default DROP everything else from tapName
	ensureRule("iptables", "", "-A", airboxForwardChain, []string{"-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"}, log)
	ensureRule("iptables", "", "-A", airboxForwardChain, []string{"-i", tapName, "-o", egressIface, "-j", "ACCEPT"}, log)
	ensureRule("iptables", "", "-A", airboxForwardChain, []string{"-i", tapName, "-j", "DROP"}, log)

	// 6. Drop all IPv6 traffic from this TAP in ip6tables (defense in depth alongside disable_ipv6)
	if _, err := exec.LookPath("ip6tables"); err == nil {
		ensureRule("ip6tables", "", "-A", airboxInputChain, []string{"-i", tapName, "-j", "DROP"}, log)
		ensureRule("ip6tables", "", "-A", airboxForwardChain, []string{"-i", tapName, "-j", "DROP"}, log)
	}

	log.Infof("Configured strict IPv4/IPv6 firewall and SSRF lockdown for %s (egress: %s)", tapName, egressIface)
	return nil
}

// CleanupFirewallRules flushes and removes all Airbox custom iptables/ip6tables chains on daemon shutdown.
func CleanupFirewallRules(log *logrus.Logger) {
	chainsInitMu.Lock()
	defer chainsInitMu.Unlock()

	for _, bin := range []string{"iptables", "ip6tables"} {
		if _, err := exec.LookPath(bin); err != nil {
			continue
		}
		_ = exec.Command(bin, "-D", "INPUT", "-j", airboxInputChain).Run()
		_ = exec.Command(bin, "-D", "FORWARD", "-j", airboxForwardChain).Run()
		_ = exec.Command(bin, "-F", airboxInputChain).Run()
		_ = exec.Command(bin, "-X", airboxInputChain).Run()
		_ = exec.Command(bin, "-F", airboxForwardChain).Run()
		_ = exec.Command(bin, "-X", airboxForwardChain).Run()
	}

	configuredTaps.Range(func(key, _ any) bool {
		configuredTaps.Delete(key)
		return true
	})
	chainsInitDone = false
	if log != nil {
		log.Info("Cleaned up Airbox IPv4/IPv6 firewall chains")
	}
}
