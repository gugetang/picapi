package main

import (
	"encoding/binary"
	"io"
)

// webpSize reads dimensions from a WebP header (VP8X / VP8L / VP8).
func webpSize(r io.Reader) (int, int, bool) {
	buf := make([]byte, 30)
	n, _ := io.ReadFull(r, buf)
	if n < 21 || string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(buf[12:16]) {
	case "VP8X":
		if n < 30 {
			return 0, 0, false
		}
		w := int(buf[24]) | int(buf[25])<<8 | int(buf[26])<<16
		h := int(buf[27]) | int(buf[28])<<8 | int(buf[29])<<16
		return w + 1, h + 1, true
	case "VP8L":
		if n < 25 || buf[20] != 0x2f {
			return 0, 0, false
		}
		b := binary.LittleEndian.Uint32(buf[21:25])
		return int(b&0x3fff) + 1, int((b>>14)&0x3fff) + 1, true
	case "VP8 ":
		if n < 30 || buf[23] != 0x9d || buf[24] != 0x01 || buf[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(buf[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(buf[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	}
	return 0, 0, false
}
