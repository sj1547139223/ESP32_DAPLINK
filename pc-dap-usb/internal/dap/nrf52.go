package dap

import "context"

// Nordic CTRL-AP (AP #1). It stays reachable while APPROTECT blocks the AHB-AP.
const (
	NRFCtrlAP             uint8  = 1
	NRFCtrlAPReset        uint8  = 0x00
	NRFCtrlAPEraseAll     uint8  = 0x04
	NRFCtrlAPEraseStatus  uint8  = 0x08
	NRFCtrlAPProtStatus   uint8  = 0x0C // 1 = debug access open
	NRFCtrlAPIDR          uint8  = 0xFC
	NRF52CtrlAPIDR        uint32 = 0x02880000
	NRF52FICRVariantAddr  uint32 = 0x10000104
	NRF52FICRPartAddr     uint32 = 0x10000100
	NRF52UICRAPProtect    uint32 = 0x10001208
	NRF52APProtHwDisabled uint32 = 0x5A
)

// NRF52CtrlAPStatus reports whether an nRF52 CTRL-AP is present and, if so, whether
// APPROTECT currently blocks memory access.
func (c *Client) NRF52CtrlAPStatus(ctx context.Context) (present, locked bool, err error) {
	c.ClearStickyErrors(ctx)
	idr, err := c.ReadAP(ctx, NRFCtrlAP, NRFCtrlAPIDR)
	if err != nil {
		c.ClearStickyErrors(ctx)
		return false, false, err
	}
	if idr != NRF52CtrlAPIDR {
		return false, false, nil
	}
	st, err := c.ReadAP(ctx, NRFCtrlAP, NRFCtrlAPProtStatus)
	if err != nil {
		c.ClearStickyErrors(ctx)
		return true, false, err
	}
	return true, st&1 == 0, nil
}

// NRF52NeedsHwDisable reports whether this silicon revision has the hardened APPROTECT,
// where an erased UICR.APPROTECT (0xFF) means "locked" and 0x5A is needed to stay open.
// On older revisions 0x5A would lock the chip, so unknown parts report false.
func NRF52NeedsHwDisable(part, variant uint32) bool {
	firstHardened := map[uint32]byte{
		0x52805: 'B', 0x52810: 'E', 0x52811: 'B', 0x52820: 'D',
		0x52832: 'G', 0x52833: 'B', 0x52840: 'F',
	}
	first, ok := firstHardened[part]
	if !ok {
		return false
	}
	// VARIANT is ASCII such as "AAF0"; the third character is the hardware revision.
	rev := byte(variant >> 8)
	return rev >= first && rev <= 'Z'
}
