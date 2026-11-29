package main

import (
	"bytes"
	"encoding/binary"
)

// These are independently observed BMW read operations. Dynamic DID F301
// points at a bounded memory window; it does not program ECU memory.
func checkBMWReadOperation(b []byte) error {
	u := b[8:]
	// The unchanged bootmod3 agent sends this exact gateway setup before its
	// DME identification sequence. Forward it instead of fabricating a local
	// refusal, but keep every other BDC routine unavailable.
	if b[7] == 0x40 && bytes.Equal(u, []byte{0x31, 1, 0x10, 1, 0x0a, 0x0a, 0x43}) {
		return nil
	}
	if u[0] == 0x2c && isDynamicDIDByIdentifier(u) {
		return nil
	}
	if b[7] != 0x12 {
		return requestDenied{0x31}
	}
	switch u[0] {
	case 0x2c:
		if bytes.Equal(u, []byte{0x2c, 3, 0xf3, 1}) {
			return nil
		}
		if len(u) != 11 || !bytes.Equal(u[:5], []byte{0x2c, 2, 0xf3, 1, 0x24}) || u[9] != 0 || u[10] != 0xff {
			return requestDenied{0x31}
		}
		switch binary.BigEndian.Uint32(u[5:9]) {
		case 0x807ffe50, 0x0977fe4c, 0x801ffdac, 0x8005fe1e:
			return nil
		}
	case 0x31:
		// readSWEDevelopmentInfo: one complete BTLD/SWFL SGBM descriptor.
		// Other routines, including erase/programming and gateway controls, remain
		// unavailable. No success reply is generated locally.
		if len(u) == 12 && bytes.Equal(u[:4], []byte{0x31, 1, 2, 5}) && (u[4] == 6 || u[4] == 8) && binary.BigEndian.Uint32(u[5:9]) != 0 {
			return nil
		}
	}
	return requestDenied{0x31}
}

// BimmerLink live data builds volatile dynamic DIDs (F300-F3FF) from ordinary
// readable DIDs, then reads them with 0x22. Clearing one DID or defining it by
// source identifier changes no stored ECU data; definitions are lost on the
// next session change or ECU sleep. Define-by-memory-address (0x02) and
// clear-all remain limited to the observed BM3 forms above.
func isDynamicDIDByIdentifier(u []byte) bool {
	if len(u) < 4 || u[2] != 0xf3 {
		return false
	}
	switch u[1] {
	case 3: // clearDynamicallyDefinedDataIdentifier for one DID
		return len(u) == 4
	case 1: // defineByIdentifier: sourceDID(2) position(1) size(1), repeated
		n := len(u) - 4
		if n < 4 || n%4 != 0 || n/4 > 64 {
			return false
		}
		for i := 4; i < len(u); i += 4 {
			src := binary.BigEndian.Uint16(u[i:])
			if src>>8 == 0xf3 || u[i+2] == 0 || u[i+3] == 0 {
				return false // no nesting, positions are 1-based, sizes non-zero
			}
		}
		return true
	}
	return false
}
