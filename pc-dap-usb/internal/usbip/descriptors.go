package usbip

import (
	"encoding/binary"
	"unicode/utf16"
)

const (
	USBVendorID  uint16 = 0x0D28 // ARM DAPLink VID
	USBProductID uint16 = 0x0204 // ARM DAPLink PID

	VendorReqMSOS20 uint8 = 0x01

	EpDapOut    uint8 = 0x01
	EpDapIn     uint8 = 0x81
	EpCdcNotif  uint8 = 0x82
	EpCdcOut    uint8 = 0x03
	EpCdcIn     uint8 = 0x83
)

// USBMode selects the virtualized CMSIS-DAP interface transport.
type USBMode string

const (
	ModeWinUSB USBMode = "winusb" // CMSIS-DAP v2 (Vendor Bulk + MS OS 2.0 WinUSB, High-Speed 512B)
	ModeHID    USBMode = "hid"    // CMSIS-DAP v1 (HID Interrupt, Full-Speed 64B fallback)
)

// DeviceProfile bundles all static USB descriptors for the chosen mode and interface set.
type DeviceProfile struct {
	Mode             USBMode
	WithCDC          bool
	Speed            uint32
	DapPacketSize    uint16
	DapPacketCount   uint8
	Summary          DeviceSummary
	DeviceDesc       []byte
	QualifierDesc    []byte
	ConfigDesc       []byte
	BOSDesc          []byte
	MSOS20Desc       []byte
	HIDReportDesc    []byte
	Strings          map[uint8][]byte
}

func BuildDeviceProfile(mode USBMode, withCDC bool, serial string) *DeviceProfile {
	if serial == "" {
		serial = "ESP32S3-NET-0001"
	}
	if mode != ModeHID {
		mode = ModeWinUSB
	}

	p := &DeviceProfile{
		Mode:    mode,
		WithCDC: withCDC,
		Strings: make(map[uint8][]byte),
	}

	// String descriptor 0: Supported language ID (English US 0x0409)
	p.Strings[0] = []byte{0x04, 0x03, 0x09, 0x04}
	p.Strings[1] = makeUSBString("ARM")
	p.Strings[2] = makeUSBString("DAPLink CMSIS-DAP (NET)")
	p.Strings[3] = makeUSBString(serial)
	if mode == ModeWinUSB {
		p.Strings[4] = makeUSBString("CMSIS-DAP v2 (NET)")
	} else {
		p.Strings[4] = makeUSBString("CMSIS-DAP v1 (NET)")
	}
	p.Strings[5] = makeUSBString("DAPLink CDC Serial (NET)")

	var bcdUSB uint16
	var bulkMPS uint16
	var devClass, devSubClass, devProto uint8
	if withCDC {
		devClass, devSubClass, devProto = 0xEF, 0x02, 0x01 // Composite IAD
	}

	if mode == ModeWinUSB {
		p.Speed = SpeedHigh
		p.DapPacketSize = 512
		p.DapPacketCount = 8
		bcdUSB = 0x0210
		bulkMPS = 512
	} else {
		p.Speed = SpeedFull
		p.DapPacketSize = 64
		p.DapPacketCount = 1
		bcdUSB = 0x0200
		bulkMPS = 64
	}

	p.DeviceDesc = []byte{
		18,                        // bLength
		0x01,                      // bDescriptorType = DEVICE
		byte(bcdUSB), byte(bcdUSB >> 8),
		devClass,
		devSubClass,
		devProto,
		64,                        // bMaxPacketSize0
		byte(USBVendorID & 0xFF), byte(USBVendorID >> 8),
		byte(USBProductID & 0xFF), byte(USBProductID >> 8),
		0x01, 0x01,                // bcdDevice 1.01
		1,                         // iManufacturer
		2,                         // iProduct
		3,                         // iSerialNumber
		1,                         // bNumConfigurations
	}

	p.QualifierDesc = []byte{
		10,   // bLength
		0x06, // DEVICE_QUALIFIER
		byte(bcdUSB), byte(bcdUSB >> 8),
		devClass,
		devSubClass,
		devProto,
		64, // bMaxPacketSize0
		1,  // bNumConfigurations
		0,  // bReserved
	}

	// Build configuration descriptor body
	var body []byte
	var itfs []InterfaceSummary

	if mode == ModeWinUSB {
		// Interface 0: CMSIS-DAP v2 (Vendor-specific Bulk OUT 0x01 + Bulk IN 0x81)
		itfs = append(itfs, InterfaceSummary{Class: 0xFF, SubClass: 0x00, Protocol: 0x00})
		body = append(body,
			9, 0x04, 0, 0, 2, 0xFF, 0x00, 0x00, 4, // Interface 0, 2 EPs, iInterface=4
			7, 0x05, EpDapOut, 0x02, byte(bulkMPS), byte(bulkMPS >> 8), 0, // Bulk OUT
			7, 0x05, EpDapIn, 0x02, byte(bulkMPS), byte(bulkMPS >> 8), 0,  // Bulk IN
		)
	} else {
		// Interface 0: CMSIS-DAP v1 (HID Interrupt IN 0x81 + OUT 0x01, 64B)
		p.HIDReportDesc = buildCMSISDAv1HIDReportDesc(64)
		rlen := uint16(len(p.HIDReportDesc))
		itfs = append(itfs, InterfaceSummary{Class: 0x03, SubClass: 0x00, Protocol: 0x00})
		body = append(body,
			9, 0x04, 0, 0, 2, 0x03, 0x00, 0x00, 4, // Interface 0 (HID)
			9, 0x21, 0x11, 0x01, 0x00, 1, 0x22, byte(rlen), byte(rlen >> 8), // HID desc
			7, 0x05, EpDapIn, 0x03, 64, 0, 1,  // Interrupt IN 64B, 1ms
			7, 0x05, EpDapOut, 0x03, 64, 0, 1, // Interrupt OUT 64B, 1ms
		)
	}

	if withCDC {
		// IAD + Interface 1 (CDC Comm) + Interface 2 (CDC Data)
		itfs = append(itfs,
			InterfaceSummary{Class: 0x02, SubClass: 0x02, Protocol: 0x00},
			InterfaceSummary{Class: 0x0A, SubClass: 0x00, Protocol: 0x00},
		)
		notifInterval := byte(16)
		if p.Speed == SpeedHigh {
			notifInterval = 8
		}
		body = append(body,
			// IAD: firstInterface=1, count=2, CDC ACM
			8, 0x0B, 1, 2, 0x02, 0x02, 0x00, 5,
			// Interface 1: CDC Control
			9, 0x04, 1, 0, 1, 0x02, 0x02, 0x00, 5,
			// CDC Header Functional Descriptor
			5, 0x24, 0x00, 0x10, 0x01,
			// CDC Call Management Functional Descriptor
			5, 0x24, 0x01, 0x00, 2,
			// CDC ACM Functional Descriptor (supports Set_Line_Coding, Set_Control_Line_State)
			4, 0x24, 0x02, 0x02,
			// CDC Union Functional Descriptor (master=1, slave=2)
			5, 0x24, 0x06, 1, 2,
			// Notification EP 0x82 (Interrupt IN)
			7, 0x05, EpCdcNotif, 0x03, 16, 0, notifInterval,
			// Interface 2: CDC Data
			9, 0x04, 2, 0, 2, 0x0A, 0x00, 0x00, 0,
			7, 0x05, EpCdcOut, 0x02, byte(bulkMPS), byte(bulkMPS >> 8), 0,
			7, 0x05, EpCdcIn, 0x02, byte(bulkMPS), byte(bulkMPS >> 8), 0,
		)
	}

	totalLen := uint16(9 + len(body))
	cfg := make([]byte, 0, totalLen)
	cfg = append(cfg,
		9, 0x02,
		byte(totalLen), byte(totalLen >> 8),
		byte(len(itfs)), // bNumInterfaces
		1,               // bConfigurationValue
		0,               // iConfiguration
		0x80,            // bmAttributes (bus-powered)
		50,              // bMaxPower (100mA)
	)
	cfg = append(cfg, body...)
	p.ConfigDesc = cfg

	if mode == ModeWinUSB {
		p.MSOS20Desc = buildMSOS20DescriptorSet(withCDC)
		p.BOSDesc = buildBOSDescriptor(uint16(len(p.MSOS20Desc)), VendorReqMSOS20)
	}

	p.Summary = DeviceSummary{
		Path:               "/sys/devices/virtual/usbip-daplink/1-1",
		BusID:              "1-1",
		BusNum:             1,
		DevNum:             1,
		Speed:              p.Speed,
		IDVendor:           USBVendorID,
		IDProduct:          USBProductID,
		BcdDevice:          0x0101,
		DeviceClass:        devClass,
		DeviceSubClass:     devSubClass,
		DeviceProtocol:     devProto,
		ConfigurationValue: 1,
		NumConfigurations:  1,
		Interfaces:         itfs,
	}
	return p
}

func makeUSBString(s string) []byte {
	u := utf16.Encode([]rune(s))
	buf := make([]byte, 2+len(u)*2)
	buf[0] = byte(len(buf))
	buf[1] = 0x03
	for i, c := range u {
		binary.LittleEndian.PutUint16(buf[2+i*2:], c)
	}
	return buf
}

func encodeUTF16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	buf := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	return buf
}

func buildBOSDescriptor(msos20Len uint16, vendorCode uint8) []byte {
	// BOS header (5B) + MS OS 2.0 Platform Capability Descriptor (28B) = 33B
	return []byte{
		0x05, 0x0F, 33, 0x00, 0x01,
		// Platform capability descriptor (28 bytes)
		28, 0x10, 0x05, 0x00,
		// MS OS 2.0 Platform Capability UUID: {D8DD60DF-4589-4CC7-9CD2-659D9E648A9F}
		0xDF, 0x60, 0xDD, 0xD8, 0x89, 0x45, 0xC7, 0x4C,
		0x9C, 0xD2, 0x65, 0x9D, 0x9E, 0x64, 0x8A, 0x9F,
		0x00, 0x00, 0x03, 0x06, // dwWindowsVersion = Windows 8.1+ (0x06030000)
		byte(msos20Len), byte(msos20Len >> 8),
		vendorCode,
		0x00, // bAltEnumCode
	}
}

func buildMSOS20DescriptorSet(composite bool) []byte {
	// Compatible ID Descriptor (20 bytes): "WINUSB"
	compat := []byte{
		0x14, 0x00, 0x03, 0x00,
		'W', 'I', 'N', 'U', 'S', 'B', 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0,
	}

	// Registry Property Descriptor: DeviceInterfaceGUIDs = "{CDB3B5AD-293B-4663-AA36-1AAE46463776}"
	propName := encodeUTF16LE("DeviceInterfaceGUIDs\x00")
	propVal := encodeUTF16LE("{CDB3B5AD-293B-4663-AA36-1AAE46463776}\x00\x00")
	regLen := uint16(10 + len(propName) + len(propVal))
	reg := make([]byte, 0, regLen)
	reg = append(reg,
		byte(regLen), byte(regLen >> 8),
		0x04, 0x00, // MS_OS_20_FEATURE_REG_PROPERTY
		0x07, 0x00, // REG_MULTI_SZ
		byte(len(propName)), byte(len(propName) >> 8),
	)
	reg = append(reg, propName...)
	reg = append(reg, byte(len(propVal)), byte(len(propVal) >> 8))
	reg = append(reg, propVal...)

	features := append(compat, reg...)

	if !composite {
		// Non-composite single-interface device: Set Header + features directly.
		totalLen := uint16(10 + len(features))
		out := make([]byte, 0, totalLen)
		out = append(out,
			0x0A, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x03, 0x06,
			byte(totalLen), byte(totalLen >> 8),
		)
		return append(out, features...)
	}

	// Composite device: Set Header -> Config Subset -> Function Subset(interface 0) -> features.
	funcLen := uint16(8 + len(features))
	cfgLen := uint16(8 + funcLen)
	totalLen := uint16(10 + cfgLen)
	out := make([]byte, 0, totalLen)
	out = append(out,
		0x0A, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x03, 0x06,
		byte(totalLen), byte(totalLen >> 8),
		// Config subset header (bConfigurationValue = 0 per MS OS 2.0 spec index)
		0x08, 0x00, 0x01, 0x00, 0x00, 0x00,
		byte(cfgLen), byte(cfgLen >> 8),
		// Function subset header (bFirstInterface = 0 for CMSIS-DAP v2)
		0x08, 0x00, 0x02, 0x00, 0x00, 0x00,
		byte(funcLen), byte(funcLen >> 8),
	)
	return append(out, features...)
}

func buildCMSISDAv1HIDReportDesc(reportSize uint8) []byte {
	return []byte{
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x09, 0x01,       // Usage (0x01)
		0xA1, 0x01,       // Collection (Application)
		0x15, 0x00,       //   Logical Minimum (0)
		0x26, 0xFF, 0x00, //   Logical Maximum (255)
		0x75, 0x08,       //   Report Size (8)
		0x95, reportSize, //   Report Count (64)
		0x09, 0x01,       //   Usage (0x01)
		0x81, 0x02,       //   Input (Data,Var,Abs)
		0x95, reportSize, //   Report Count (64)
		0x09, 0x01,       //   Usage (0x01)
		0x91, 0x02,       //   Output (Data,Var,Abs)
		0x95, 0x01,       //   Report Count (1)
		0x09, 0x01,       //   Usage (0x01)
		0xB1, 0x02,       //   Feature (Data,Var,Abs)
		0xC0,             // End Collection
	}
}
