package imgup

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	"image/png"
	"io"
	"math"

	"github.com/zodrickjohn/imgup/internal/jpeg"
	"golang.org/x/image/webp"
)

const (
	maxSide = 65535 // also the JPEG format's own limit
	maxICC  = 65519 // largest profile that fits one JPEG segment
)

const (
	pngMagic  = "\x89PNG\r\n\x1a\n"
	iccPrefix = "ICC_PROFILE\x00"
	exifMagic = "Exif\x00\x00"
)

type kind struct{ ext, contentType string }

var (
	kindJPEG = kind{".jpg", "image/jpeg"}
	kindPNG  = kind{".png", "image/png"}
	kindWebP = kind{".webp", "image/webp"}
)

// source is an upload whose header passed all checks but is not decoded yet.
type source struct {
	data          []byte
	kind          kind
	read          func(io.Reader) (image.Image, error) // for formats other than JPEG
	width, height int
	orientation   int
	icc           []byte
}

// inspect identifies the image from its bytes and checks its size without decoding pixels.
func inspect(data []byte, maxPixels int64) (*source, error) {
	s := &source{data: data}
	var c image.Config
	var err error
	var exif, icc []byte
	switch {
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		s.kind = kindJPEG
		c, err = jpeg.DecodeConfig(data)
		exif, icc = jpegMeta(data)
	case bytes.HasPrefix(data, []byte(pngMagic)):
		s.kind, s.read = kindPNG, png.Decode
		c, err = png.DecodeConfig(bytes.NewReader(data))
		exif, icc = pngMeta(data)
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		s.kind, s.read = kindWebP, decodeWebP
		c, err = webp.DecodeConfig(bytes.NewReader(data))
		var animated bool
		if exif, icc, animated = webpMeta(data); animated {
			return nil, fmt.Errorf("%w: animated WebP", ErrUnsupported)
		}
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, decodeError(err)
	}
	if c.Width < 1 || c.Height < 1 {
		return nil, ErrCorrupt
	}
	pixels := int64(c.Width) * int64(c.Height)
	switch c.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		pixels *= 2 // 16-bit images need twice the memory
	}
	if c.Width > maxSide || c.Height > maxSide || pixels > maxPixels {
		return nil, ErrTooManyPixels
	}
	s.width, s.height = c.Width, c.Height
	s.orientation = exifOrientation(exif)
	if len(icc) >= 128 && len(icc) <= maxICC && string(icc[36:40]) == "acsp" {
		s.icc = icc
	}
	return s, nil
}

// decode returns the image and how many times smaller than the original it is.
// reduction is how much smaller the most detailed output will be.
func (s *source) decode(reduction float64) (img image.Image, shrink int, err error) {
	shrink = 1
	if s.kind == kindJPEG {
		// Decoding at reduced size is faster; these limits keep the result looking the same.
		switch {
		case reduction >= 8:
			shrink = 4
		case reduction >= 3:
			shrink = 2
		}
		img, err = jpeg.Decode(s.data, shrink)
	} else {
		img, err = s.read(bytes.NewReader(s.data))
	}
	if err != nil {
		return nil, 0, decodeError(err)
	}
	if b := img.Bounds(); b.Dx() != (s.width+shrink-1)/shrink || b.Dy() != (s.height+shrink-1)/shrink {
		return nil, 0, ErrCorrupt
	}
	return img, shrink, nil
}

// decodeWebP stretches lossy WebP's 16-235 video range to the 0-255 that Go's YCbCr images mean.
func decodeWebP(r io.Reader) (image.Image, error) {
	img, err := webp.Decode(r)
	var m *image.YCbCr
	switch t := img.(type) {
	case *image.YCbCr:
		m = t
	case *image.NYCbCrA:
		m = &t.YCbCr
	default:
		return img, err
	}
	var luma, chroma [256]uint8
	for i := range 256 {
		luma[i] = uint8(min(max(((i-16)*255+109)/219, 0), 255))
		chroma[i] = uint8(min(max(128+int(math.Round(float64(i-128)*255/224)), 0), 255))
	}
	for i, v := range m.Y {
		m.Y[i] = luma[v]
	}
	for i := range m.Cb {
		m.Cb[i], m.Cr[i] = chroma[m.Cb[i]], chroma[m.Cr[i]]
	}
	return img, err
}

func decodeError(err error) error {
	_, isJPEG := errors.AsType[jpeg.UnsupportedError](err)
	_, isPNG := errors.AsType[png.UnsupportedError](err)
	if isJPEG || isPNG {
		return fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	return fmt.Errorf("%w: %v", ErrCorrupt, err)
}

func jpegMeta(data []byte) (exif, icc []byte) {
	for i := 2; i+4 <= len(data) && data[i] == 0xff; {
		marker := data[i+1]
		if marker == 0xff { // padding
			i++
			continue
		}
		end := i + 2 + int(binary.BigEndian.Uint16(data[i+2:]))
		if marker == 0xda || end < i+4 || end > len(data) {
			break
		}
		body := data[i+4 : end]
		if rest, ok := bytes.CutPrefix(body, []byte(exifMagic)); ok && marker == 0xe1 && exif == nil {
			exif = rest
		}
		// Profiles split over several segments are too big to be worth keeping.
		if rest, ok := bytes.CutPrefix(body, []byte(iccPrefix+"\x01\x01")); ok && marker == 0xe2 {
			icc = rest
		}
		i = end
	}
	return exif, icc
}

func pngMeta(data []byte) (exif, icc []byte) {
	for i := len(pngMagic); i+12 <= len(data); {
		n := int64(binary.BigEndian.Uint32(data[i:]))
		if n > int64(len(data)-i-12) {
			break
		}
		body := data[i+8:][:n]
		switch string(data[i+4 : i+8]) {
		case "eXIf":
			exif = body
		case "iCCP":
			if _, rest, ok := bytes.Cut(body, []byte{0}); ok && len(rest) > 1 && rest[0] == 0 {
				if z, err := zlib.NewReader(bytes.NewReader(rest[1:])); err == nil {
					// Reading one byte past the limit makes oversized profiles fail the size check.
					if icc, err = io.ReadAll(io.LimitReader(z, maxICC+1)); err != nil {
						icc = nil
					}
				}
			}
		}
		i += 12 + int(n)
	}
	return exif, icc
}

func webpMeta(data []byte) (exif, icc []byte, animated bool) {
	for i := 12; i+8 <= len(data); {
		n := int64(binary.LittleEndian.Uint32(data[i+4:]))
		if n > int64(len(data)-i-8) {
			break
		}
		body := data[i+8:][:n]
		switch string(data[i : i+4]) {
		case "VP8X":
			animated = n > 0 && body[0]&2 != 0
		case "EXIF":
			exif = bytes.TrimPrefix(body, []byte(exifMagic))
		case "ICCP":
			icc = body
		}
		i += 8 + int(n+n%2)
	}
	return exif, icc, animated
}

// exifOrientation returns the EXIF orientation 1-8, or 1 when missing or invalid.
func exifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return 1
	}
	start := int64(order.Uint32(tiff[4:]))
	if start+2 > int64(len(tiff)) {
		return 1
	}
	entries := tiff[start+2:]
	for range order.Uint16(tiff[start:]) {
		if len(entries) < 12 {
			break
		}
		if order.Uint16(entries) == 0x0112 {
			if v := order.Uint16(entries[8:]); order.Uint16(entries[2:]) == 3 && v >= 1 && v <= 8 {
				return int(v)
			}
			break
		}
		entries = entries[12:]
	}
	return 1
}

// orient turns the image the right way up according to its EXIF orientation.
func orient(img image.Image, o int) image.Image {
	if o == 1 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	r := image.Rect(0, 0, w, h)
	if o >= 5 {
		r = image.Rect(0, 0, h, w)
	}
	switch m := img.(type) {
	case *image.Gray:
		dst := image.NewGray(r)
		orientPlane(dst.Pix, m.Pix, w, h, 1, o)
		return dst
	case *image.YCbCr:
		dst := image.NewYCbCr(r, image.YCbCrSubsampleRatio420)
		orientPlane(dst.Y, m.Y, w, h, 1, o)
		orientPlane(dst.Cb, m.Cb, (w+1)/2, (h+1)/2, 1, o)
		orientPlane(dst.Cr, m.Cr, (w+1)/2, (h+1)/2, 1, o)
		return dst
	}
	dst := image.NewRGBA(r)
	orientPlane(dst.Pix, img.(*image.RGBA).Pix, w, h, 4, o)
	return dst
}

// orientPlane walks the w x h source in the order the output needs its pixels.
func orientPlane(dst, src []byte, w, h, channels, o int) {
	right, bottom := w-1, (h-1)*w
	// Position of the first output pixel, and the source steps for moving right and down.
	var start, dx, dy int
	switch o {
	case 2:
		start, dx, dy = right, -1, w
	case 3:
		start, dx, dy = bottom+right, -1, -w
	case 4:
		start, dx, dy = bottom, 1, -w
	case 5:
		start, dx, dy = 0, w, 1
	case 6:
		start, dx, dy = bottom, -w, 1
	case 7:
		start, dx, dy = bottom+right, -w, -1
	case 8:
		start, dx, dy = right, w, -1
	}
	if o >= 5 {
		w, h = h, w
	}
	i := 0
	for y := range h {
		p := start + y*dy
		for range w {
			if channels == 1 {
				dst[i] = src[p]
			} else {
				copy(dst[i:i+4], src[p*4:p*4+4])
			}
			i += channels
			p += dx
		}
	}
}

// Format is an output file type. The zero value picks JPEG, or PNG for transparency.
type Format struct {
	kind    kind
	maxSide int
	encode  func(w io.Writer, img image.Image, icc []byte, quality int) error
}

type output struct {
	name string
	kind
	data []byte
	w, h int
}

// encode writes a new file, so nothing from the upload survives except pixels and colour profile.
func encode(img image.Image, icc []byte, f Format, quality int) (output, error) {
	b := img.Bounds()
	o := output{w: b.Dx(), h: b.Dy()}
	space := "RGB "
	if _, ok := img.(*image.Gray); ok && f.encode == nil {
		space = "GRAY"
	}
	// A CMYK profile, for example, would be wrong for the converted pixels.
	if icc != nil && string(icc[16:20]) != space {
		icc = nil
	}
	var buf bytes.Buffer
	var err error
	switch {
	case f.encode != nil:
		o.kind = f.kind
		err = f.encode(&buf, img, icc, quality)
		o.data = buf.Bytes()
	case img.(interface{ Opaque() bool }).Opaque():
		o.kind = kindJPEG
		err = stdjpeg.Encode(&buf, img, &stdjpeg.Options{Quality: quality})
		o.data = buf.Bytes()
		if err == nil && icc != nil {
			o.data = insert(o.data, 2, jpegSegment(0xe2, []byte(iccPrefix+"\x01\x01"), icc))
		}
	default:
		o.kind = kindPNG
		err = png.Encode(&buf, img)
		o.data = buf.Bytes()
		if err == nil && icc != nil {
			var z bytes.Buffer
			z.WriteString("icc\x00\x00")
			zw := zlib.NewWriter(&z)
			zw.Write(icc)
			zw.Close()
			// Colour profiles must directly follow the 25-byte IHDR chunk.
			o.data = insert(o.data, len(pngMagic)+25, pngChunk("iCCP", z.Bytes()))
		}
	}
	return o, err
}

func jpegSegment(marker byte, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(2+len(body))), body...)
}

func pngChunk(name string, body []byte) []byte {
	c := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), name...)
	c = append(c, body...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
}

func insert(data []byte, at int, extra []byte) []byte {
	return append(append(append(make([]byte, 0, len(data)+len(extra)), data[:at]...), extra...), data[at:]...)
}
