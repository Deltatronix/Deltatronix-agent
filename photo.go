package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"

	"golang.org/x/image/webp"
)

// photoLimits bounds a photo before anything decodes it.
type photoLimits struct{ bytes, edge, pixels int }

var (
	// The limits of the Backend for a leased photo (compute-lease-wire.ts).
	leasedPhoto = photoLimits{bytes: 7 << 20, edge: 8192, pixels: 32_000_000}
	// An older installation accepts uploads up to 25 MiB and checks less.
	legacyPhoto = photoLimits{bytes: 25 << 20, edge: 16384, pixels: 64_000_000}
)

// maxModelImage bounds the image handed to the local model. A WebP photo grows
// when it becomes the PNG that Ollama needs.
const maxModelImage = 96 << 20

// Home shows these as they are.
var (
	errPhotoFormat = errors.New("VISION_IMAGE_INVALID: the photo is not a readable PNG, JPEG or WebP image")
	errPhotoLimit  = errors.New("VISION_IMAGE_LIMIT: the photo is too large for local detection")
	errPhotoRead   = errors.New("VISION_IMAGE_UNAVAILABLE: the photo could not be downloaded")
)

// checkPhoto reads only the header, and returns the type of the bytes.
func checkPhoto(b []byte, most photoLimits) (string, error) {
	if len(b) > most.bytes {
		return "", errPhotoLimit
	}
	var size image.Config
	var err error
	kind := http.DetectContentType(b)
	switch kind {
	case "image/png":
		size, err = png.DecodeConfig(bytes.NewReader(b))
	case "image/jpeg":
		size, err = jpeg.DecodeConfig(bytes.NewReader(b))
	case "image/webp":
		size, err = webpSize(b)
	default:
		err = errPhotoFormat
	}
	if err != nil || size.Width < 1 || size.Height < 1 {
		return "", errPhotoFormat
	}
	if size.Width > most.edge || size.Height > most.edge || size.Width*size.Height > most.pixels {
		return "", errPhotoLimit
	}
	return kind, nil
}

// webpSize covers the frame that is decoded. An extended file also names a
// canvas, and its frame can be larger than that.
func webpSize(b []byte) (image.Config, error) {
	size, err := webp.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return size, err
	}
	for at := 12; at+8 <= len(b); {
		n := int(binary.LittleEndian.Uint32(b[at+4:]))
		if n < 0 || n > len(b)-at-8 {
			break
		}
		end := at + 8 + n
		if kind := string(b[at : at+4]); kind == "VP8 " || kind == "VP8L" {
			frame := append([]byte("RIFF\x00\x00\x00\x00WEBP"), b[at:end]...)
			frame = append(frame, make([]byte, n&1)...)
			binary.LittleEndian.PutUint32(frame[4:], uint32(len(frame)-8))
			inner, err := webp.DecodeConfig(bytes.NewReader(frame))
			size.Width, size.Height = max(size.Width, inner.Width), max(size.Height, inner.Height)
			return size, err
		}
		at = end + n&1
	}
	return size, errPhotoFormat
}
