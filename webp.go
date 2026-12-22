package imgup

import (
	"image"
	"image/draw"
	"io"

	webpenc "github.com/deepteams/webp"
)

// WebP saves every size as WebP: smaller files than JPEG, but slower to make.
func WebP() Format {
	return Format{kindWebP, webpenc.MaxDimension, func(w io.Writer, img image.Image, icc []byte, quality int) error {
		o := webpenc.DefaultOptions()
		o.Quality, o.ICC = float32(quality), icc
		if img.(interface{ Opaque() bool }).Opaque() {
			// The encoder is much faster with NRGBA, which equals RGBA when nothing is transparent.
			b := img.Bounds()
			m := image.NewRGBA(b)
			draw.Draw(m, b, img, b.Min, draw.Src)
			img = &image.NRGBA{Pix: m.Pix, Stride: m.Stride, Rect: m.Rect}
		}
		return webpenc.Encode(w, img, o)
	}}
}
