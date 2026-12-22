package tun

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// utun configuration constants for macOS
const (
	AF_SYSTEM            = 32
	SYSPROTO_CONTROL     = 2
	AF_SYS_CONTROL       = 2
	UTUN_CONTROL_NAME    = "com.apple.net.utun_control"
	droidTetherServiceID = "BetterTether"
)

// utunInterface implements Interface for Darwin using AF_SYSTEM.
type utunInterface struct {
	f    *os.File
	name string

	mu          sync.Mutex
	address     string // local IP assigned via Configure
	routesAdded bool
	dnsSet      bool

	closeOnce sync.Once
	closeErr  error
}

func (i *utunInterface) Read(p []byte) (n int, err error) {
	return i.f.Read(p)
}

func (i *utunInterface) Write(p []byte) (n int, err error) {
	return i.f.Write(p)
}

// Close tears down the routes and network state added by the interface and
// releases the utun socket. It is safe to call more than once: the daemon
// closes the interface both from the shutdown goroutine and from a defer.
func (i *utunInterface) Close() error {
	i.closeOnce.Do(func() {
		i.closeErr = i.close()
	})
	return i.closeErr
}

func (i *utunInterface) close() error {
	i.mu.Lock()
	routesAdded := i.routesAdded
	dnsSet := i.dnsSet
	i.mu.Unlock()

	if routesAdded {
		_ = exec.Command("route", "delete", "-net", "0.0.0.0/1").Run()
		_ = exec.Command("route", "delete", "-net", "128.0.0.0/1").Run()
	}

	if dnsSet {
		cmd := exec.Command("scutil")
		stdin, _ := cmd.StdinPipe()
		go func() {
			defer stdin.Close()
			fmt.Fprintln(stdin, "open")
			// Reset global IPv4 so macOS recomputes from remaining services
			fmt.Fprintln(stdin, "d.init")
			fmt.Fprintln(stdin, "set State:/Network/Global/IPv4")
			// Reset global DNS
			fmt.Fprintln(stdin, "d.init")
			fmt.Fprintln(stdin, "set State:/Network/Global/DNS")
			// Remove per-service entries
			fmt.Fprintf(stdin, "remove State:/Network/Service/%s/DNS\n", droidTetherServiceID)
			fmt.Fprintf(stdin, "remove State:/Network/Service/%s/IPv4\n", droidTetherServiceID)
			fmt.Fprintf(stdin, "remove State:/Network/Service/%s/Interface\n", droidTetherServiceID)
			fmt.Fprintln(stdin, "quit")
		}()
		_ = cmd.Run()
	}

	return i.f.Close()
}
func (i *utunInterface) Name() string {
	return i.name
}

// Configure sets the IP addresses and MTU for the utun interface using the 'ifconfig' command.
func (i *utunInterface) Configure(localIP, remoteIP, mtu string) error {
	// Formula: ifconfig <name> <local> <remote> mtu <val> up
	cmd := exec.Command("ifconfig", i.name, localIP, remoteIP, "mtu", mtu, "up")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ifconfig failed: %w (output: %s)", err, string(out))
	}
	i.mu.Lock()
	i.address = localIP
	i.mu.Unlock()
	return nil
}

// SetDefaultRoute adds "more specific" default routes (0.0.0.0/1 and 128.0.0.0/1)
// to override the existing default route without deleting it.
func (i *utunInterface) SetDefaultRoute(gateway string) error {
	// 0.0.0.0/1
	cmd1 := exec.Command("route", "add", "-net", "0.0.0.0/1", "-interface", i.name)
	if out, err := cmd1.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to add 0/1 route: %w (output: %s)", err, string(out))
	}
	i.mu.Lock()
	i.routesAdded = true
	i.mu.Unlock()

	// 128.0.0.0/1
	cmd2 := exec.Command("route", "add", "-net", "128.0.0.0/1", "-interface", i.name)
	if out, err := cmd2.CombinedOutput(); err != nil {
		_ = exec.Command("route", "delete", "-net", "0.0.0.0/1").Run()
		i.mu.Lock()
		i.routesAdded = false
		i.mu.Unlock()
		return fmt.Errorf("failed to add 128/1 route: %w (output: %s)", err, string(out))
	}

	return nil
}

// SetDNS sets the system DNS and default gateway using 'scutil' on macOS. It
// also registers a proper network service with PrimaryService and
// PrimaryInterface so that macOS SCNetworkReachability reports the system as
// online, fixing Safari, App Store, and system updates.
func (i *utunInterface) SetDNS(gateway string, dnsServers []string) error {
	if len(dnsServers) == 0 {
		return nil
	}

	i.mu.Lock()
	address := i.address
	i.mu.Unlock()

	cmd := exec.Command("scutil")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}

	// Mark cleanup as needed before scutil runs: a failure partway through can
	// still leave some State:/Network keys applied.
	i.mu.Lock()
	i.dnsSet = true
	i.mu.Unlock()

	go func() {
		defer stdin.Close()
		fmt.Fprintln(stdin, "open")

		// ── Service-specific DNS ────────────────────────────────────────
		fmt.Fprintln(stdin, "d.init")
		fmt.Fprint(stdin, "d.add ServerAddresses *")
		for _, s := range dnsServers {
			fmt.Fprintf(stdin, " %s", s)
		}
		fmt.Fprintln(stdin)
		fmt.Fprintln(stdin, "d.add SupplementalMatchDomains * \"\"")
		fmt.Fprintln(stdin, "d.add SupplementalMatchOrders * 10")
		fmt.Fprintf(stdin, "set State:/Network/Service/%s/DNS\n", droidTetherServiceID)

		// ── Service-specific IPv4 ────────────────────────────────────────
		fmt.Fprintln(stdin, "d.init")
		if address != "" {
			fmt.Fprintf(stdin, "d.add Addresses * %s\n", address)
		}
		fmt.Fprintf(stdin, "d.add InterfaceName %s\n", i.name)
		fmt.Fprintf(stdin, "d.add Router %s\n", gateway)
		fmt.Fprintf(stdin, "set State:/Network/Service/%s/IPv4\n", droidTetherServiceID)

		// ── Service-specific Interface metadata ─────────────────────────
		fmt.Fprintln(stdin, "d.init")
		fmt.Fprintf(stdin, "d.add DeviceName %s\n", i.name)
		fmt.Fprintln(stdin, "d.add Type Other")
		fmt.Fprintf(stdin, "set State:/Network/Service/%s/Interface\n", droidTetherServiceID)

		// ── Global IPv4 – mark this service as primary ──────────────────
		// This is what SCNetworkReachability reads to determine if the
		// system is online. Without PrimaryService, Safari/App Store fail.
		fmt.Fprintln(stdin, "d.init")
		fmt.Fprintf(stdin, "d.add PrimaryInterface %s\n", i.name)
		fmt.Fprintf(stdin, "d.add PrimaryService %s\n", droidTetherServiceID)
		fmt.Fprintf(stdin, "d.add Router %s\n", gateway)
		fmt.Fprintln(stdin, "set State:/Network/Global/IPv4")

		// ── Global DNS ──────────────────────────────────────────────────
		fmt.Fprintln(stdin, "d.init")
		fmt.Fprint(stdin, "d.add ServerAddresses *")
		for _, s := range dnsServers {
			fmt.Fprintf(stdin, " %s", s)
		}
		fmt.Fprintln(stdin)
		fmt.Fprintln(stdin, "d.add SupplementalMatchDomains * \"\"")
		fmt.Fprintln(stdin, "d.add SupplementalMatchOrders * 10")
		fmt.Fprintln(stdin, "set State:/Network/Global/DNS")

		fmt.Fprintln(stdin, "quit")
	}()

	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("scutil network setup failed: %w (output: %s)", err, string(out))
	}

	return nil
}

// OpenUTUN creates a new utun interface on macOS.
// If index is 0, the system chooses the first available (utun0, utun1, etc.).
func OpenUTUN(index int) (Interface, error) {
	fd, err := unix.Socket(AF_SYSTEM, unix.SOCK_DGRAM, SYSPROTO_CONTROL)
	if err != nil {
		return nil, fmt.Errorf("utun: failed to open system socket: %w", err)
	}

	// 1. Find the control ID for "com.apple.net.utun_control"
	info := struct {
		ctl_id   uint32
		ctl_name [96]byte
	}{}
	copy(info.ctl_name[:], UTUN_CONTROL_NAME)

	// CTLIOCGINFO
	err = ioctl(fd, 0xc0644e03, unsafe.Pointer(&info))
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("utun: failed to get utun control info: %w", err)
	}

	// 2. Connect to the utun control
	sc := struct {
		sc_len      uint8
		sc_family   uint8
		ss_sysaddr  uint16
		sc_id       uint32
		sc_unit     uint32
		sc_reserved [5]uint32
	}{
		sc_len:     32,
		sc_family:  AF_SYSTEM,
		ss_sysaddr: AF_SYS_CONTROL,
		sc_id:      info.ctl_id,
		sc_unit:    uint32(index), // 0 = automatic
	}

	err = connect(fd, unsafe.Pointer(&sc), 32)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("utun: failed to connect to utun control: %w", err)
	}

	// 3. Get the interface name (e.g., utun3)
	nameBuf := make([]byte, 64)
	nameLen := uint32(len(nameBuf))
	// UTUN_OPT_IFNAME (Option 2)
	err = getsockopt(fd, SYSPROTO_CONTROL, 2, unsafe.Pointer(&nameBuf[0]), &nameLen)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("utun: failed to get interface name: %w", err)
	}

	ifname := string(nameBuf[:nameLen-1]) // trim null byte
	return &utunInterface{
		f:    os.NewFile(uintptr(fd), ifname),
		name: ifname,
	}, nil
}

// Wrapper for unix.Ioctl
func ioctl(fd int, request uintptr, argp unsafe.Pointer) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(argp))
	if errno != 0 {
		return errno
	}
	return nil
}

// Wrapper for unix.Connect
func connect(fd int, addr unsafe.Pointer, len uint32) error {
	_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(addr), uintptr(len))
	if errno != 0 {
		return errno
	}
	return nil
}

// Wrapper for unix.Getsockopt
func getsockopt(fd int, level, name int, val unsafe.Pointer, len *uint32) error {
	_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), uintptr(level), uintptr(name), uintptr(val), uintptr(unsafe.Pointer(len)), 0)
	if errno != 0 {
		return errno
	}
	return nil
}
