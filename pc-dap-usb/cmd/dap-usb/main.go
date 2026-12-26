package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/mux"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/pairkey"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/transport"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/usbip"
)

type managedBackend struct {
	dialFn         func(ctx context.Context) (net.Conn, error)
	discovery      *discoveryTarget
	probeID        string
	dialing        chan struct{}
	dialCancel     context.CancelFunc
	session        uint64
	codingMu       sync.Mutex
	coding         *lineCoding
	submitMu       sync.Mutex
	helloCfg       mux.HelloConfig
	logf           func(string, ...any)
	mu             sync.Mutex
	client         *mux.Client
	negPacketCount uint8
	sendGen        uint64
	uartOutCh      chan []byte
	stopForward    chan struct{}
	stopMaintain   context.CancelFunc
}

type lineCoding struct {
	baud               uint32
	stop, parity, bits byte
}

func (lc *lineCoding) apply(c *mux.Client) error {
	return c.SetUARTLineCoding(lc.baud, lc.stop, lc.parity, lc.bits)
}

func newManagedBackend(dialFn func(context.Context) (net.Conn, error), helloCfg mux.HelloConfig, logf func(string, ...any)) *managedBackend {
	rand.Read(helloCfg.ClientID[:])
	return &managedBackend{
		dialing:   make(chan struct{}, 1),
		dialFn:    dialFn,
		helloCfg:  helloCfg,
		logf:      logf,
		uartOutCh: make(chan []byte, 64),
	}
}

func (m *managedBackend) Connect(ctx context.Context) error {
	_, err := m.getOrReconnect(ctx)
	return err
}

func (m *managedBackend) publishLocked(c *mux.Client, caps mux.NegotiatedCaps) {
	m.client = c
	m.probeID = caps.ProbeID
	m.negPacketCount = caps.PacketCount
	if m.stopForward != nil {
		close(m.stopForward)
		m.stopForward = nil
	}
	stop := make(chan struct{})
	m.stopForward = stop
	out := m.uartOutCh
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-c.Closed():
				return
			case chunk, ok := <-c.UARTReceiveChannel():
				if !ok {
					return
				}
				select {
				case out <- chunk:
				default:
					select {
					case <-out:
					default:
					}
					select {
					case out <- chunk:
					default:
					}
				}
			}
		}
	}()
}

func (m *managedBackend) getOrReconnect(ctx context.Context) (*mux.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	m.mu.Lock()
	session := m.session
	m.mu.Unlock()
	select {
	case m.dialing <- struct{}{}:
		defer func() { <-m.dialing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m.mu.Lock()
	if session != m.session {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.client != nil {
		select {
		case <-m.client.Closed():
			m.logf("probe connection lost, reconnecting...")
			m.client = nil
		default:
			c := m.client
			m.mu.Unlock()
			return c, nil
		}
	}
	m.dialCancel = cancel
	wantID := m.probeID
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.dialCancel = nil
		m.mu.Unlock()
	}()
	conn, err := m.dialFn(ctx)
	if err != nil {
		return nil, err
	}
	c := mux.NewClient(conn)
	published := false
	defer func() {
		if !published {
			_ = c.Close()
		}
	}()
	helloCtx, stopHello := context.WithTimeout(ctx, 5*time.Second)
	caps, err := c.Hello(helloCtx, m.helloCfg)
	stopHello()
	if err != nil {
		return nil, fmt.Errorf("DAP-MUX HELLO failed: %w", err)
	}
	if m.discovery != nil {
		wantID = m.discovery.id
	}
	if wantID != "" && caps.ProbeID != wantID {
		return nil, errors.New("probe identity mismatch, refusing to switch debug targets")
	}

	// Offline SET_LINE_CODING may arrive during HELLO. Publish the stream only
	// once the latest accepted coding has been applied to this exact client.
	m.codingMu.Lock()
	defer m.codingMu.Unlock()
	m.mu.Lock()
	coding := m.coding
	m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if coding != nil {
		if err := coding.apply(c); err != nil {
			return nil, fmt.Errorf("restore UART: %w", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if session != m.session || ctx.Err() != nil {
		return nil, context.Canceled
	}
	m.publishLocked(c, caps)
	published = true
	m.logf("probe connected: %s (pkt=%dB, pipeline=%d, uart=%v)",
		caps.BoardName, caps.PacketSize, caps.PacketCount, m.helloCfg.EnableUART)
	return c, nil
}

func (m *managedBackend) dropClient(c *mux.Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client == c {
		_ = c.Close()
		m.client = nil
	}
}

func (m *managedBackend) StartSession(ctx context.Context) {
	m.mu.Lock()
	if m.stopMaintain != nil {
		m.stopMaintain()
	}
	mctx, cancel := context.WithCancel(ctx)
	m.stopMaintain = cancel
	m.mu.Unlock()

	go m.maintainLoop(mctx)
}

func (m *managedBackend) maintainLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		m.mu.Lock()
		c := m.client
		m.mu.Unlock()

		if c != nil {
			backoff = time.Second
			select {
			case <-ctx.Done():
				return
			case <-c.Closed():
				m.logf("probe connection lost, reconnecting in background...")
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		_, err := m.getOrReconnect(attemptCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			backoff = time.Second
			continue
		}
		m.logf("probe reconnect attempt failed (%v); retrying in %v", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
}

func isSafeRetryDAP(cmd []byte) bool {
	// A lost response leaves target-side execution uncertain for AP/DP memory or
	// pin mutations. Only probe-local idempotent query/setup commands are safe to
	// replay once across a fresh reconnect (including 64B HID-padded reports).
	if len(cmd) == 0 {
		return false
	}
	switch cmd[0] {
	case 0x00: // DAP_Info
		return len(cmd) >= 2
	case 0x01: // DAP_HostStatus (LED)
		return len(cmd) >= 3
	case 0x02: // DAP_Connect
		return len(cmd) >= 2
	case 0x03: // DAP_Disconnect
		return true
	case 0x04: // DAP_TransferConfigure
		return len(cmd) >= 6
	case 0x11: // DAP_SWJ_Clock
		return len(cmd) >= 5
	case 0x13: // DAP_SWD_Configure
		return len(cmd) >= 2
	default:
		return false
	}
}

type managedPendingDAP struct {
	backend     *managedBackend
	client      *mux.Client
	pending     *mux.PendingDAP
	cmd         []byte
	allowReplay bool
	sendGen     uint64
}

func (p *managedPendingDAP) Wait(ctx context.Context) ([]byte, error) {
	resp, err := p.pending.Wait(ctx)
	if err == nil || errors.Is(err, context.Canceled) {
		return resp, err
	}
	p.backend.dropClient(p.client)
	p.backend.submitMu.Lock()
	defer p.backend.submitMu.Unlock()
	p.backend.mu.Lock()
	stillLatest := p.backend.sendGen == p.sendGen
	p.backend.mu.Unlock()
	if !p.allowReplay || !stillLatest || ctx.Err() != nil {
		return nil, err
	}
	c, reconnectErr := p.backend.getOrReconnect(ctx)
	if reconnectErr != nil {
		return nil, errors.Join(err, fmt.Errorf("DAP_Info reconnect: %w", reconnectErr))
	}
	resp, retryErr := c.ExecDAP(ctx, p.cmd)
	if retryErr != nil {
		if !errors.Is(retryErr, context.Canceled) {
			p.backend.dropClient(c)
		}
		return nil, errors.Join(err, fmt.Errorf("DAP_Info retry: %w", retryErr))
	}
	return resp, nil
}

func (m *managedBackend) NegotiatedPacketCount() uint8 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.negPacketCount
}

func (m *managedBackend) SubmitDAPBatch(ctx context.Context, cmds [][]byte) ([]usbip.PendingDAPResult, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	for _, cmd := range cmds {
		if len(cmd) == 0 {
			return nil, errors.New("empty DAP command")
		}
	}
	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	c, err := m.getOrReconnect(ctx)
	if err != nil {
		return nil, err
	}
	allowReplay := len(cmds) == 1 && isSafeRetryDAP(cmds[0]) && c.InFlight() == 0
	m.mu.Lock()
	m.sendGen++
	gen := m.sendGen
	m.mu.Unlock()
	pendings, err := c.StartDAPBatch(ctx, cmds)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.dropClient(c)
		}
		if !allowReplay || ctx.Err() != nil {
			return nil, err
		}
		c, reconnectErr := m.getOrReconnect(ctx)
		if reconnectErr != nil {
			return nil, errors.Join(err, fmt.Errorf("DAP_Info reconnect: %w", reconnectErr))
		}
		pendings, retryErr := c.StartDAPBatch(ctx, cmds)
		if retryErr != nil {
			if !errors.Is(retryErr, context.Canceled) {
				m.dropClient(c)
			}
			return nil, errors.Join(err, fmt.Errorf("DAP_Info retry: %w", retryErr))
		}
		return []usbip.PendingDAPResult{
			&managedPendingDAP{backend: m, client: c, pending: pendings[0], cmd: cmds[0], allowReplay: false},
		}, nil
	}
	results := make([]usbip.PendingDAPResult, len(pendings))
	for i, p := range pendings {
		results[i] = &managedPendingDAP{
			backend:     m,
			client:      c,
			pending:     p,
			cmd:         cmds[i],
			allowReplay: allowReplay,
			sendGen:     gen,
		}
	}
	return results, nil
}

func (m *managedBackend) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	results, err := m.SubmitDAPBatch(ctx, [][]byte{cmd})
	if err != nil {
		return nil, err
	}
	return results[0].Wait(ctx)
}

func (m *managedBackend) AbortDAP(ctx context.Context) error {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c == nil {
		return nil
	}
	return c.Abort(ctx)
}

func (m *managedBackend) WriteUART(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := m.getOrReconnect(ctx)
	if err != nil {
		return err
	}
	if err := c.WriteUART(data); err != nil {
		m.dropClient(c)
		return err
	}
	return nil
}

func (m *managedBackend) SetUARTLineCoding(baud uint32, stopBits, parity, dataBits uint8) error {
	// MUX v1 has no UART configuration ACK. Match the probe's update_coding
	// limits before reporting success to USB or saving a setting for reconnect.
	if baud < 300 || baud > 4000000 || dataBits < 5 || dataBits > 8 ||
		parity > 2 || stopBits > 2 || (stopBits == 1 && dataBits != 5) || (stopBits == 2 && dataBits == 5) {
		return errors.New("unsupported UART line coding")
	}
	m.codingMu.Lock()
	defer m.codingMu.Unlock()
	lc := &lineCoding{baud, stopBits, parity, dataBits}
	m.mu.Lock()
	c := m.client
	if c == nil {
		m.coding = lc
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	if err := lc.apply(c); err != nil {
		m.dropClient(c)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != c {
		return net.ErrClosed
	}
	m.coding = lc
	return nil
}

func (m *managedBackend) UARTReceiveChannel() <-chan []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uartOutCh
}

func (m *managedBackend) Disconnect() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.session++
	m.sendGen++
	m.negPacketCount = 0
	m.coding = nil
	m.uartOutCh = make(chan []byte, 64)
	if m.dialCancel != nil {
		m.dialCancel()
	}
	if m.stopMaintain != nil {
		m.stopMaintain()
		m.stopMaintain = nil
	}
	if m.stopForward != nil {
		close(m.stopForward)
		m.stopForward = nil
	}
	if m.client != nil {
		_ = m.client.Close()
		m.client = nil
	}
}

func validateAttach(listen string, auto bool) error {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if auto && port != "3240" {
		return errors.New("automatic USB/IP attach requires port 3240; use -attach=false for a custom listener")
	}
	return nil
}

func main() {
	var (
		flagTailcat        = flag.Bool("tailcat", false, "Connect via Tailcat (reads tc... invite from -invite or stdin)")
		flagAllowRelay     = flag.Bool("allow-relay", true, "Allow automatic DERP relay fallback during transient UDP loss (P2P direct is always preferred)")
		flagDirectOnly     = flag.Bool("direct-only", false, "Require direct UDP observations and close on detected fallback (periodic checks cannot exclude intervening relayed packets)")
		flagGatewayPortmap = flag.Bool("gateway-portmap", true, "Ask the current gateway for a Tailcat UDP port mapping using PCP or NAT-PMP")
		flagInvite         = flag.String("invite", "", "Tailcat tc... invite address (implies -tailcat)")
		flagPairKey        = flag.Bool("pair-key", false, "Connect via Tailcat short pairing passphrase read from stdin (matches pair_key= in probe wifi.txt)")
		flagDerpHost       = flag.String("derp-host", "", "Custom DERP host for -pair-key (default tc304a.ipn.dev; must match probe wifi.txt)")
		flagDerpPort       = flag.Uint("derp-port", pairkey.DefaultDERPPort, "Custom DERP TLS port for -pair-key")
		flagStunPort       = flag.Uint("stun-port", pairkey.DefaultSTUNPort, "Custom STUN UDP port for -pair-key")
		flagVerifyCert     = flag.Bool("verify-cert", true, "Verify DERP TLS certificate for -pair-key (set false when probe wifi.txt has verify_cert=0)")
		flagLAN            = flag.String("lan", "", "Connect directly to ESP32-S3 LAN IP address (e.g. 192.168.1.50)")
		flagDiscover       = flag.Bool("discover", false, "Discover ESP32-S3 DAPLink probes on the local LAN and connect")
		flagPort           = flag.Uint("port", mux.DefaultMuxPort, "Remote DAP-MUX TCP port on ESP32-S3")
		flagListen         = flag.String("listen", "127.0.0.1:3240", "Local USB/IP listen address")
		flagUSBMode        = flag.String("usb-mode", "winusb", "Virtual USB CMSIS-DAP mode: winusb (v2 Bulk 512B) or hid (v1 64B fallback)")
		flagWithCDC        = flag.Bool("with-cdc", true, "Also expose virtual USB CDC-ACM serial port (COM port)")
		flagAttach         = flag.Bool("attach", true, "Automatically run usbip attach/detach on startup/exit")
		flagUSBIPBin       = flag.String("usbip-bin", "", "Path to usbip.exe / usbip binary (optional; auto-detected if empty)")
		flagAutoInstall    = flag.Bool("auto-install-driver", true, "On Windows, automatically install usbip-win2 if missing")
		flagUpdateDriver   = flag.Bool("update-driver", false, "On Windows, install or update usbip-win2 driver before attaching (can be run standalone)")
		flagPacketSize     = flag.Uint("packet-size", 512, "CMSIS-DAP v2 WinUSB packet size in bytes (64-1088; HID is always 64)")
		flagPacketCount    = flag.Uint("packet-count", 8, "CMSIS-DAP pipeline packet count (1-16)")
		flagVerbose        = flag.Bool("v", false, "Verbose Tailcat/USBIP logs")

		// Direct HEX/BIN flashing, Read/Write protection, and CMSIS-Pack algorithm flags (compatible with both USB and Remote)
		flagUSB           = flag.String("usb", "", "Use local USB CMSIS-DAP probe for flashing/protection ('auto', 'physical', 'net', or serial)")
		flagListUSB       = flag.Bool("list-usb", false, "List connected local USB CMSIS-DAP probes (physical wired & virtual wireless)")
		flagProbeTarget   = flag.Bool("probe-target", false, "Identify connected target MCU and display Read/Write protection status")
		flagChip          = flag.String("chip", "", "Select target MCU chip model (auto-picks local .FLM -> built-in direct -> online pull; e.g. STM32F407VG, STM32G030C8)")
		flagListChips     = flag.Bool("list-chips", false, "List built-in selectable MCU chip presets")
		flagFlashHex      = flag.String("flash-hex", "", "Flash an Intel HEX (.hex) or binary (.bin) file to target MCU over USB or Remote")
		flagReadHex       = flag.String("read-hex", "", "Read target MCU Flash and save as Intel HEX (.hex) or binary (.bin)")
		flagReadAddr      = flag.String("read-addr", "", "Start Flash address for -read-hex (default: target chip Flash base, e.g. 0x08000000)")
		flagReadSize      = flag.Uint("read-size", 0, "Byte length to read for -read-hex (0 = auto from chip Flash size)")
		flagBinAddr       = flag.String("bin-addr", "", "Base Flash address when -flash-hex points to a raw .bin file (default: chip Flash base or 0x08000000)")
		flagFLM           = flag.String("flm", "", "Path or local algorithm name of .FLM flash algorithm (auto-matched if omitted)")
		flagPullAlgo      = flag.String("pull-algo", "", "Pull .FLM flash algorithms for chip series or .pack/.FLM URL into local library (e.g. STM32F1, STM32G0, GD32F30x)")
		flagPullFilter    = flag.String("pull-filter", "", "Optional filename filter when pulling .FLM algorithms from a CMSIS-Pack")
		flagListAlgos     = flag.Bool("list-algos", false, "List locally cached .FLM flash algorithms")
		flagScanKeilAlgos = flag.Bool("scan-keil-algos", false, "Scan local Keil MDK / Arm Packs directories and import .FLM algorithms")
		flagAlgoDir       = flag.String("algo-dir", "", "Custom local .FLM algorithm cache directory")
		flagEraseMode     = flag.String("erase", "sector", "Flash erase mode: 'sector' (needed sectors only) or 'chip' (full mass erase)")
		flagVerifyFlash   = flag.Bool("verify", true, "Verify Flash memory contents after programming")
		flagResetAfter    = flag.Bool("reset", true, "Reset and run target MCU after programming")
		flagAutoUnlock    = flag.Bool("auto-unlock", false, "Automatically clear Read/Write protection before flashing if target is locked")
		flagRDP           = flag.String("rdp", "keep", "Configure Read Protection: keep | off (Level 0, mass-erases if locked) | level1")
		flagWRP           = flag.String("wrp", "keep", "Configure Write Protection: keep | off | all | range:<start>-<end> | mask:0xHEX")
		flagSWDClock      = flag.Uint("swd-clock", 2000000, "SWD debug clock in Hz for flashing/probing")
		flagRAMBase       = flag.String("ram-base", "", "Override target SRAM base address for .FLM execution (e.g. 0x20000000)")
		flagRAMSize       = flag.Uint("ram-size", 0, "Override target SRAM size in bytes for .FLM execution")
		flagYes           = flag.Bool("yes", false, "Skip interactive confirmation for destructive operations (-erase chip, -rdp off, -auto-unlock of a read-protected chip)")
	)
	flag.Parse()
	if err := validateAttach(*flagListen, *flagAttach); err != nil {
		log.Fatal(err)
	}

	log.SetFlags(log.Ltime)
	logf := func(format string, args ...any) {
		log.Printf(format, args...)
	}
	tcLogf := func(format string, args ...any) {
		if *flagVerbose {
			log.Printf("[tailcat] "+format, args...)
		}
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	// Resolve invite if provided via positional arg after -tailcat or via -invite.
	invite := strings.TrimSpace(*flagInvite)
	if *flagPairKey {
		*flagTailcat = true
	} else if invite != "" {
		*flagTailcat = true
	} else if *flagTailcat && flag.NArg() > 0 {
		invite = strings.TrimSpace(flag.Arg(0))
	}

	if *flagDirectOnly {
		*flagAllowRelay = false
	}

	flashFlags := cliFlashFlags{
		USB:            *flagUSB,
		ListUSB:        *flagListUSB,
		ProbeTarget:    *flagProbeTarget,
		Chip:           *flagChip,
		ListChips:      *flagListChips,
		FlashFile:      *flagFlashHex,
		ReadHexOut:     *flagReadHex,
		ReadAddr:       *flagReadAddr,
		ReadSize:       *flagReadSize,
		BinBaseAddr:    *flagBinAddr,
		FLMSelector:    *flagFLM,
		PullAlgo:       *flagPullAlgo,
		PullFilter:     *flagPullFilter,
		ListAlgos:      *flagListAlgos,
		ScanKeilAlgos:  *flagScanKeilAlgos,
		EraseMode:      *flagEraseMode,
		Verify:         *flagVerifyFlash,
		ResetAfter:     *flagResetAfter,
		AutoUnlock:     *flagAutoUnlock,
		RDP:            *flagRDP,
		WRP:            *flagWRP,
		SWDClockHz:     *flagSWDClock,
		RAMBase:        *flagRAMBase,
		RAMSize:        *flagRAMSize,
		AlgoDir:        *flagAlgoDir,
		Yes:            *flagYes,
		Tailcat:        *flagTailcat,
		Invite:         invite,
		PairKeyStdin:   *flagPairKey,
		DerpHost:       *flagDerpHost,
		DerpPort:       *flagDerpPort,
		StunPort:       *flagStunPort,
		VerifyCert:     *flagVerifyCert,
		AllowRelay:     *flagAllowRelay,
		GatewayPortmap: *flagGatewayPortmap,
		LANHost:        strings.TrimSpace(*flagLAN),
		Discover:       *flagDiscover,
		Port:           *flagPort,
	}
	if flashFlags.isActionRequested() {
		if err := runCLIFlashTools(ctx, flashFlags, logf); err != nil {
			log.Fatalf("flash/protection error: %v", err)
		}
		return
	}

	// Mode 1: LAN auto-discovery (supports dynamic re-discovery if probe boots late or changes IP)
	lanHost := strings.TrimSpace(*flagLAN)
	var discovery *discoveryTarget

	if !*flagTailcat && !*flagDiscover && lanHost == "" {
		if *flagUpdateDriver {
			installCtx, cancelInstall := context.WithTimeout(ctx, 5*time.Minute)
			bin, err := usbip.EnsureUSBIPBinary(installCtx, usbip.DriverEnsureOptions{
				ExplicitBin: *flagUSBIPBin,
				AutoInstall: true,
				ForceUpdate: true,
				Logf:        logf,
			})
			cancelInstall()
			if err != nil {
				log.Fatalf("driver install/update failed: %v", err)
			}
			logf("usbip-win2 driver install/update complete: %s", bin)
			return
		}
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  dap-usb -tailcat [tc...]              # P2P UDP preferred with seamless DERP fallback")
		fmt.Fprintln(os.Stderr, "  dap-usb -tailcat -direct-only [tc...] # Close on detected relay fallback")
		fmt.Fprintln(os.Stderr, "  dap-usb -lan 192.168.1.50             # Direct LAN connection")
		fmt.Fprintln(os.Stderr, "  dap-usb -discover                     # Auto-discover ESP32 on LAN")
		fmt.Fprintln(os.Stderr, "  dap-usb -update-driver                # Install or update Windows usbip-win2 driver")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Options:")
		flag.PrintDefaults()
		os.Exit(2)
	}

	var (
		dialFn  func(context.Context) (net.Conn, error)
		tcDial  *transport.TailcatDialer
		cleanup func()
	)

	if *flagTailcat {
		if *flagPairKey && invite == "" {
			fmt.Print("Enter ESP32 pair_key (from wifi.txt): ")
			sc := bufio.NewScanner(os.Stdin)
			if !sc.Scan() {
				log.Fatalf("no pair_key provided")
			}
			derived, derr := pairkey.DeriveInvite(sc.Text(), pairkey.Options{
				DERPHost:   *flagDerpHost,
				DERPPort:   uint16(*flagDerpPort),
				STUNPort:   uint16(*flagStunPort),
				VerifyCert: *flagVerifyCert,
			})
			if derr != nil {
				log.Fatalf("invalid pair_key: %v", derr)
			}
			invite = derived
		} else if invite == "" {
			fmt.Print("Paste ESP32 Tailcat invite (tc...): ")
			sc := bufio.NewScanner(os.Stdin)
			if !sc.Scan() {
				log.Fatalf("no invite provided")
			}
			invite = strings.TrimSpace(sc.Text())
		}
		var err error
		tcDial, err = transport.NewTailcatDialer(invite, uint16(*flagPort), *flagAllowRelay, tcLogf, logf)
		if err != nil {
			log.Fatalf("%v", err)
		}
		if *flagGatewayPortmap {
			if err := transport.EnableGatewayPortMapping(); err != nil {
				logf("WARNING: gateway port mapping unavailable: %v", err)
			}
		}
		dialFn = func(dctx context.Context) (net.Conn, error) {
			conn, derr := tcDial.Dial(dctx)
			if derr == nil {
				go func() {
					time.Sleep(400 * time.Millisecond)
					if summary, serr := tcDial.PathSummary(ctx); serr == nil && summary != "" && summary != "disconnected" {
						logf("tailcat path: %s", summary)
					}
				}()
			}
			return conn, derr
		}
		cleanup = func() { _ = tcDial.Close() }
		if *flagAllowRelay {
			logf("transport: Tailcat (P2P UDP direct preferred + seamless relay fallback)")
		} else {
			logf("transport: Tailcat (periodic UDP checks; closes DAP on detected relay or 15s without a direct reply)")
		}
	} else if *flagDiscover {
		discovery = &discoveryTarget{scan: transport.DiscoverLAN, logf: logf}
		logf("transport: LAN TCP auto-discover (waiting for probe on UDP %d)", transport.DiscoverUDPPort)
		dialFn = discovery.dial
	} else {
		host := lanHost
		port := uint16(*flagPort)
		dialFn = func(dctx context.Context) (net.Conn, error) {
			return transport.DialLAN(dctx, host, port)
		}
		logf("transport: LAN TCP direct -> %s:%d", host, port)
	}
	if cleanup != nil {
		defer cleanup()
	}

	usbMode := usbip.USBMode(strings.ToLower(*flagUSBMode))
	if usbMode != usbip.ModeWinUSB && usbMode != usbip.ModeHID {
		log.Fatalf("invalid -usb-mode %q (expected winusb or hid)", *flagUSBMode)
	}
	profile := usbip.BuildDeviceProfile(usbMode, *flagWithCDC, "ESP32S3-NET-0001")

	pktCount := uint8(max(1, min(*flagPacketCount, 16)))
	pktSize := uint16(max(64, min(*flagPacketSize, 1088)))
	if usbMode == usbip.ModeHID {
		pktCount = 1
		pktSize = 64
	}
	profile.DapPacketSize = pktSize
	profile.DapPacketCount = pktCount
	helloCfg := mux.HelloConfig{
		PacketSize:  profile.DapPacketSize,
		PacketCount: pktCount,
		HIDMode:     usbMode == usbip.ModeHID,
		EnableUART:  *flagWithCDC,
	}

	backend := newManagedBackend(dialFn, helloCfg, logf)
	backend.discovery = discovery
	srv := usbip.NewServer(profile, backend, logf)

	if tcDial != nil && !*flagAllowRelay {
		logf("waiting up to 60s for two consecutive direct UDP probes before offering USB/IP...")
		waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := tcDial.WaitDirect(waitCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Fatalf("Tailcat direct path unavailable: %v", err)
		}
	}
	ln, err := net.Listen("tcp", *flagListen)
	if err != nil {
		log.Fatalf("failed to listen USB/IP on %s: %v", *flagListen, err)
	}
	logf("USB/IP server listening on %s (%s)", *flagListen, usbip.FormatEndpointSummary(profile))

	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- srv.Serve(ctx, ln)
	}()

	// Direct sessions already probe their own path and close the stream on loss.
	if tcDial != nil && *flagAllowRelay {
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if summary, err := tcDial.PathSummary(ctx); err == nil && summary != "" && summary != "disconnected" {
						logf("tailcat path: %s", summary)
					}
				}
			}
		}()
	}

	var attachHandle *usbip.AttachHandle
	if *flagAttach {
		usbipBin := *flagUSBIPBin
		ensureCtx, cancelEnsure := context.WithTimeout(ctx, 5*time.Minute)
		resolvedBin, ensureErr := usbip.EnsureUSBIPBinary(ensureCtx, usbip.DriverEnsureOptions{
			ExplicitBin: usbipBin,
			AutoInstall: *flagAutoInstall,
			ForceUpdate: *flagUpdateDriver,
			Logf:        logf,
		})
		cancelEnsure()
		if ensureErr != nil {
			logf("WARNING: usbip driver setup failed: %v", ensureErr)
		} else {
			usbipBin = resolvedBin
		}

		host, _, splitErr := net.SplitHostPort(*flagListen)
		if splitErr != nil || host == "" {
			host = "127.0.0.1"
		}
		var attachMu sync.Mutex
		doAttach := func(isRetry bool) bool {
			attachCtx, cancelAttach := context.WithTimeout(ctx, 25*time.Second)
			h, err := usbip.StartAttach(attachCtx, usbipBin, host, profile.Summary.BusID)
			cancelAttach()
			if err != nil {
				if !isRetry {
					logf("WARNING: auto-attach failed: %v (will retry in background)", err)
				} else {
					logf("WARNING: virtual USB re-attach attempt failed: %v", err)
				}
				return false
			}
			attachMu.Lock()
			prev := attachHandle
			attachHandle = h
			attachMu.Unlock()
			// A one-shot client's old VHCI port can already belong to another
			// attachment. Only a foreground process still has a unique handle.
			if prev != nil && prev.Foreground {
				_ = prev.Close()
			}
			modeNote := "detach-on-exit"
			if h.Foreground {
				modeNote = "foreground usbip-win"
			}
			logf("virtual USB device attached [%s]! (%s)", modeNote, h.Output)
			if !isRetry {
				logf("Open Keil (CMSIS-DAP Debugger) / OpenOCD / pyOCD — works identically to wired USB. Press Ctrl+C to detach and exit.")
			}
			return true
		}

		initialOK := doAttach(false)
		// Self-healing USB/IP attachment monitor: re-attaches automatically if VHCI detaches
		// (e.g. after Windows sleep/wake or initial transient attach failure).
		go func() {
			// Give initial attach a moment to complete OP_REQ_IMPORT.
			if initialOK {
				select {
				case <-ctx.Done():
					return
				case <-time.After(4 * time.Second):
				}
			}
			unattachedTicks := 0
			if !initialOK {
				unattachedTicks = 2
			}
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if srv.AttachedCount() > 0 {
						unattachedTicks = 0
						continue
					}
					unattachedTicks++
					if unattachedTicks < 2 {
						continue
					}
					logf("virtual USB not currently attached; attempting auto-attach...")
					if doAttach(true) {
						unattachedTicks = 0
					}
				}
			}
		}()

		defer func() {
			attachMu.Lock()
			h := attachHandle
			attachHandle = nil
			attachMu.Unlock()
			if h != nil && (h.Foreground || srv.AttachedCount() > 0) {
				if err := h.Close(); err != nil {
					logf("detach warning: %v", err)
				} else {
					logf("detached virtual USB device")
				}
			}
		}()
	} else {
		logf("auto-attach disabled; run: usbip attach -r 127.0.0.1 -b %s", profile.Summary.BusID)
	}

	select {
	case <-ctx.Done():
		logf("shutting down...")
	case err := <-srvErrCh:
		if err != nil {
			logf("USB/IP server stopped with error: %v", err)
		}
	}

	backend.Disconnect()
}
