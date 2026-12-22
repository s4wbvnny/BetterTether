package hotspot

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordedCall struct {
	name  string
	stdin string
	args  []string
}

type fakeRunner struct {
	calls   []recordedCall
	handler func(name, stdin string, args []string) (string, error)
}

func (f *fakeRunner) run(name, stdin string, args ...string) (string, error) {
	f.calls = append(f.calls, recordedCall{name: name, stdin: stdin, args: append([]string(nil), args...)})
	return f.handler(name, stdin, args)
}

func newTestManager(t *testing.T, handler func(string, string, []string) (string, error)) (*Manager, *fakeRunner, string) {
	t.Helper()
	dir := t.TempDir()
	plist := filepath.Join(dir, "com.apple.nat.plist")
	if err := os.WriteFile(plist, []byte("original-plist"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{handler: handler}
	m := New(Options{
		PlistPath:   plist,
		BackupPath:  filepath.Join(dir, "backup", "nat.bak"),
		StatePath:   filepath.Join(dir, "state", "hotspot.state"),
		ShareDevice: "en0",
		Timeout:     50 * time.Millisecond,
		Run:         runner.run,
		Sleep:       func(time.Duration) {},
	})
	return m, runner, plist
}

func directSuccessHandler(sharing *bool) func(string, string, []string) (string, error) {
	return func(name, stdin string, args []string) (string, error) {
		switch name {
		case pkillPath:
			*sharing = false
			return "", nil
		case pgrepPath:
			if *sharing {
				return "123\n", nil
			}
			return "", errors.New("exit status 1")
		case launchctlPath:
			if len(args) >= 2 && args[0] == "kickstart" {
				*sharing = true
			}
			return "", nil
		case ifconfigPath:
			if len(args) >= 1 && args[0] == "bridge100" {
				if *sharing {
					return "bridge100: flags=8a63<UP>\n\tinet 192.168.2.1 netmask 0xffffff00 broadcast 192.168.2.255\n", nil
				}
				return "", errors.New("no bridge")
			}
			return "", nil
		case networksetup:
			return "Hardware Port: Wi-Fi\nDevice: en0\n", nil
		default:
			return "", nil
		}
	}
}

func TestStartDirectAndStopRestoresPrefs(t *testing.T) {
	sharing := false
	m, runner, plist := newTestManager(t, directSuccessHandler(&sharing))

	if err := m.Start("utun6"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := m.Status()
	if !st.Enabled || st.Mode != "direct" || st.Upstream != "utun6" || st.Network != "192.168.2.0/24" {
		t.Fatalf("Status = %+v", st)
	}
	backup, err := os.ReadFile(filepath.Join(filepath.Dir(plist), "backup", "nat.bak"))
	if err != nil {
		t.Fatalf("backup not written: %v", err)
	}
	if string(backup) != "original-plist" {
		t.Errorf("backup = %q, want original-plist", backup)
	}
	if len(runner.calls) == 0 {
		t.Fatal("expected commands to be run")
	}

	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	restored, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != "original-plist" {
		t.Errorf("restored plist = %q, want original-plist", restored)
	}
	if m.Status().Enabled {
		t.Error("Status.Enabled = true after Stop")
	}
}

func TestStartFallsBackToBridgeNAT(t *testing.T) {
	sharing := false
	upstream := ""
	m, runner, _ := newTestManager(t, func(name, stdin string, args []string) (string, error) {
		switch name {
		case pkillPath:
			sharing = false
		case pgrepPath:
			if sharing {
				return "123\n", nil
			}
			return "", errors.New("exit status 1")
		case plistBuddyPath:
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-c" && strings.HasPrefix(args[i+1], "Set :NAT:PrimaryInterface:Device ") {
					upstream = strings.TrimPrefix(args[i+1], "Set :NAT:PrimaryInterface:Device ")
				}
			}
		case launchctlPath:
			if len(args) >= 2 && args[0] == "kickstart" {
				sharing = true
			}
		case ifconfigPath:
			if len(args) >= 1 && args[0] == "bridge100" {
				if sharing && upstream == "bridge0" {
					return "bridge100: flags=8a63<UP>\n\tinet 192.168.2.1 netmask 0xffffff00 broadcast 192.168.2.255\n", nil
				}
				return "", errors.New("not up")
			}
			if len(args) >= 1 && args[0] == "bridge0" {
				return "bridge0: flags=8a63<UP>", nil
			}
		case sysctlPath:
			if len(args) >= 2 && args[0] == "-n" && args[1] == "net.inet.ip.forwarding" {
				return "0\n", nil
			}
		case pfctlPath:
			return "", nil
		}
		return "", nil
	})

	if err := m.Start("utun6"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := m.Status()
	if !st.Enabled || st.Mode != "bridge" || st.Network != "192.168.2.0/24" {
		t.Fatalf("Status = %+v", st)
	}

	var sawPF, sawForwarding bool
	for _, c := range runner.calls {
		if c.name == pfctlPath && c.stdin != "" {
			sawPF = strings.Contains(c.stdin, "nat on utun6") &&
				strings.Contains(c.stdin, "from 192.168.2.0/24 to any") &&
				strings.Contains(c.stdin, "pass in on bridge100")
		}
		if c.name == sysctlPath && len(c.args) >= 2 && c.args[1] == "net.inet.ip.forwarding=1" {
			sawForwarding = true
		}
	}
	if !sawPF {
		t.Fatal("pf rules were not loaded with utun6 NAT and bridge100 pass rules")
	}
	if !sawForwarding {
		t.Fatal("IP forwarding was not enabled for bridge fallback")
	}
	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestStartFailureRestoresPrefs(t *testing.T) {
	m, _, plist := newTestManager(t, func(name, stdin string, args []string) (string, error) {
		if name == ifconfigPath && len(args) >= 1 && args[0] == "bridge100" {
			return "", errors.New("not up")
		}
		if name == pgrepPath {
			return "", errors.New("exit status 1")
		}
		return "", nil
	})
	if err := m.Start("utun6"); err == nil {
		t.Fatal("expected Start to fail when Internet Sharing never comes up")
	}
	restored, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != "original-plist" {
		t.Errorf("plist = %q, want original-plist", restored)
	}
	if m.Status().Enabled {
		t.Error("Status.Enabled = true after failed Start")
	}
}

func TestStartFailureLeavesPreExistingForwardingAlone(t *testing.T) {
	m, runner, _ := newTestManager(t, func(name, stdin string, args []string) (string, error) {
		if name == pgrepPath {
			return "", errors.New("exit status 1")
		}
		if name == ifconfigPath && len(args) >= 1 && args[0] == "bridge100" {
			return "", errors.New("not up")
		}
		if name == sysctlPath && len(args) >= 2 && args[0] == "-n" && args[1] == "net.inet.ip.forwarding" {
			return "1\n", nil
		}
		return "", nil
	})
	if err := m.Start("utun6"); err == nil {
		t.Fatal("expected Start to fail")
	}
	for _, c := range runner.calls {
		if c.name == sysctlPath && len(c.args) >= 2 && c.args[1] == "net.inet.ip.forwarding=0" {
			t.Fatal("failed start disabled an existing IP forwarding setting")
		}
	}
}

func TestParseIPv4Interface(t *testing.T) {
	ip, network := parseIPv4Interface("bridge100: flags=8a63<UP>\n\tinet 192.168.2.1 netmask 0xffffff00 broadcast 192.168.2.255\n")
	if ip == nil || !ip.Equal([]byte{192, 168, 2, 1}) {
		t.Errorf("ip = %v, want 192.168.2.1", ip)
	}
	if network == nil || network.String() != "192.168.2.0/24" {
		t.Errorf("network = %v, want 192.168.2.0/24", network)
	}
}
