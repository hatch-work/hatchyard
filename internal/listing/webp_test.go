package listing

import (
	"encoding/binary"
	"strings"
	"testing"
)

// riff wraps one chunk in a RIFF/WEBP container with a correct size.
func riff(fourcc string, body []byte) []byte {
	chunk := append([]byte(fourcc), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(chunk[4:], uint32(len(body)))
	chunk = append(chunk, body...)
	out := append([]byte("RIFF"), 0, 0, 0, 0)
	out = append(out, "WEBP"...)
	out = append(out, chunk...)
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out
}

func le24bytes(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }

func webpVP8X(w, h int) []byte {
	body := []byte{0, 0, 0, 0}
	body = append(body, le24bytes(w-1)...)
	body = append(body, le24bytes(h-1)...)
	return riff("VP8X", body)
}

func webpVP8(w, h int) []byte {
	body := []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 0, 0, 0, 0}
	binary.LittleEndian.PutUint16(body[6:], uint16(w))
	binary.LittleEndian.PutUint16(body[8:], uint16(h))
	return riff("VP8 ", body)
}

func webpVP8L(w, h int) []byte {
	body := []byte{0x2f, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(body[1:], uint32(w-1)|uint32(h-1)<<14)
	return riff("VP8L", body)
}

func TestWebPSize(t *testing.T) {
	for name, c := range map[string]struct {
		data []byte
		w, h int
	}{
		"vp8x": {webpVP8X(1280, 800), 1280, 800},
		"vp8":  {webpVP8(1280, 800), 1280, 800},
		"vp8l": {webpVP8L(1280, 800), 1280, 800},
	} {
		w, h, err := webpSize(c.data)
		if err != nil || w != c.w || h != c.h {
			t.Errorf("%s: %dx%d %v", name, w, h, err)
		}
		if err := checkRaster("a.webp", c.data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWebPRefused(t *testing.T) {
	huge := webpVP8X(16384, 16384)
	truncated := webpVP8X(800, 500)
	truncated = truncated[:len(truncated)-3]
	badSize := webpVP8X(800, 500)
	binary.LittleEndian.PutUint32(badSize[4:], 1<<20)
	unknown := riff("ALPH", make([]byte, 10))
	shortVP8 := riff("VP8 ", []byte{0, 0, 0, 0x9d, 0x01})
	wrongStart := webpVP8(100, 100)
	wrongStart[23] = 0
	zero := webpVP8(0, 100)
	for name, data := range map[string][]byte{
		"declared-huge VP8X":     huge,
		"huge VP8":               webpVP8(5000, 10),
		"huge VP8L":              webpVP8L(10, 5000),
		"truncated":              truncated,
		"riff size not the file": badSize,
		"unknown first chunk":    unknown,
		"short VP8":              shortVP8,
		"VP8 without start code": wrongStart,
		"zero width":             zero,
		"not riff":               []byte("RIFF....AVI "),
		"empty":                  nil,
	} {
		if err := checkRaster("a.webp", data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := checkRaster("a.webp", huge); err == nil || !strings.Contains(err.Error(), "16384x16384") {
		t.Errorf("huge: %v", err)
	}
}
