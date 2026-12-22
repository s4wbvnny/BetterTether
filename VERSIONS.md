# BetterTether — Version 0.9.4

One entry per git push. Semantic versioning (MAJOR.MINOR.PATCH).
- PATCH: bug fix, refactor, docs
- MINOR: new feature, new package
- MAJOR: breaking API or change (v1+ only)

Pre-release: all versions are v0.x.x until `brew install bettertether` works end-to-end.
v1.0.0 = MVP complete and working on M1/M2/M3.

---

## v0.9.4 — 2026-12-22
- Milestone: Tablet compatibility, logging, and reliability pass
- What's new: RNDIS data packets now use the standard 44-byte header with `DataOffset = 36`, fixing Samsung Galaxy Tab tethering where the previous 48-byte padded header was rejected. RNDIS `INITIALIZE_CMPLT` parsing now reads the correct spec offsets for transfer size, packet count, and alignment factor. DHCP now retries using the configured timeout/retry policy and reads server ID, router, DNS servers, and lease time from DHCP options instead of hardcoding Google DNS.
- Logging: Removed emojis and noisy non-ASCII text from daemon logs, demoted periodic traffic stats to debug, rate-limited repeated USB errors, and made the daemon rotate `/var/log/bettertether.log` itself at 10 MB with 5 backups. Log rotation settings are configurable under `[logging]`, launchd no longer holds a second file descriptor to the rotated log, Clear Logs goes through the root daemon and removes backups, and the GUI follows the configured log path.
- Reliability and security: Serialized USB writes to prevent interleaved RNDIS frames, added USB detach recovery so replugging works without restarting the daemon, scoped route/DNS cleanup to state BetterTether actually installed with rollback on partial setup, and restricted the local API to local hosts and origins. The GUI now preserves an existing `/etc/bettertether/bettertether.toml` instead of overwriting it on start.
- Technical Narrative: This release is mostly about failure modes that were either invisible or hard to diagnose: header padding that only some Android RNDIS implementations rejected, DHCP options that were ignored, log rotation configuration that existed but was never installed, and teardown that assumed it owned all global network state. Each change is covered by unit tests or command-level tests where the macOS interaction can be simulated.

---

## v0.9.3 — 2026-11-15
- Milestone: Reliability, security and packaging pass
- What's new: The daemon is now statically linked against libusb, so installing from the DMG or cask no longer requires Homebrew on the target machine — previously the binary pointed at `/opt/homebrew/opt/libusb/lib/libusb-1.0.0.dylib` and launchd restarted a dying process forever for anyone without it. Configuration files are now overrides: any section you leave out keeps its default, instead of decoding to zero values (a file without `[route]` used to disable default routing silently, so tethering connected but carried no traffic). Fixed a crash when a device answers the MAC query with fewer than six bytes. The DMG window has its own centred background art instead of electron-builder's default, which placed the arrow left of the icons.
- Security: The update flow no longer builds `sh -c` strings out of download paths and release tags, so a tag containing a quote can no longer become a shell command running as root. The installer is a standalone, testable script, and the app now verifies it can obtain administrator rights *before* quitting — a failed `sudo` used to close the window and apply nothing, with no message.
- Technical Narrative: Most of this release is about failure modes that were invisible rather than broken. The libusb link was silently satisfied on the author's machine by Homebrew and unsatisfiable everywhere else; the config loader treated an omitted section as an explicit "off"; `tsc` had never run over the GUI, which hid a shadowed `index.d.ts` and left the entire renderer API surface untyped. The release pipeline now refuses to tag when `VERSIONS.md`, `gui/package.json` and the tag disagree, because electron-builder names the DMG from one and the workflow downloads it by the other. CI additionally builds and type-checks the Electron app, and runs a harness that proves the update installer really replaces the app bundle, the daemon binary and the plist.

---

## v0.9.2 — 2026-09-21
- Milestone: Biometric authentication support
- What's new: Replaced osascript privilege escalation with sudo across all components. Enables Touch ID / Face ID authentication for daemon start/stop, app updates, and installation via macOS PAM (pam_tid.so). Users with Touch ID configured can now authenticate with biometrics instead of typing their password.
- Technical Narrative: The previous osascript `with administrator privileges` mechanism uses macOS's Security framework authorization dialog, which does not support biometric authentication. By switching to sudo, authentication goes through PAM (Pluggable Authentication Modules), which invokes pam_tid.so — Apple's official Touch ID module. This matches how iTerm2 and other terminal apps support Touch ID for sudo. The Electron GUI uses sudo -A with a custom askpass helper to support Touch ID in GUI context.

---

## v0.9.0 — 2026-08-02
- Milestone: Electron GUI with settings panel, traffic monitor, and system tray
- What's new: Full-featured Electron desktop app with React + TypeScript frontend. HTTP API server (port 9400) for daemon communication. Settings panel with "Keep in system tray" toggle and uninstall button. Live traffic stats (up/down speed, total data, connection status). Live log viewer. Tray icon with "Show Window" and "Quit" context menu. Trash detection — moving .app to Trash auto-runs full uninstall.
- What's new: Fixed x64 (Intel Mac) builds — Go daemon is now compiled on a native x64 runner (`macos-13`) instead of cross-compiled. Makefile `GOARCH` is now overridable; release workflow uses separate jobs per architecture.
- Daemon: New `[api]` config section enables/disables the HTTP API server. Daemon tracks relay state for API stats reporting.
- What's fixed: Tray icon click no longer opens window (intentional — only "Show Window" from context menu). Simplified tray menu to two items.
- Next: Homebrew tap, v1.0.0 public release.

## v0.8.10 — 2026-07-25
- Fix `.pkg` installer silently failing to place `BetterTether.app` in `/Applications/`
- Rename `com.princePal.*` identifiers to `com.s4wbvnny.*` throughout
- Switch GUI component build from `pkgbuild --component` to `--root` to bypass macOS Installer `<relocate>` bug

## v0.8.9 — 2026-07-16
- Add Honor VID (0x339b) to known Android RNDIS device list
- Clean repository history — only s4wbvnny and FlossyFish12 as contributors

## v0.8.8 — 2026-07-07
- Milestone: Renamed project to BetterTether with full macOS .app + .pkg installer
- What works: Project-wide rename from DroidTether to BetterTether. Native macOS menu-bar .app with launchctl system-domain status detection. .pkg installer with daemon + GUI components. GitHub release workflow builds .pkg, binary tarball, and source zip. CREDITS.md acknowledges original DroidTether.
- Next: v0.9.0 Full integration test passes on real Samsung device.

---

## v0.8.7 — 2026-05-04
- Milestone: Reachability API Bypass & MTU Blackhole Fix
- What works: Documented and identified the macOS 15 `NetworkReachability` API bug which marks `utun` interfaces as offline causing browsers to hang. Instructed users to keep a dummy Wi-Fi connection active. Also added the `mtu 1380` fix for the MTU black hole problem common on 5G tethering.
- Next: Build these fixes directly into the daemon (`daemon.go`) or the launchd script.

---

## v0.8.6 — 2026-04-13
- Milestone: Total Transparency & Technical Depth (Final Stable)
- What works: Established "Supplemental DNS" model for macOS 15; restored 100% of technical verification commands and security posture sections to README. Documentation now includes a comprehensive guide for bypassing macOS 15 native resolver restrictions.
- Technical Narrative: This version solidifies the project's shift from "Experimental System Hijacking" to "Professional Network Bridging." By accepting the OS-level security boundaries of macOS 15 (Tahoe), we have delivered the most stable packet-relay loop to date while providing users with the exact technical commands needed to audit and verify their own connectivity.
- Next: Homebrew Tap readiness audit and official v1.0 planning.

---

## v0.8.5 — 2026-04-12
- Milestone: Multi-Vendor Stability (The "Recovery" Release)
- What works: Successfully unified support for **Samsung (One UI 8.0)** and **Xiaomi (HyperOS 2.0)**. 
- Technical Narrative: After the v0.8.4 regression (see below), we performed a "dirty" manual revert to the stable v0.8.3 baseline (`65aa959`) to isolate hardware behavior. We discovered that Samsung devices require a precise 250ms "Stabilization Sleep" after `SET_CONFIGURATION` and proactive claiming of the Data interface *before* the RNDIS handshake finishes. This version combines the Xiaomi multi-config scanning with these new Samsung-specific stability fixes.
- Next: DNS Interception and IPv6 "Fast Fail-over" (ICMPv6 Reject).

## v0.8.4 — 2026-04-12 (EXTRACTED/DEPRECATED)
- Milestone: Multi-Vendor Compatibility (First Attempt)
- Status: **REGRESSION DETECTED.**
- Issue: This version successfully added Xiaomi HyperOS support but broke Samsung devices on Apple Silicon. The aggressive configuration switching caused a race condition where Samsung devices reported "Alternate Setting 1 not found" for Interface 1, even though the setting was physically present in the descriptor. The build was abandoned in favor of the more robust v0.8.5.
- Milestone: Transparency & Verification (The "Trust" Release)
- What works: Added `.github/SECURITY.md` for private vulnerability reports. Enhanced `README.md` and `PRIVACY.md` with sections on **Why sudo is required**, **Audit Notes** (~2k lines of Go), and **Local-only connectivity**. Verified commit signing via SSH is now active.
- Next: Finalize Homebrew Formula logic for `brew install` support.

## v0.8.2 — 2026-03-28
- Milestone: One-Line Installer Stability (Production Ready)
- What works: `install.sh` now correctly handles macOS "Error 5" launchctl bootstrap failures, initializes log files with correct permissions, and ensures `root:wheel` binary ownership. Fixed `ethType` dispatch logic in `relay.go` using an idiomatic tagged switch.
- Next: Finalize Homebrew Formula logic for `brew install` support.

## v0.8.1 — 2026-03-28
- Milestone: Legal & Transparency (The "Professional" Release)
- What works: Added `LICENSE` (MIT), `PRIVACY.md`, and `CONTRIBUTING.md`. Verified full compatibility with **Android 16 (One UI 8.0)** on **macOS Tahoe 26.3.1(a)**. The project is now legally documented and ready for public contributions.
- Next: Finalize Homebrew Formula logic for `brew install` support.

## v0.8.0 — 2026-03-28
- Milestone: One-Line Binary Distribution (Apple Silicon)
- What works: Automated GitHub Release pipeline for `darwin/arm64`. `install.sh` and `uninstall.sh` scripts enable one-liner setup via `curl`. Standardized system paths used for the background daemon (`/usr/local/bin` and `/etc/bettertether`). The project is now effectively "Plug & Play" for any M-series Mac user without requiring a local Go compiler.

## v0.7.2 — 2026-03-28
- Milestone: Release Automation Permissions Fix
- What works: Explicit `contents: write` permissions and `pkg-config` dependency added to GitHub Actions to allow successful CGO compilation and automated asset uploading.

## v0.7.1 — 2026-03-28
- Milestone: "One-Touch" Installation Scripts
- What works: Created `install.sh` at repository root. Added `--config` flag to `bettertether` binary. Standardized CLI to support global system configurations.

## v0.6.0 — 2026-03-28
- Milestone: Full network connectivity — DHCP + ARP + Ping working
- What works: Complete 4-step DHCP handshake (Discover→Offer→Request→ACK) with Android's randomized subnet. Dynamic ARP responder answers phone's ARP queries for our assigned IP. Samsung MAC randomization workaround auto-detects the phone's real current MAC from live traffic. Gratuitous ARP pre-populates phone's ARP cache. Bidirectional ICMP ping confirmed at ~5.9ms avg latency with 0% packet loss.
- What's broken: No default route injection yet (internet doesn't flow through phone). IP is hardcoded to DHCP-assigned values.
- Next: Default route injection, DNS forwarding, internet connectivity through phone.

---

## v0.5.0 — 2026-03-28
- Milestone: Packet Relay Engine
- What works: Bidirectional shuttle service over USB Bulk Endpoints. Reads IP packets from macOS `utun`, synthesizes Ethernet headers, wraps in RNDIS encapsulation, and pushes to Android. Strips RNDIS headers from Android replies and writes to `utun`.
- Next: IP assignment and DHCP handling.

---

## v0.4.0 — 2026-03-28
- Milestone: utun interface creation
- What works: Native macOS virtual interface creation (`utun`). The daemon now spawns a real network interface on the Mac when the phone connects.
- Next: Packet relay engine (Bulk transfer).

---

## v0.3.0 — 2026-03-28
- Milestone: RNDIS handshake working (INIT/QUERY/SET)
- What works: Raw USB Control transfers for RNDIS encapsulated commands; `INIT` handshake; `QUERY MAC` address retrieval; `SET` packet filter to enable promiscuous data mode. **Confirmed on real device.**
- What's broken: No actual data transfer (bulk transfer) implemented yet.
- Next: `internal/tun/utun.go` creation and bulk packet relay.

---

## v0.2.0 — 2026-03-28
- Milestone: USB device detection + hotplug watcher
- What works: `libusb` device monitoring, RNDIS hardware identification, and background daemon. **Validated on real Samsung Galaxy hardware.**
- What's broken: Handshake logic (requires `internal/rndis`); connection drops immediately after detection (expected).
- Next: Build `internal/rndis` handshake sequences (INIT/QUERY/SET).

---

## v0.1.2 — 2026-03-28
- Milestone: Internal structure + Config loader
- What works: Package layout with READMEs, `config/config.go`, Go dependencies in `go.mod`.
- Next: `internal/usb/vidpid.go` and `internal/usb/watcher.go`.

---

## v0.1.1 — 2026-03-28
- Milestone: Repo restructure + Go scaffold
- What works: documented layout (`docs/`, `config/`, `launchd/`, `Formula/`, `scripts/`, `.github/workflows/`), minimal `bettertether` binary (`--version`), `make build` / `go test ./...`
- What's broken: daemon behavior (USB/RNDIS/utun/DHCP not implemented)
- Next: `internal/usb`, `internal/rndis`, config loader in `config/config.go`

---

## v0.1.0 — 2025-03-28
- Milestone: Repository scaffold
- What works: docs, file structure, Makefile skeleton
- What's broken: everything (no code yet)
- Next: Set up go.mod, implement internal/usb/device.go, internal/usb/vidpid.go
- Author: PrincePal

---

## Roadmap Milestones

| Version | Milestone |
|---------|-----------|
| v0.1.0 | Repo scaffold, docs |
| v0.2.0 | USB device detection + hotplug watcher |
| v0.3.0 | RNDIS handshake working (INIT/QUERY/SET) |
| v0.4.0 | utun interface created, packet relay active |
| v0.5.0 | DHCP working, IP assigned |
| v0.6.0 | Default route injected, internet flows |
| v0.7.0 | Daemon (launchd) auto-start working |
| v0.8.0 | Homebrew formula works locally |
| v0.9.0 | Full integration test passes on real Samsung device |
| v1.0.0 | Public release — `brew install bettertether` works |