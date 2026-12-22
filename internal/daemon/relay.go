package daemon

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/google/gousb"
	"github.com/rs/zerolog/log"
	"github.com/s4wbvnny/BetterTether/internal/rndis"
	"github.com/s4wbvnny/BetterTether/internal/tun"
	"github.com/s4wbvnny/BetterTether/internal/usb"
)

// Relay handles the packet shuttle between USB Bulk and Tunnel interface.
type Relay struct {
	dev    *usb.Device
	tun    tun.Interface
	ctx    context.Context
	cancel context.CancelFunc

	usbIn      *gousb.InEndpoint
	usbOut     *gousb.OutEndpoint
	usbWriteMu sync.Mutex

	phoneMAC []byte
	OnDHCP   func(gateway, client string, dns []string)

	// DHCP negotiation settings and completion signal.
	dhcpTimeout    time.Duration
	dhcpRetries    int
	dhcpRetryDelay time.Duration
	dhcpReady      chan struct{}
	dhcpReadyOnce  sync.Once

	// Dynamic state set after DHCP
	mu       sync.Mutex
	clientIP net.IP

	// Traffic stats
	sentBytes   uint64
	recvBytes   uint64
	connectedAt time.Time
}

// NewRelay creates a new bidirectional relay.
func NewRelay(ctx context.Context, dev *usb.Device, tun tun.Interface, phoneMAC []byte) (*Relay, error) {
	in, out, err := dev.OpenBulkEndpoints()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	return &Relay{
		dev:            dev,
		tun:            tun,
		ctx:            ctx,
		cancel:         cancel,
		usbIn:          in,
		usbOut:         out,
		phoneMAC:       phoneMAC,
		connectedAt:    time.Now(),
		dhcpTimeout:    5 * time.Second,
		dhcpRetries:    3,
		dhcpRetryDelay: time.Second,
		dhcpReady:      make(chan struct{}),
	}, nil
}

// SetDHCPConfig overrides the DHCP discovery timeout and retry policy.
func (r *Relay) SetDHCPConfig(timeout time.Duration, retries int, retryDelay time.Duration) {
	if timeout > 0 {
		r.dhcpTimeout = timeout
	}
	if retries > 0 {
		r.dhcpRetries = retries
	}
	if retryDelay > 0 {
		r.dhcpRetryDelay = retryDelay
	}
}

// writeUSBPacket serializes writes to the bulk OUT endpoint. Multiple relay
// goroutines send packets (traffic, DHCP, keepalive, ARP), and interleaving
// their USB transfers would corrupt the RNDIS frames.
func (r *Relay) writeUSBPacket(pkt []byte) error {
	r.usbWriteMu.Lock()
	defer r.usbWriteMu.Unlock()
	_, err := r.usbOut.Write(pkt)
	return err
}

// Start spawns the relay goroutines and blocks until context is cancelled or an error occurs.
func (r *Relay) Start() error {
	errChan := make(chan error, 3)

	// Break blocking reads when context is cancelled (Shutdown)
	go func() {
		<-r.ctx.Done()
		// Force close device interfaces to break syscall.Read/usbIn.Read
		if r.dev != nil {
			_ = r.dev.Close()
		}
	}()

	// Mac -> Phone (Tunnel -> USB)
	go func() {
		// Large enough for any MTU the config can ask for; the 2048-byte
		// buffer silently truncated frames once MTU was raised.
		buf := make([]byte, 65536)
		for {
			select {
			case <-r.ctx.Done():
				return
			default:
				n, err := r.tun.Read(buf)
				if err != nil {
					if err != io.EOF {
						errChan <- fmt.Errorf("relay: tun read error: %w", err)
					}
					return
				}

				// macOS utun header is 4 bytes [0 0 0 2] for IPv4.
				if n < 24 {
					continue
				}
				rawIP := buf[4:n]

				// Drop non-IPv4 packets (e.g. IPv6 from macOS background traffic)
				if rawIP[0]>>4 != 4 {
					if rawIP[0]>>4 == 6 {
						log.Trace().Str("component", "relay").Msg("Dropping IPv6 packet (unsupported)")
					}
					continue
				}

				// Construct Ethernet frame: [DstMAC(6)] [SrcMAC(6)] [EtherType(2)] [Payload]
				r.mu.Lock()
				eth := make([]byte, 14+len(rawIP))
				copy(eth[0:6], r.phoneMAC)
				r.mu.Unlock()
				copy(eth[6:12], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
				binary.BigEndian.PutUint16(eth[12:14], 0x0800)
				copy(eth[14:], rawIP)

				if log.Trace().Enabled() {
					r.inspectPacket(rawIP, "TO_PHONE")
				}

				// Wrap in RNDIS and send
				pkt := rndis.EncapsulatePacket(eth)
				if err := r.writeUSBPacket(pkt); err != nil {
					errChan <- fmt.Errorf("relay: usb write error: %w", err)
					return
				}

				r.mu.Lock()
				r.sentBytes += uint64(len(pkt))
				r.mu.Unlock()
			}
		}
	}()

	// Phone -> Mac (USB -> Tunnel)
	go func() {
		// The read buffer must be able to hold a full MTU plus the utun header.
		// It was sized at 16 KiB, which is fine today but silently truncates
		// if the negotiated MTU ever grows.
		buf := make([]byte, 65536)
		var usbErrors, noDeviceErrors int
		for {
			select {
			case <-r.ctx.Done():
				return
			default:
				n, err := r.usbIn.Read(buf)
				if err != nil {
					usbErrors++
					if errors.Is(err, gousb.ErrorNoDevice) {
						noDeviceErrors++
						if noDeviceErrors >= 20 {
							errChan <- fmt.Errorf("relay: USB device disconnected: %w", err)
							return
						}
					} else {
						noDeviceErrors = 0
					}
					if usbErrors <= 3 || usbErrors%1200 == 0 {
						log.Warn().Str("component", "relay").Err(err).Int("count", usbErrors).Msg("USB IN read error")
					}
					time.Sleep(50 * time.Millisecond)
					continue
				}
				usbErrors = 0
				noDeviceErrors = 0

				if n == 0 {
					continue
				}

				offset := 0
				for offset < n {
					msg := buf[offset:n]
					if len(msg) < 8 {
						break
					}
					msgType := binary.LittleEndian.Uint32(msg[0:4])
					msgLen := int(binary.LittleEndian.Uint32(msg[4:8]))

					if msgLen == 0 || msgLen > len(msg) {
						break
					}

					if msgType == rndis.MsgPacket && msgLen > 44 {
						ethPkt, err := rndis.DecapsulatePacket(msg[:msgLen])
						if err == nil && len(ethPkt) > 14 {
							// Auto-detect phone's real MAC from received traffic.
							// Samsung devices randomize the active MAC on the tethering
							// interface, so the RNDIS-queried address may not match.
							r.autoDetectMAC(ethPkt[6:12])

							ethType := binary.BigEndian.Uint16(ethPkt[12:14])
							switch ethType {
							case 0x0800: // IPv4
								rawIP := ethPkt[14:]
								r.tryExtractDHCP(rawIP)

								// Forward to utun with AF_INET header
								outBuf := make([]byte, 4+len(rawIP))
								binary.BigEndian.PutUint32(outBuf[0:4], 2)
								copy(outBuf[4:], rawIP)
								if _, err := r.tun.Write(outBuf); err != nil {
									log.Error().Str("component", "relay").Err(err).Msg("Failed to write to utun interface")
								}
								r.mu.Lock()
								r.recvBytes += uint64(len(msg))
								r.mu.Unlock()
							case 0x0806: // ARP
								r.handleARP(ethPkt)
							}
						}
					}

					offset += msgLen
				}
			}
		}
	}()

	// DHCP + KeepAlive goroutine
	go func() {
		// Build a dummy ARP for keepalive (prevents Android from dropping idle connections)
		dummyARP := r.buildARPRequest(net.IP{0, 0, 0, 0})
		dummyPkt := rndis.EncapsulatePacket(dummyARP)

		// Wait for RNDIS to settle, then initiate DHCP with retries.
		time.Sleep(500 * time.Millisecond)
		acked := false
		for attempt := 1; attempt <= r.dhcpRetries && !acked; attempt++ {
			select {
			case <-r.ctx.Done():
				return
			case <-r.dhcpReady:
				acked = true
				continue
			default:
			}

			log.Info().Str("component", "relay").Int("attempt", attempt).Msg("Sending DHCP Discover...")
			_ = r.writeUSBPacket(rndis.EncapsulatePacket(r.buildDHCPDiscover()))

			timer := time.NewTimer(r.dhcpTimeout)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return
			case <-r.dhcpReady:
				timer.Stop()
				acked = true
			case <-timer.C:
			}

			if !acked && attempt < r.dhcpRetries {
				retryTimer := time.NewTimer(r.dhcpRetryDelay)
				select {
				case <-r.ctx.Done():
					retryTimer.Stop()
					return
				case <-retryTimer.C:
				}
			}
		}
		if !acked {
			log.Warn().Str("component", "relay").Int("attempts", r.dhcpRetries).Msg("DHCP did not complete after retries")
		}

		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				_ = r.writeUSBPacket(dummyPkt)

				// Log traffic stats at debug level; the API reports live stats to the GUI.
				r.mu.Lock()
				s, rv := r.sentBytes, r.recvBytes
				r.mu.Unlock()
				if s > 0 || rv > 0 {
					log.Debug().Str("component", "relay").
						Str("sent", fmt.Sprintf("%.2f KB", float64(s)/1024)).
						Str("received", fmt.Sprintf("%.2f KB", float64(rv)/1024)).
						Msg("Traffic Monitor")
				}
			}
		}
	}()

	log.Info().Str("component", "relay").Msg("Bidirectional packet relay started")

	select {
	case err := <-errChan:
		r.cancel()
		return err
	case <-r.ctx.Done():
		return nil
	}
}

// autoDetectMAC updates phoneMAC if the received source MAC differs (Samsung MAC randomization workaround).
func (r *Relay) autoDetectMAC(srcMAC []byte) {
	// Both addresses are fixed 6-byte fields. A device that reported a
	// truncated MAC must not turn a frame-by-frame logging path into a panic.
	if len(srcMAC) < 6 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.phoneMAC) < 6 {
		return
	}

	for i := 0; i < 6; i++ {
		if r.phoneMAC[i] != srcMAC[i] {
			log.Warn().Str("component", "relay").
				Str("old_mac", hex.EncodeToString(r.phoneMAC)).
				Str("real_mac", hex.EncodeToString(srcMAC)).
				Msg("Phone MAC mismatch detected, updating to real MAC")
			copy(r.phoneMAC, srcMAC)
			return
		}
	}
}

type dhcpOptions struct {
	msgType      byte
	serverID     net.IP
	routers      []net.IP
	dns          []net.IP
	leaseSeconds uint32
}

func parseDHCPOptions(rawIP []byte, optStart int) dhcpOptions {
	var opts dhcpOptions
	for pos := optStart; pos+1 < len(rawIP); {
		tag := rawIP[pos]
		if tag == 255 { // end
			break
		}
		if tag == 0 { // pad
			pos++
			continue
		}
		length := int(rawIP[pos+1])
		start := pos + 2
		end := start + length
		if end > len(rawIP) {
			break
		}
		value := rawIP[start:end]
		switch tag {
		case 53: // message type
			if length >= 1 {
				opts.msgType = value[0]
			}
		case 54: // server identifier
			if length >= 4 {
				opts.serverID = append(net.IP(nil), value[:4]...)
			}
		case 3: // router
			opts.routers = parseIPList(value)
		case 6: // DNS servers
			opts.dns = parseIPList(value)
		case 51: // lease time
			if length >= 4 {
				opts.leaseSeconds = binary.BigEndian.Uint32(value[:4])
			}
		}
		pos = end
	}
	return opts
}

func parseIPList(value []byte) []net.IP {
	var ips []net.IP
	for len(value) >= net.IPv4len {
		ips = append(ips, append(net.IP(nil), value[:net.IPv4len]...))
		value = value[net.IPv4len:]
	}
	return ips
}

func ipStrings(ips []net.IP) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

// tryExtractDHCP checks if a raw IP packet is a DHCP message and handles Offer/ACK.
func (r *Relay) tryExtractDHCP(rawIP []byte) {
	// Minimum: IP(20) + UDP(8) + BOOTP(236) + MagicCookie(4) + Option(3)
	if len(rawIP) < 271 {
		return
	}
	if rawIP[9] != 17 { // UDP
		return
	}
	srcPort := binary.BigEndian.Uint16(rawIP[20:22])
	dstPort := binary.BigEndian.Uint16(rawIP[22:24])
	if srcPort != 67 || dstPort != 68 {
		return
	}

	bootpStart := 28 // IP(20) + UDP(8)

	// Verify DHCP magic cookie at BOOTP offset 236
	cookieOff := bootpStart + 236
	if len(rawIP) < cookieOff+4 {
		return
	}
	if rawIP[cookieOff] != 0x63 || rawIP[cookieOff+1] != 0x82 ||
		rawIP[cookieOff+2] != 0x53 || rawIP[cookieOff+3] != 0x63 {
		return
	}

	yiaddr := append(net.IP(nil), rawIP[bootpStart+16:bootpStart+20]...)

	opts := parseDHCPOptions(rawIP, cookieOff+4)

	serverIP := opts.serverID
	if serverIP == nil {
		serverIP = append(net.IP(nil), rawIP[12:16]...)
	}
	gateway := serverIP
	if len(opts.routers) > 0 {
		gateway = opts.routers[0]
	}

	switch opts.msgType {
	case 2: // DHCPOFFER
		log.Info().Str("component", "relay").
			Str("your_ip", yiaddr.String()).
			Str("server_ip", serverIP.String()).
			Msg("DHCPOFFER received, sending DHCP Request")
		reqPkt := r.buildDHCPRequest(yiaddr, serverIP)
		_ = r.writeUSBPacket(rndis.EncapsulatePacket(reqPkt))

	case 5: // DHCPACK
		log.Info().Str("component", "relay").
			Str("your_ip", yiaddr.String()).
			Str("gateway", gateway.String()).
			Str("server_ip", serverIP.String()).
			Uint32("lease_seconds", opts.leaseSeconds).
			Msg("DHCPACK received, lease confirmed")

		r.mu.Lock()
		r.clientIP = append(net.IP(nil), yiaddr...)
		r.mu.Unlock()

		if r.OnDHCP != nil {
			r.OnDHCP(gateway.String(), yiaddr.String(), ipStrings(opts.dns))
			r.OnDHCP = nil
		}
		if r.dhcpReady != nil {
			r.dhcpReadyOnce.Do(func() { close(r.dhcpReady) })
		}

		r.sendGratuitousARP(yiaddr)

	case 6: // DHCPNAK
		log.Warn().Str("component", "relay").Msg("DHCPNAK received, server rejected our request")
	}
}

// handleARP responds to ARP requests for our dynamically-assigned IP.
func (r *Relay) handleARP(ethPkt []byte) {
	if len(ethPkt) < 42 {
		return
	}
	op := binary.BigEndian.Uint16(ethPkt[20:22])
	if op != 1 {
		return
	}

	targetIP := net.IP(ethPkt[38:42])
	senderIP := net.IP(ethPkt[28:32])

	r.mu.Lock()
	myIP := r.clientIP
	r.mu.Unlock()

	if myIP == nil || !myIP.Equal(targetIP) {
		return
	}

	log.Debug().Str("component", "relay").
		Str("who_has", targetIP.String()).
		Str("tell", senderIP.String()).
		Msg("ARP request from phone, sending reply")

	reply := make([]byte, 42)
	copy(reply[0:6], ethPkt[6:12])
	copy(reply[6:12], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	binary.BigEndian.PutUint16(reply[12:14], 0x0806)

	binary.BigEndian.PutUint16(reply[14:16], 1)
	binary.BigEndian.PutUint16(reply[16:18], 0x0800)
	reply[18] = 6
	reply[19] = 4
	binary.BigEndian.PutUint16(reply[20:22], 2)

	copy(reply[22:28], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	copy(reply[28:32], myIP.To4())
	copy(reply[32:38], ethPkt[22:28])
	copy(reply[38:42], ethPkt[28:32])

	pkt := rndis.EncapsulatePacket(reply)
	_ = r.writeUSBPacket(pkt)
}

// sendGratuitousARP announces our MAC/IP binding to the phone.
func (r *Relay) sendGratuitousARP(ip net.IP) {
	garp := make([]byte, 42)
	copy(garp[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(garp[6:12], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	binary.BigEndian.PutUint16(garp[12:14], 0x0806)

	binary.BigEndian.PutUint16(garp[14:16], 1)
	binary.BigEndian.PutUint16(garp[16:18], 0x0800)
	garp[18] = 6
	garp[19] = 4
	binary.BigEndian.PutUint16(garp[20:22], 2)

	copy(garp[22:28], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	copy(garp[28:32], ip.To4())
	copy(garp[32:38], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(garp[38:42], ip.To4())

	log.Debug().Str("component", "relay").Str("ip", ip.String()).Msg("Sending gratuitous ARP")
	pkt := rndis.EncapsulatePacket(garp)
	_ = r.writeUSBPacket(pkt)
}

// buildARPRequest constructs a broadcast ARP request Ethernet frame.
func (r *Relay) buildARPRequest(targetIP net.IP) []byte {
	arp := make([]byte, 42)
	copy(arp[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(arp[6:12], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	binary.BigEndian.PutUint16(arp[12:14], 0x0806)
	binary.BigEndian.PutUint16(arp[14:16], 1)
	binary.BigEndian.PutUint16(arp[16:18], 0x0800)
	arp[18] = 6
	arp[19] = 4
	binary.BigEndian.PutUint16(arp[20:22], 1)
	copy(arp[22:28], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	if len(targetIP) >= 4 {
		copy(arp[38:42], targetIP.To4())
	}
	return arp
}

// buildDHCPDiscover constructs a DHCP Discover Ethernet frame.
func (r *Relay) buildDHCPDiscover() []byte {
	return r.buildDHCPPacket(1, nil, nil)
}

// buildDHCPRequest constructs a DHCP Request Ethernet frame.
func (r *Relay) buildDHCPRequest(requestedIP, serverIP net.IP) []byte {
	return r.buildDHCPPacket(3, requestedIP, serverIP)
}

// buildDHCPPacket constructs a DHCP Ethernet frame for Discover (type=1) or Request (type=3).
func (r *Relay) buildDHCPPacket(dhcpType byte, requestedIP, serverIP net.IP) []byte {
	dhcp := make([]byte, 342) // 14(Eth) + 20(IP) + 8(UDP) + 300(BOOTP/DHCP)

	// Ethernet Header (Broadcast)
	copy(dhcp[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(dhcp[6:12], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})
	binary.BigEndian.PutUint16(dhcp[12:14], 0x0800)

	// IPv4 Header
	dhcp[14] = 0x45
	binary.BigEndian.PutUint16(dhcp[16:18], 328)
	dhcp[22] = 64
	dhcp[23] = 17
	copy(dhcp[30:34], []byte{255, 255, 255, 255})

	// IPv4 checksum
	var sum uint32
	for i := 14; i < 34; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(dhcp[i : i+2]))
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	binary.BigEndian.PutUint16(dhcp[24:26], ^uint16(sum))

	// UDP Header
	binary.BigEndian.PutUint16(dhcp[34:36], 68)
	binary.BigEndian.PutUint16(dhcp[36:38], 67)
	binary.BigEndian.PutUint16(dhcp[38:40], 308)

	// BOOTP Payload
	dhcp[42] = 1
	dhcp[43] = 1
	dhcp[44] = 6
	binary.BigEndian.PutUint32(dhcp[46:50], 0x12345678)
	binary.BigEndian.PutUint16(dhcp[52:54], 0x8000)
	copy(dhcp[70:76], []byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x01})

	// DHCP Magic Cookie
	copy(dhcp[278:282], []byte{0x63, 0x82, 0x53, 0x63})

	// DHCP Options
	optOff := 282
	dhcp[optOff] = 53
	dhcp[optOff+1] = 1
	dhcp[optOff+2] = dhcpType
	optOff += 3

	if dhcpType == 3 && requestedIP != nil && serverIP != nil {
		dhcp[optOff] = 50
		dhcp[optOff+1] = 4
		copy(dhcp[optOff+2:optOff+6], requestedIP.To4())
		optOff += 6

		dhcp[optOff] = 54
		dhcp[optOff+1] = 4
		copy(dhcp[optOff+2:optOff+6], serverIP.To4())
		optOff += 6
	}

	dhcp[optOff] = 255
	return dhcp
}

// inspectPacket logs IP packet details for debugging (only called at Trace level).
func (r *Relay) inspectPacket(data []byte, direction string) {
	if len(data) < 20 {
		return
	}
	if data[0]>>4 != 4 {
		return
	}
	src := fmt.Sprintf("%d.%d.%d.%d", data[12], data[13], data[14], data[15])
	dst := fmt.Sprintf("%d.%d.%d.%d", data[16], data[17], data[18], data[19])
	log.Trace().Str("component", "relay").Str("dir", direction).Str("src", src).Str("dst", dst).Msg("packet")
}

// Stop shuts down the relay.
func (r *Relay) Stop() {
	r.cancel()
}
