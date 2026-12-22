package imgup

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// original returns the upload with its exact pixels, keeping only the data needed to show it.
func (s *source) original() (output, error) {
	o := output{name: originalName, kind: s.kind, w: s.width, h: s.height}
	if s.orientation >= 5 {
		o.w, o.h = o.h, o.w
	}
	// Rotation is the one EXIF value that must survive.
	var exif []byte
	if s.orientation != 1 {
		exif = append([]byte("MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00"), byte(s.orientation), 0, 0, 0, 0, 0, 0)
	}
	switch s.kind {
	case kindJPEG:
		o.data = cleanJPEG(s.data, exif)
	case kindPNG:
		o.data = cleanPNG(s.data, exif)
	case kindWebP:
		o.data = cleanWebP(s.data, exif)
	}
	if o.data == nil {
		return o, ErrCorrupt
	}
	return o, nil
}

// cleanJPEG copies the listed segments and stops at the end marker, where some phones append videos.
func cleanJPEG(data, exif []byte) []byte {
	out := append(make([]byte, 0, len(data)), 0xff, 0xd8)
	exifDone := exif == nil
	for i := 2; i+1 < len(data); {
		marker := data[i+1]
		if data[i] != 0xff || marker == 0xff || marker == 0 || marker >= 0xd0 && marker <= 0xd7 {
			i++ // padding or stray bytes, which decoders skip too
			continue
		}
		if marker == 0xd9 {
			return append(out, 0xff, 0xd9)
		}
		if i+4 > len(data) {
			return nil
		}
		end := i + 2 + int(binary.BigEndian.Uint16(data[i+2:]))
		if end < i+4 || end > len(data) {
			return nil
		}
		body := data[i+4 : end]
		if marker != 0xe0 && !exifDone {
			out = append(out, jpegSegment(0xe1, []byte(exifMagic), exif)...)
			exifDone = true
		}
		switch {
		case marker == 0xe0 && len(body) >= 14 && bytes.HasPrefix(body, []byte("JFIF\x00")):
			// The last two bytes are the size of an embedded thumbnail, which is left out.
			out = append(out, jpegSegment(0xe0, body[:12], []byte{0, 0})...)
		case marker >= 0xc0 && marker <= 0xcf, marker == 0xdb, marker == 0xdd, marker == 0xda,
			marker == 0xe2 && bytes.HasPrefix(body, []byte(iccPrefix)),
			marker == 0xee && bytes.HasPrefix(body, []byte("Adobe")):
			out = append(out, data[i:end]...)
		}
		i = end
		if marker == 0xda {
			// Image data runs until a marker other than a restart.
			for i+1 < len(data) && (data[i] != 0xff || data[i+1] == 0 || data[i+1] >= 0xd0 && data[i+1] <= 0xd7) {
				i++
			}
			out = append(out, data[end:i]...)
		}
	}
	return nil
}

var pngKeep = []string{"IHDR", "PLTE", "tRNS", "cHRM", "gAMA", "iCCP", "sBIT", "sRGB", "cICP", "bKGD", "pHYs", "IDAT", "IEND"}

func cleanPNG(data, exif []byte) []byte {
	out := append(make([]byte, 0, len(data)), pngMagic...)
	for i := len(pngMagic); i+12 <= len(data); {
		n := int64(binary.BigEndian.Uint32(data[i:]))
		if n > int64(len(data)-i-12) {
			return nil
		}
		end, name := i+12+int(n), string(data[i+4:i+8])
		if slices.Contains(pngKeep, name) {
			out = append(out, data[i:end]...)
		}
		if name == "IHDR" && exif != nil {
			out = append(out, pngChunk("eXIf", exif)...)
		}
		if name == "IEND" {
			return out
		}
		i = end
	}
	return nil
}

var webpKeep = []string{"VP8X", "ICCP", "ALPH", "VP8 ", "VP8L"}

func cleanWebP(data, exif []byte) []byte {
	const exifFlag, xmpFlag = 1 << 3, 1 << 2
	out := append(make([]byte, 0, len(data)), "RIFF\x00\x00\x00\x00WEBP"...)
	chunk := func(name string, body []byte) {
		out = binary.LittleEndian.AppendUint32(append(out, name...), uint32(len(body)))
		out = append(out, body...)
		if len(body)%2 == 1 {
			out = append(out, 0)
		}
	}
	extended := false
	for i := 12; i+8 <= len(data); {
		n := int64(binary.LittleEndian.Uint32(data[i+4:]))
		if n > int64(len(data)-i-8) {
			break
		}
		name, body := string(data[i:i+4]), data[i+8:][:n]
		if name == "VP8X" && n > 0 {
			extended = true
			body = slices.Clone(body)
			body[0] &^= exifFlag | xmpFlag
			if exif != nil {
				body[0] |= exifFlag
			}
		}
		if slices.Contains(webpKeep, name) {
			chunk(name, body)
		}
		i += 8 + int(n+n%2)
	}
	if exif != nil && extended {
		chunk("EXIF", exif)
	}
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out
}
