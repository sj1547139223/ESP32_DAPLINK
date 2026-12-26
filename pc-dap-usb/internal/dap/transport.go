package dap

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/mux"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/pairkey"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/transport"
)

const (
	CmdInfo              uint8 = 0x00
	CmdConnect           uint8 = 0x02
	CmdDisconnect        uint8 = 0x03
	CmdTransferConfigure uint8 = 0x04
	CmdTransfer          uint8 = 0x05
	CmdTransferBlock     uint8 = 0x06
	CmdTransferAbort     uint8 = 0x07
	CmdWriteAbort        uint8 = 0x08
	CmdSWJPins           uint8 = 0x10
	CmdSWJClock          uint8 = 0x11
	CmdSWJSequence       uint8 = 0x12
	CmdSWDConfigure      uint8 = 0x13
	CmdExecuteCommands   uint8 = 0x7F

	InfoIDVendor      uint8 = 0x01
	InfoIDProduct     uint8 = 0x02
	InfoIDSerial      uint8 = 0x03
	InfoIDPacketCount uint8 = 0xFE
	InfoIDPacketSize  uint8 = 0xFF

	PortSWD uint8 = 0x01
)

// ProbeInfo describes an available local USB (physical or virtual) or remote network CMSIS-DAP probe.
type ProbeInfo struct {
	ID           string `json:"id"`
	Source       string `json:"source"`     // "usb" | "remote"
	Kind         string `json:"kind"`       // "winusb" | "hid" | "tailcat" | "lan"
	DevicePath   string `json:"devicePath"` // OS interface path for local USB probes
	Vendor       string `json:"vendor"`
	Product      string `json:"product"`
	Serial       string `json:"serial"`
	VID          uint16 `json:"vid"`
	PID          uint16 `json:"pid"`
	IsVirtualNet bool   `json:"isVirtualNet"` // True when backed by dap-usb virtual USB (ESP32S3-NET-*)
	PacketSize   int    `json:"packetSize"`
	PacketCount  int    `json:"packetCount"`
	Label        string `json:"label"`
}

// Transport abstracts packet-level CMSIS-DAP v1/v2 command execution across wired USB,
// virtual USB (WinUSB/HID), and direct wireless DAP-MUX (Tailcat / LAN).
type Transport interface {
	ExecDAP(ctx context.Context, cmd []byte) ([]byte, error)
	PacketSize() int
	PacketCount() int
	ProbeInfo() ProbeInfo
	Close() error
}

// BatchTransport is optionally implemented by high-latency transports (such as direct
// DAP-MUX over Tailcat/LAN) to pipeline multiple independent CMSIS-DAP frames in one burst.
type BatchTransport interface {
	Transport
	ExecDAPBatch(ctx context.Context, cmds [][]byte) ([][]byte, error)
}

// RemoteConfig specifies parameters for direct driverless remote connection to an ESP32-S3 probe.
type RemoteConfig struct {
	Mode           string // "tailcat" | "discover" | "lan"
	AuthMode       string // "pair_key" | "invite"
	Invite         string
	PairKey        string
	PairDerpHost   string
	PairDerpPort   uint16
	PairStunPort   uint16
	PairInsecure   bool
	AllowRelay     bool
	GatewayPortmap bool
	LANHost        string
	Port           uint16
	PacketSize     uint16
	PacketCount    uint8
}

type muxTransport struct {
	client  *mux.Client
	info    ProbeInfo
	closers []io.Closer
}

func (m *muxTransport) PacketSize() int      { return m.info.PacketSize }
func (m *muxTransport) PacketCount() int     { return m.info.PacketCount }
func (m *muxTransport) ProbeInfo() ProbeInfo { return m.info }

func (m *muxTransport) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	return m.client.ExecDAP(ctx, cmd)
}

func (m *muxTransport) ExecDAPBatch(ctx context.Context, cmds [][]byte) ([][]byte, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	limit := m.info.PacketCount
	if limit < 1 {
		limit = 1
	}
	out := make([][]byte, 0, len(cmds))
	for off := 0; off < len(cmds); off += limit {
		end := off + limit
		if end > len(cmds) {
			end = len(cmds)
		}
		pendings, err := m.client.StartDAPBatch(ctx, cmds[off:end])
		if err != nil {
			return nil, err
		}
		for i, p := range pendings {
			resp, werr := p.Wait(ctx)
			if werr != nil {
				for j := i + 1; j < len(pendings); j++ {
					pendings[j].Cancel()
				}
				return nil, werr
			}
			out = append(out, resp)
		}
	}
	return out, nil
}

func (m *muxTransport) Close() error {
	var firstErr error
	if m.client != nil {
		if err := m.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, c := range m.closers {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// WrapMuxClient wraps an already-negotiated mux.Client as a CMSIS-DAP Transport.
func WrapMuxClient(c *mux.Client, caps mux.NegotiatedCaps, kind, label string, closers ...io.Closer) BatchTransport {
	pktSize := int(caps.PacketSize)
	if pktSize < 64 {
		pktSize = 512
	}
	pktCnt := int(caps.PacketCount)
	if pktCnt < 1 {
		pktCnt = 1
	}
	if label == "" {
		label = fmt.Sprintf("远程直连 (%s)", caps.BoardName)
	}
	return &muxTransport{
		client: c,
		info: ProbeInfo{
			ID:           "remote:" + kind,
			Source:       "remote",
			Kind:         kind,
			Vendor:       "ESP DAPLink",
			Product:      caps.BoardName,
			Serial:       caps.ProbeID,
			IsVirtualNet: true,
			PacketSize:   pktSize,
			PacketCount:  pktCnt,
			Label:        label,
		},
		closers: closers,
	}
}

// DialRemoteTransport establishes a direct DAP-MUX session over Tailcat or LAN without needing usbip-win2.
func DialRemoteTransport(ctx context.Context, cfg RemoteConfig, logf func(string, ...any)) (Transport, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "tailcat"
	}
	port := cfg.Port
	if port == 0 {
		port = mux.DefaultMuxPort
	}
	pktSize := cfg.PacketSize
	if pktSize < 64 || pktSize > 1088 {
		pktSize = 1088
	}
	pktCnt := cfg.PacketCount
	if pktCnt < 1 || pktCnt > 16 {
		pktCnt = 16
	}

	var (
		conn    net.Conn
		err     error
		closers []io.Closer
		kind    string
		label   string
	)

	switch mode {
	case "lan":
		host := strings.TrimSpace(cfg.LANHost)
		if host == "" {
			return nil, errors.New("未填写探针局域网 IP 地址 (-lan)")
		}
		kind = "lan"
		label = fmt.Sprintf("局域网直连 %s:%d", host, port)
		logf("[Flash] 正在连接局域网探针 %s:%d ...", host, port)
		conn, err = transport.DialLAN(ctx, host, port)
		if err != nil {
			return nil, fmt.Errorf("连接局域网探针 %s:%d 失败: %w", host, port, err)
		}

	case "discover":
		kind = "lan"
		logf("[Flash] 正在局域网广播发现 ESP32-S3 探针 (UDP 3249) ...")
		probes, derr := transport.DiscoverLAN(ctx, 1500*time.Millisecond)
		if derr != nil {
			return nil, fmt.Errorf("局域网扫描探针失败: %w", derr)
		}
		if len(probes) == 0 {
			return nil, errors.New("未在当前局域网发现任何 ESP32-S3 探针")
		}
		chosen := probes[0]
		pPort := chosen.Port
		if pPort == 0 {
			pPort = port
		}
		label = fmt.Sprintf("局域网发现 %s (%s:%d)", chosen.Name, chosen.IP, pPort)
		logf("[Flash] 已发现探针 %s (%s:%d)，正在建立连接...", chosen.Name, chosen.IP, pPort)
		conn, err = transport.DialLAN(ctx, chosen.IP, pPort)
		if err != nil {
			return nil, fmt.Errorf("连接发现的探针 %s:%d 失败: %w", chosen.IP, pPort, err)
		}

	case "tailcat":
		kind = "tailcat"
		invite := strings.TrimSpace(cfg.Invite)
		authMode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
		if authMode == "pair_key" || (invite == "" && strings.TrimSpace(cfg.PairKey) != "") {
			pk := strings.Trim(cfg.PairKey, " \t\r\n")
			if pk == "" {
				return nil, errors.New("远程直连需要填写短配对口令 (pair_key) 或完整邀请码")
			}
			opts := pairkey.DefaultOptions()
			if h := strings.TrimSpace(cfg.PairDerpHost); h != "" {
				opts.DERPHost = h
			}
			if cfg.PairDerpPort > 0 {
				opts.DERPPort = cfg.PairDerpPort
			}
			opts.STUNPort = cfg.PairStunPort
			if opts.DERPHost == pairkey.DefaultDERPHost && opts.STUNPort == 0 {
				opts.STUNPort = pairkey.DefaultSTUNPort
			}
			opts.VerifyCert = !cfg.PairInsecure
			invite, err = pairkey.DeriveInvite(pk, opts)
			if err != nil {
				return nil, fmt.Errorf("短配对口令派生失败: %w", err)
			}
		}
		if invite == "" {
			return nil, errors.New("远程直连需要填写短配对口令或 Tailcat 邀请码")
		}

		if cfg.GatewayPortmap {
			_ = transport.EnableGatewayPortMapping()
		}

		tcDialer, terr := transport.NewTailcatDialer(invite, port, cfg.AllowRelay, nil, logf)
		if terr != nil {
			closeAll(closers)
			return nil, fmt.Errorf("初始化 Tailcat 失败: %w", terr)
		}
		closers = append(closers, tcDialer)
		label = "Tailcat 远程直连"
		logf("[Flash] 正在通过 Tailcat 建立加密隧道连接远端探针...")
		conn, err = tcDialer.Dial(ctx)
		if err != nil {
			closeAll(closers)
			return nil, fmt.Errorf("Tailcat 远程连接探针失败: %w", err)
		}

	default:
		return nil, fmt.Errorf("未知的远程连接模式: %q", cfg.Mode)
	}

	mc := mux.NewClient(conn)
	var helloCfg mux.HelloConfig
	_, _ = rand.Read(helloCfg.ClientID[:])
	helloCfg.PacketSize = pktSize
	helloCfg.PacketCount = pktCnt
	helloCfg.EnableUART = false

	helloCtx, cancelHello := context.WithTimeout(ctx, 6*time.Second)
	caps, herr := mc.Hello(helloCtx, helloCfg)
	cancelHello()
	if herr != nil {
		_ = mc.Close()
		closeAll(closers)
		if strings.Contains(strings.ToLower(herr.Error()), "busy") {
			return nil, errors.New("远端探针会话正被另一个桥接连接占用（若本机虚拟 USB 已启动，请切至「本地 USB 探针 / 自动」直接通过虚拟 USB 烧录）")
		}
		return nil, fmt.Errorf("DAP-MUX 握手失败: %w", herr)
	}
	logf("[Flash] 已连接探针 %s (包长=%dB, 流水线=%d)", caps.BoardName, caps.PacketSize, caps.PacketCount)
	return WrapMuxClient(mc, caps, kind, label, closers...), nil
}

func closeAll(closers []io.Closer) {
	for _, c := range closers {
		_ = c.Close()
	}
}

// QueryDAPInfoString queries a string field from DAP_Info (e.g. Vendor, Product, Serial).
func QueryDAPInfoString(ctx context.Context, t Transport, id uint8) (string, error) {
	resp, err := t.ExecDAP(ctx, []byte{CmdInfo, id})
	if err != nil {
		return "", err
	}
	if len(resp) < 2 || resp[0] != CmdInfo {
		return "", fmt.Errorf("unexpected DAP_Info(0x%02x) response", id)
	}
	n := int(resp[1])
	if n == 0 {
		return "", nil
	}
	if 2+n > len(resp) {
		n = len(resp) - 2
	}
	return strings.TrimRight(string(resp[2:2+n]), "\x00"), nil
}

// QueryDAPPacketLimits queries DAP_Info(0xFF PacketSize) and DAP_Info(0xFE PacketCount).
func QueryDAPPacketLimits(ctx context.Context, t Transport) (packetSize int, packetCount int, err error) {
	respSz, err := t.ExecDAP(ctx, []byte{CmdInfo, InfoIDPacketSize})
	if err != nil {
		return 0, 0, err
	}
	if len(respSz) >= 4 && respSz[0] == CmdInfo && respSz[1] == 2 {
		packetSize = int(binary.LittleEndian.Uint16(respSz[2:4]))
	}
	if packetSize < 64 {
		packetSize = 64
	}
	packetCount = 1
	respCnt, err := t.ExecDAP(ctx, []byte{CmdInfo, InfoIDPacketCount})
	if err == nil && len(respCnt) >= 3 && respCnt[0] == CmdInfo && respCnt[1] == 1 && respCnt[2] >= 1 {
		packetCount = int(respCnt[2])
	}
	return packetSize, packetCount, nil
}
