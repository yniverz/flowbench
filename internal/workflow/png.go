package workflow

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
)

var pngSig = []byte("\x89PNG\r\n\x1a\n")

// IsPNG reports whether data starts with the PNG signature.
func IsPNG(data []byte) bool { return bytes.HasPrefix(data, pngSig) }

// PromptFromPNG returns the API-format workflow ComfyUI stores in the "prompt" text chunk of its images.
func PromptFromPNG(data []byte) ([]byte, error) {
	if !IsPNG(data) {
		return nil, errors.New("not a PNG file")
	}
	r := bytes.NewReader(data[len(pngSig):])
	for {
		var hdr struct {
			Len  uint32
			Type [4]byte
		}
		if err := binary.Read(r, binary.BigEndian, &hdr); err != nil {
			break
		}
		if hdr.Len > uint32(r.Len()) {
			break
		}
		chunk := make([]byte, hdr.Len)
		if _, err := io.ReadFull(r, chunk); err != nil {
			break
		}
		_, _ = r.Seek(4, io.SeekCurrent) // CRC
		switch string(hdr.Type[:]) {
		case "tEXt":
			if k, v, ok := bytes.Cut(chunk, []byte{0}); ok && string(k) == "prompt" {
				return v, nil
			}
		case "iTXt":
			// keyword \0 compressionFlag compressionMethod languageTag \0 translatedKeyword \0 text
			k, rest, ok := bytes.Cut(chunk, []byte{0})
			if !ok || string(k) != "prompt" || len(rest) < 2 {
				continue
			}
			compressed := rest[0] == 1
			rest = rest[2:]
			_, rest, _ = bytes.Cut(rest, []byte{0})
			_, text, _ := bytes.Cut(rest, []byte{0})
			if !compressed {
				return text, nil
			}
			zr, err := zlib.NewReader(bytes.NewReader(text))
			if err != nil {
				return nil, err
			}
			return io.ReadAll(io.LimitReader(zr, 32<<20))
		case "IEND":
			return nil, errors.New("PNG has no ComfyUI workflow in it")
		}
	}
	return nil, errors.New("PNG has no ComfyUI workflow in it")
}
