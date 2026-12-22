// Package hotspot configures macOS Internet Sharing to share the active
// BetterTether tunnel with other devices over Wi-Fi.
package hotspot

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	plistBuddyPath = "/usr/libexec/PlistBuddy"
	launchctlPath  = "/bin/launchctl"
	killallPath    = "/usr/bin/killall"
	pkillPath      = "/usr/bin/pkill"
	pgrepPath      = "/usr/bin/pgrep"
	ifconfigPath   = "/sbin/ifconfig"
	networksetup   = "/usr/sbin/networksetup"
	sysctlPath     = "/usr/sbin/sysctl"
	pfctlPath      = "/sbin/pfctl"

	natJobLabel = "com.apple.NetworkSharing"
	natJobPlist = "/System/Library/LaunchDaemons/com.apple.NetworkSharing.plist"
)

// Status describes the current hotspot state.
type Status struct {
	Enabled     bool   `json:"enabled"`
	Mode        string `json:"mode,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	ShareDevice string `json:"shareDevice,omitempty"`
	Network     string `json:"network,omitempty"`
}

type persistedState struct {
	Status
	ForwardingWasEnabled bool `json:"forwardingWasEnabled"`
	ForwardingChanged    bool `json:"forwardingChanged"`
	PFEnabled            bool `json:"pfEnabled"`
	CreatedBridge        bool `json:"createdBridge"`
}

type commandRunner func(name, stdin string, args ...string) (string, error)

// Options allows tests to replace system paths, commands, and timing.
type Options struct {
	PlistPath   string
	BackupPath  string
	StatePath   string
	ShareDevice string
	Timeout     time.Duration
	Run         commandRunner
	Sleep       func(time.Duration)
}

// Manager owns the Internet Sharing configuration for BetterTether.
type Manager struct {
	mu          sync.Mutex
	plistPath   string
	backupPath  string
	statePath   string
	shareDevice string
	timeout     time.Duration
	run         commandRunner
	sleep       func(time.Duration)
	state       *persistedState
}

// New creates a Manager with macOS defaults when fields are left empty.
func New(opts Options) *Manager {
	m := &Manager{
		plistPath:   opts.PlistPath,
		backupPath:  opts.BackupPath,
		statePath:   opts.StatePath,
		shareDevice: opts.ShareDevice,
		timeout:     opts.Timeout,
		run:         opts.Run,
		sleep:       opts.Sleep,
	}
	if m.plistPath == "" {
		m.plistPath = "/Library/Preferences/SystemConfiguration/com.apple.nat.plist"
	}
	if m.backupPath == "" {
		m.backupPath = "/Library/Application Support/BetterTether/com.apple.nat.plist.backup"
	}
	if m.statePath == "" {
		m.statePath = "/Library/Application Support/BetterTether/hotspot.state"
	}
	if m.timeout <= 0 {
		m.timeout = 6 * time.Second
	}
	if m.run == nil {
		m.run = runCommand
	}
	if m.sleep == nil {
		m.sleep = time.Sleep
	}
	return m
}

func runCommand(name, stdin string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (m *Manager) runCmd(name string, args ...string) (string, error) {
	return m.run(name, "", args...)
}

// Status returns the cached hotspot state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == nil {
		return Status{}
	}
	return m.state.Status
}

// CleanupStale restores a previous run's Internet Sharing configuration, for
// example after a daemon crash or a forced reboot.
func (m *Manager) CleanupStale() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if state, err := m.readStateLocked(); err == nil {
		m.state = state
		return m.stopLocked()
	}
	if _, err := os.Stat(m.backupPath); err == nil {
		m.stopSharingProcess()
		m.removePF()
		_ = os.Remove(m.statePath)
		return m.restorePrefsLocked()
	}
	return nil
}

// Start configures macOS Internet Sharing with upstream (utunN) as the
// connection source. If macOS rejects the utun interface as an upstream, it
// falls back to sharing a decoy bridge0 and NATing clients to the tunnel.
func (m *Manager) Start(upstream string) error {
	if !strings.HasPrefix(upstream, "utun") {
		return fmt.Errorf("hotspot: upstream %q is not a utun interface", upstream)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state != nil {
		if m.state.Upstream == upstream && m.sharingProcessRunning() {
			return nil
		}
		if err := m.stopLocked(); err != nil {
			return err
		}
	}

	if m.sharingProcessRunning() {
		return errors.New("hotspot: macOS Internet Sharing is already active; turn it off first")
	}

	shareDevice := m.shareDevice
	if shareDevice == "" {
		shareDevice = m.detectWiFiDevice()
	}

	// If a backup from an interrupted run exists, restore it before saving a
	// new backup so we do not overwrite the user's original preferences.
	if _, err := os.Stat(m.backupPath); err == nil {
		if err := m.restorePrefsLocked(); err != nil {
			return err
		}
	}
	if err := m.backupPrefsLocked(); err != nil {
		return err
	}
	// Capture forwarding before any Internet Sharing command runs, since
	// InternetSharing itself may toggle it while starting.
	state := &persistedState{
		Status:               Status{Enabled: true, Upstream: upstream, ShareDevice: shareDevice},
		ForwardingWasEnabled: m.forwardingEnabled(),
		ForwardingChanged:    true,
	}
	statePath := m.statePath
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		_ = m.restorePrefsLocked()
		return fmt.Errorf("hotspot: create state directory: %w", err)
	}
	if err := m.writeStateLocked(state); err != nil {
		_ = m.restorePrefsLocked()
		return err
	}
	m.state = state

	// First try the tunnel directly as Internet Sharing's upstream.
	if network, err := m.attemptStartLocked(upstream, shareDevice); err == nil {
		state.Mode = "direct"
		state.Network = network
		if err := m.writeStateLocked(state); err != nil {
			_ = m.cleanupFailedStartLocked()
			return err
		}
		return nil
	}

	// Fallback: macOS owns the Wi-Fi AP and DHCP from a decoy bridge0; we add
	// pf NAT and IP forwarding so clients reach the tunnel.
	m.stopSharingProcess()
	bridgeExisted := m.interfaceExists("bridge0")
	state.Mode = "bridge"
	state.CreatedBridge = !bridgeExisted
	if err := m.writeStateLocked(state); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	if err := m.ensureBridgeLocked("bridge0"); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	if err := m.writePrefsLocked("bridge0", shareDevice); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	network, err := m.startSharingAndWaitLocked()
	if err != nil {
		_ = m.cleanupFailedStartLocked()
		return fmt.Errorf("hotspot: macOS Internet Sharing rejected both %s and bridge0: %w", upstream, err)
	}

	state.Network = network
	if err := m.writeStateLocked(state); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	if err := m.setupFallbackNATLocked(upstream, network); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	state.PFEnabled = true
	if err := m.writeStateLocked(state); err != nil {
		_ = m.cleanupFailedStartLocked()
		return err
	}
	return nil
}

// Stop stops Internet Sharing and restores the user's previous NAT plist.
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state == nil {
		if state, err := m.readStateLocked(); err == nil {
			m.state = state
		} else if _, err := os.Stat(m.backupPath); err != nil {
			return nil
		}
	}
	return m.stopLocked()
}

func (m *Manager) attemptStartLocked(upstream, shareDevice string) (string, error) {
	if err := m.writePrefsLocked(upstream, shareDevice); err != nil {
		return "", err
	}
	return m.startSharingAndWaitLocked()
}

func (m *Manager) startSharingAndWaitLocked() (string, error) {
	_, _ = m.runCmd(killallPath, "-HUP", "configd")
	_, _ = m.runCmd(launchctlPath, "enable", "system/"+natJobLabel)
	if _, err := m.runCmd(launchctlPath, "kickstart", "-k", "system/"+natJobLabel); err != nil {
		_, _ = m.runCmd(launchctlPath, "bootstrap", "system", natJobPlist)
		if _, err2 := m.runCmd(launchctlPath, "kickstart", "-k", "system/"+natJobLabel); err2 != nil {
			return "", fmt.Errorf("start Internet Sharing: %w", err2)
		}
	}
	deadline := time.Now().Add(m.timeout)
	for {
		if m.sharingProcessRunning() {
			if out, err := m.runCmd(ifconfigPath, "bridge100"); err == nil {
				if ip, network := parseIPv4Interface(out); ip != nil && network != nil {
					return network.String(), nil
				}
			}
		}
		if !time.Now().Before(deadline) {
			return "", errors.New("Internet Sharing did not bring up bridge100")
		}
		m.sleep(500 * time.Millisecond)
	}
}

func (m *Manager) stopLocked() error {
	state := m.state
	if state == nil {
		state = &persistedState{}
	}
	m.stopSharingProcess()

	if state.Mode == "bridge" {
		m.removePF()
		if state.PFEnabled {
			_, _ = m.runCmd(pfctlPath, "-X")
		}
		if state.CreatedBridge {
			_, _ = m.runCmd(ifconfigPath, "bridge0", "destroy")
		}
	}
	if state.ForwardingChanged && !state.ForwardingWasEnabled {
		_, _ = m.runCmd(sysctlPath, "-w", "net.inet.ip.forwarding=0")
	}

	_ = os.Remove(m.statePath)
	m.state = nil
	if err := m.restorePrefsLocked(); err != nil {
		return err
	}
	_, _ = m.runCmd(killallPath, "-HUP", "configd")
	return nil
}

func (m *Manager) cleanupFailedStartLocked() error {
	m.stopSharingProcess()
	if m.state != nil {
		if m.state.Mode == "bridge" {
			m.removePF()
			if m.state.PFEnabled {
				_, _ = m.runCmd(pfctlPath, "-X")
			}
			if m.state.CreatedBridge {
				_, _ = m.runCmd(ifconfigPath, "bridge0", "destroy")
			}
		}
		if m.state.ForwardingChanged && !m.state.ForwardingWasEnabled {
			_, _ = m.runCmd(sysctlPath, "-w", "net.inet.ip.forwarding=0")
		}
	}
	_ = os.Remove(m.statePath)
	m.state = nil
	if err := m.restorePrefsLocked(); err != nil {
		return err
	}
	_, _ = m.runCmd(killallPath, "-HUP", "configd")
	return nil
}

func (m *Manager) stopSharingProcess() {
	_, _ = m.runCmd(pkillPath, "-TERM", "-x", "InternetSharing")
	m.sleep(time.Second)
	if m.sharingProcessRunning() {
		_, _ = m.runCmd(pkillPath, "-KILL", "-x", "InternetSharing")
		m.sleep(200 * time.Millisecond)
	}
}

func (m *Manager) sharingProcessRunning() bool {
	out, err := m.runCmd(pgrepPath, "-x", "InternetSharing")
	return err == nil && strings.TrimSpace(out) != ""
}

func (m *Manager) backupPrefsLocked() error {
	orig, err := os.ReadFile(m.plistPath)
	if err != nil {
		return fmt.Errorf("hotspot: read NAT preferences: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(m.backupPath), 0o755); err != nil {
		return fmt.Errorf("hotspot: create backup directory: %w", err)
	}
	if err := os.WriteFile(m.backupPath, orig, 0o644); err != nil {
		return fmt.Errorf("hotspot: back up NAT preferences: %w", err)
	}
	return nil
}

func (m *Manager) restorePrefsLocked() error {
	orig, err := os.ReadFile(m.backupPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("hotspot: read NAT backup: %w", err)
	}
	if err := os.WriteFile(m.plistPath, orig, 0o644); err != nil {
		return fmt.Errorf("hotspot: restore NAT preferences: %w", err)
	}
	_ = os.Remove(m.backupPath)
	return nil
}

func (m *Manager) writePrefsLocked(upstream, shareDevice string) error {
	if err := m.plistSetLocked(":NAT:PrimaryInterface:Device", "string", upstream); err != nil {
		return err
	}
	if err := m.plistSetLocked(":NAT:PrimaryInterface:Enabled", "integer", "1"); err != nil {
		return err
	}
	_, _ = m.runCmd(plistBuddyPath, "-c", "Delete :NAT:SharingDevices", m.plistPath)
	if _, err := m.runCmd(plistBuddyPath, "-c", "Add :NAT:SharingDevices array", m.plistPath); err != nil {
		return fmt.Errorf("hotspot: create SharingDevices array: %w", err)
	}
	if _, err := m.runCmd(plistBuddyPath, "-c", "Add :NAT:SharingDevices:0 string "+shareDevice, m.plistPath); err != nil {
		return fmt.Errorf("hotspot: set SharingDevices: %w", err)
	}
	if err := m.plistSetLocked(":NAT:AirPort:Enabled", "integer", "1"); err != nil {
		return err
	}
	if err := m.plistSetLocked(":NAT:Enabled", "integer", "1"); err != nil {
		return err
	}
	return nil
}

func (m *Manager) plistSetLocked(key, kind, value string) error {
	if _, err := m.runCmd(plistBuddyPath, "-c", fmt.Sprintf("Set %s %s", key, value), m.plistPath); err == nil {
		return nil
	}
	if _, err := m.runCmd(plistBuddyPath, "-c", fmt.Sprintf("Add %s %s %s", key, kind, value), m.plistPath); err != nil {
		return fmt.Errorf("hotspot: set %s: %w", key, err)
	}
	return nil
}

func (m *Manager) interfaceExists(name string) bool {
	_, err := m.runCmd(ifconfigPath, name)
	return err == nil
}

func (m *Manager) ensureBridgeLocked(name string) error {
	if m.interfaceExists(name) {
		return nil
	}
	if _, err := m.runCmd(ifconfigPath, name, "create"); err != nil {
		return fmt.Errorf("hotspot: bridge interface %s unavailable: %w", name, err)
	}
	return nil
}

func (m *Manager) forwardingEnabled() bool {
	out, err := m.runCmd(sysctlPath, "-n", "net.inet.ip.forwarding")
	return err == nil && strings.TrimSpace(out) == "1"
}

func (m *Manager) setupFallbackNATLocked(upstream, network string) error {
	_, _ = m.runCmd(sysctlPath, "-w", "net.inet.ip.forwarding=1")
	rules := fmt.Sprintf(
		"nat on %s inet from %s to any -> (%s)\n"+
			"pass in on bridge100 inet from %s to any keep state\n"+
			"pass out on %s inet from any to any keep state\n",
		upstream, network, upstream, network, upstream,
	)
	if _, err := m.run(pfctlPath, rules, "-a", "com.apple/bettertether", "-f", "-"); err != nil {
		return fmt.Errorf("hotspot: load pf NAT rules: %w", err)
	}
	if _, err := m.runCmd(pfctlPath, "-E"); err != nil {
		return fmt.Errorf("hotspot: enable pf: %w", err)
	}
	return nil
}

func (m *Manager) removePF() {
	_, _ = m.runCmd(pfctlPath, "-a", "com.apple/bettertether", "-F", "all")
}

func (m *Manager) detectWiFiDevice() string {
	out, err := m.runCmd(networksetup, "-listallhardwareports")
	if err != nil {
		return "en0"
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if strings.Contains(line, "Hardware Port:") &&
			(strings.Contains(line, "Wi-Fi") || strings.Contains(line, "AirPort")) {
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), "Device:") {
					return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[j]), "Device:"))
				}
			}
		}
	}
	return "en0"
}

func (m *Manager) writeStateLocked(state *persistedState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("hotspot: create state directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".hotspot-state-*")
	if err != nil {
		return fmt.Errorf("hotspot: create temporary state file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hotspot: chmod temporary state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hotspot: write state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("hotspot: close state file: %w", err)
	}
	if err := os.Rename(tmpName, m.statePath); err != nil {
		return fmt.Errorf("hotspot: replace state file: %w", err)
	}
	return nil
}

func (m *Manager) readStateLocked() (*persistedState, error) {
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		return nil, err
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("hotspot: parse state: %w", err)
	}
	state.Enabled = true
	return &state, nil
}

func parseIPv4Interface(output string) (net.IP, *net.IPNet) {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		for i := 0; i < len(fields); i++ {
			if fields[i] != "inet" || i+1 >= len(fields) {
				continue
			}
			ip := net.ParseIP(fields[i+1]).To4()
			if ip == nil {
				continue
			}
			mask := net.CIDRMask(24, 32)
			for j := i + 2; j+1 < len(fields); j++ {
				if fields[j] == "netmask" {
					if parsed := parseNetmask(fields[j+1]); parsed != nil {
						mask = parsed
					}
					break
				}
			}
			return ip, &net.IPNet{IP: ip.Mask(mask), Mask: mask}
		}
	}
	return nil, nil
}

func parseNetmask(s string) net.IPMask {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		var v uint32
		if _, err := fmt.Sscanf(s[2:], "%x", &v); err == nil {
			return net.IPMask{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
		}
	}
	if ip := net.ParseIP(s).To4(); ip != nil {
		return net.IPMask(ip)
	}
	return nil
}
