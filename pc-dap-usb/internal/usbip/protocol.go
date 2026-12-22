package usbip

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	Version = 0x0111

	OpReqDevlist uint16 = 0x8005
	OpRepDevlist uint16 = 0x0005
	OpReqImport  uint16 = 0x8003
	OpRepImport  uint16 = 0x0003

	CmdSubmit uint32 = 0x00000001
	CmdUnlink uint32 = 0x00000002
	RetSubmit uint32 = 0x00000003
	RetUnlink uint32 = 0x00000004

	DirOut uint32 = 0
	DirIn  uint32 = 1

	SpeedFull uint32 = 2
	SpeedHigh uint32 = 3

	// Linux errno values expected by USB/IP clients (including usbip-win2).
	StatusOK         int32 = 0
	StatusEPIPE      int32 = -32
	StatusEPROTO     int32 = -71
	StatusECONNRESET int32 = -104
	StatusETIMEDOUT  int32 = -110
)

type InterfaceSummary struct {
	Class    uint8
	SubClass uint8
	Protocol uint8
}

type DeviceSummary struct {
	Path                string
	BusID               string
	BusNum              uint32
	DevNum              uint32
	Speed               uint32
	IDVendor            uint16
	IDProduct           uint16
	BcdDevice           uint16
	DeviceClass         uint8
	DeviceSubClass      uint8
	DeviceProtocol      uint8
	ConfigurationValue  uint8
	NumConfigurations   uint8
	Interfaces          []InterfaceSummary
}

func (d DeviceSummary) encodeDeviceEntry() []byte {
	buf := make([]byte, 312)
	copy(buf[0:256], []byte(d.Path))
	copy(buf[256:288], []byte(d.BusID))
	binary.BigEndian.PutUint32(buf[288:292], d.BusNum)
	binary.BigEndian.PutUint32(buf[292:296], d.DevNum)
	binary.BigEndian.PutUint32(buf[296:300], d.Speed)
	binary.BigEndian.PutUint16(buf[300:302], d.IDVendor)
	binary.BigEndian.PutUint16(buf[302:304], d.IDProduct)
	binary.BigEndian.PutUint16(buf[304:306], d.BcdDevice)
	buf[306] = d.DeviceClass
	buf[307] = d.DeviceSubClass
	buf[308] = d.DeviceProtocol
	buf[309] = d.ConfigurationValue
	buf[310] = d.NumConfigurations
	buf[311] = uint8(len(d.Interfaces))
	return buf
}

func writeOpRepDevlist(w io.Writer, devs []DeviceSummary) error {
	var hdr [12]byte
	binary.BigEndian.PutUint16(hdr[0:2], Version)
	binary.BigEndian.PutUint16(hdr[2:4], OpRepDevlist)
	binary.BigEndian.PutUint32(hdr[4:8], 0) // status OK
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(devs)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	for _, dev := range devs {
		if _, err := w.Write(dev.encodeDeviceEntry()); err != nil {
			return err
		}
		for _, itf := range dev.Interfaces {
			if _, err := w.Write([]byte{itf.Class, itf.SubClass, itf.Protocol, 0}); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeOpRepImport(w io.Writer, status uint32, dev *DeviceSummary) error {
	var hdr [8]byte
	binary.BigEndian.PutUint16(hdr[0:2], Version)
	binary.BigEndian.PutUint16(hdr[2:4], OpRepImport)
	binary.BigEndian.PutUint32(hdr[4:8], status)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if status == 0 && dev != nil {
		_, err := w.Write(dev.encodeDeviceEntry())
		return err
	}
	return nil
}

type URBHeader struct {
	Command   uint32
	SeqNum    uint32
	DevID     uint32
	Direction uint32
	Endpoint  uint32

	// CMD_SUBMIT fields
	TransferFlags        uint32
	TransferBufferLength uint32
	StartFrame           uint32
	NumberOfPackets      uint32
	Interval             uint32
	Setup                [8]byte

	// CMD_UNLINK field
	UnlinkSeqNum uint32
}

func readURBHeader(r io.Reader) (URBHeader, error) {
	var raw [48]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return URBHeader{}, err
	}
	h := URBHeader{
		Command:   binary.BigEndian.Uint32(raw[0:4]),
		SeqNum:    binary.BigEndian.Uint32(raw[4:8]),
		DevID:     binary.BigEndian.Uint32(raw[8:12]),
		Direction: binary.BigEndian.Uint32(raw[12:16]),
		Endpoint:  binary.BigEndian.Uint32(raw[16:20]),
	}
	switch h.Command {
	case CmdSubmit:
		h.TransferFlags = binary.BigEndian.Uint32(raw[20:24])
		h.TransferBufferLength = binary.BigEndian.Uint32(raw[24:28])
		h.StartFrame = binary.BigEndian.Uint32(raw[28:32])
		h.NumberOfPackets = binary.BigEndian.Uint32(raw[32:36])
		h.Interval = binary.BigEndian.Uint32(raw[36:40])
		copy(h.Setup[:], raw[40:48])
	case CmdUnlink:
		h.UnlinkSeqNum = binary.BigEndian.Uint32(raw[20:24])
	default:
		return h, fmt.Errorf("unknown USB/IP command 0x%08x", h.Command)
	}
	return h, nil
}

func encodeRetSubmit(seqNum uint32, status int32, actualLen uint32, inData []byte) []byte {
	payloadLen := 0
	if len(inData) > 0 {
		payloadLen = len(inData)
	}
	buf := make([]byte, 48+payloadLen)
	binary.BigEndian.PutUint32(buf[0:4], RetSubmit)
	binary.BigEndian.PutUint32(buf[4:8], seqNum)
	// devid=0, direction=0, ep=0 per Linux usbip stub convention
	binary.BigEndian.PutUint32(buf[20:24], uint32(status))
	binary.BigEndian.PutUint32(buf[24:28], actualLen)
	if payloadLen > 0 {
		copy(buf[48:], inData)
	}
	return buf
}

func encodeRetUnlink(seqNum uint32, status int32) []byte {
	buf := make([]byte, 48)
	binary.BigEndian.PutUint32(buf[0:4], RetUnlink)
	binary.BigEndian.PutUint32(buf[4:8], seqNum)
	binary.BigEndian.PutUint32(buf[20:24], uint32(status))
	return buf
}
