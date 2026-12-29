package main

import (
	"encoding/binary"
	"testing"
)

func webpFile(chunks ...[]byte) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBP")
	for _, chunk := range chunks {
		b = append(b, chunk...)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

// webpFrame is the header of a lossless frame, which is all that a size needs.
func webpFrame(w, h int) []byte {
	b := append([]byte("VP8L\x05\x00\x00\x00\x2f"), 0, 0, 0, 0, 0) // the last byte pads the chunk
	binary.LittleEndian.PutUint32(b[9:], uint32(w-1)|uint32(h-1)<<14)
	return b
}

func webpCanvas(w, h byte) []byte {
	return append([]byte("VP8X\x0a\x00\x00\x00"), 0, 0, 0, 0, w-1, 0, 0, h-1, 0, 0)
}

func TestPhotoIsMeasuredBeforeItIsDecoded(t *testing.T) {
	most := photoLimits{bytes: 4096, edge: 20, pixels: 200}
	for _, c := range []struct {
		name string
		data []byte
		kind string
		err  error
	}{
		{"png", fixturePNG(t, 4, 4), "image/png", nil},
		{"long edge", fixturePNG(t, 21, 1), "", errPhotoLimit},
		{"many pixels", fixturePNG(t, 20, 20), "", errPhotoLimit},
		{"many bytes", make([]byte, 4097), "", errPhotoLimit},
		{"webp", webpFile(webpFrame(4, 4)), "image/webp", nil},
		{"large webp", webpFile(webpFrame(100, 100)), "", errPhotoLimit},
		{"extended webp", webpFile(webpCanvas(4, 4), webpFrame(4, 4)), "image/webp", nil},
		{"frame over its canvas", webpFile(webpCanvas(4, 4), webpFrame(100, 100)), "", errPhotoLimit},
		{"canvas without a frame", webpFile(webpCanvas(4, 4)), "", errPhotoFormat},
		{"broken png", []byte("\x89PNG\r\n\x1a\n rest"), "", errPhotoFormat},
		{"text", []byte("test image"), "", errPhotoFormat},
	} {
		if kind, err := checkPhoto(c.data, most); kind != c.kind || err != c.err {
			t.Errorf("%s: got %q, %v", c.name, kind, err)
		}
	}
}
