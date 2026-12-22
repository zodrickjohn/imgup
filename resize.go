package imgup

import (
	"image"
	"image/draw"
	"math"
	"runtime"
	"sync"
)

// Fixed-point precision of the filter weights and of rows between the two passes.
const (
	weightBits = 14
	rowBits    = 6
)

// kernel holds the source pixels and weights that make up each output pixel.
type kernel struct {
	taps    int
	start   []int
	weights []int32
}

func catmullRom(t float64) float64 {
	t = math.Abs(t)
	switch {
	case t < 1:
		return (1.5*t-2.5)*t*t + 1
	case t < 2:
		return ((-0.5*t+2.5)*t-4)*t + 2
	}
	return 0
}

// axis places the output along the source: where it begins, and source pixels per output pixel.
type axis struct{ offset, scale float64 }

// newKernel makes dstN output pixels from a line of srcN pixels.
func newKernel(dstN, srcN int, a axis) kernel {
	scale := a.scale
	stretch := max(scale, 1)
	support := 2 * stretch
	taps := min(srcN, int(math.Ceil(2*support))+1)
	k := kernel{taps, make([]int, dstN), make([]int32, dstN*taps)}
	raw := make([]float64, taps)
	for i := range dstN {
		center := a.offset + (float64(i)+0.5)*scale - 0.5
		start := min(max(int(math.Ceil(center-support)), 0), srcN-taps)
		sum := 0.0
		for j := range raw {
			raw[j] = catmullRom((float64(start+j) - center) / stretch)
			sum += raw[j]
		}
		w := k.weights[i*taps : (i+1)*taps]
		rest, peak := int32(1<<weightBits), 0
		for j, r := range raw {
			w[j] = int32(math.Round(r / sum * (1 << weightBits)))
			rest -= w[j]
			if w[j] > w[peak] {
				peak = j
			}
		}
		// Rounding leftovers go to the heaviest pixel so flat colours stay exact.
		w[peak] += rest
		k.start[i] = start
	}
	return k
}

// plane is an image of interleaved 8-bit channels; row may use buf as scratch space.
type plane struct {
	w, h, channels int
	row            func(y int, buf []byte) []byte
}

func bytesPlane(pix []byte, stride, w, h, channels int) plane {
	return plane{w, h, channels, func(y int, _ []byte) []byte { return pix[y*stride:][:w*channels] }}
}

// resize returns src scaled to w x h as *image.Gray, *image.YCbCr (4:2:0) or *image.RGBA.
func resize(src image.Image, w, h int) image.Image {
	b := src.Bounds()
	return resizeRegion(src, region{0, 0, float64(b.Dx()), float64(b.Dy())}, w, h)
}

// region is a part of an image; fractions of a pixel are fine.
type region struct{ x, y, w, h float64 }

func (r region) scaled(x, y float64) region { return region{r.x * x, r.y * y, r.w * x, r.h * y} }

// resizeRegion is resize for one part of src.
func resizeRegion(src image.Image, part region, w, h int) image.Image {
	b, r := src.Bounds(), image.Rect(0, 0, w, h)
	ax, ay := axis{part.x, part.w / float64(w)}, axis{part.y, part.h / float64(h)}
	switch m := src.(type) {
	case *image.Gray:
		dst := image.NewGray(r)
		scalePlane(dst.Pix, w, h, bytesPlane(m.Pix[m.PixOffset(b.Min.X, b.Min.Y):], m.Stride, b.Dx(), b.Dy(), 1), ax, ay)
		return dst
	case *image.YCbCr:
		dst := image.NewYCbCr(r, image.YCbCrSubsampleRatio420)
		scalePlane(dst.Y, w, h, bytesPlane(m.Y[m.YOffset(b.Min.X, b.Min.Y):], m.YStride, b.Dx(), b.Dy(), 1), ax, ay)
		subX, subY := subsampling(m.SubsampleRatio)
		cw, ch := (b.Dx()+subX-1)/subX, (b.Dy()+subY-1)/subY
		ax = axis{ax.offset / float64(subX), ax.scale * 2 / float64(subX)}
		ay = axis{ay.offset / float64(subY), ay.scale * 2 / float64(subY)}
		off := m.COffset(b.Min.X, b.Min.Y)
		scalePlane(dst.Cb, (w+1)/2, (h+1)/2, bytesPlane(m.Cb[off:], m.CStride, cw, ch, 1), ax, ay)
		scalePlane(dst.Cr, (w+1)/2, (h+1)/2, bytesPlane(m.Cr[off:], m.CStride, cw, ch, 1), ax, ay)
		return dst
	}
	dst := image.NewRGBA(r)
	p := plane{b.Dx(), b.Dy(), 4, nil}
	if m, ok := src.(*image.RGBA); ok {
		p = bytesPlane(m.Pix[m.PixOffset(b.Min.X, b.Min.Y):], m.Stride, p.w, p.h, 4)
	} else {
		// Converting one row at a time avoids a full-size RGBA copy.
		p.row = func(y int, buf []byte) []byte {
			line := &image.RGBA{Pix: buf, Stride: len(buf), Rect: image.Rect(0, 0, b.Dx(), 1)}
			draw.Draw(line, line.Rect, src, image.Pt(b.Min.X, b.Min.Y+y), draw.Src)
			return buf
		}
	}
	scalePlane(dst.Pix, w, h, p, ax, ay)
	return dst
}

func subsampling(r image.YCbCrSubsampleRatio) (x, y int) {
	switch r {
	case image.YCbCrSubsampleRatio422:
		return 2, 1
	case image.YCbCrSubsampleRatio420:
		return 2, 2
	case image.YCbCrSubsampleRatio440:
		return 1, 2
	case image.YCbCrSubsampleRatio411:
		return 4, 1
	case image.YCbCrSubsampleRatio410:
		return 4, 2
	}
	return 1, 1
}

// scalePlane splits the output rows between CPU cores.
func scalePlane(dst []byte, w, h int, src plane, ax, ay axis) {
	kx, ky := newKernel(w, src.w, ax), newKernel(h, src.h, ay)
	workers := min(runtime.GOMAXPROCS(0), h/16+1)
	panics := make([]any, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			defer func() { panics[i] = recover() }()
			scaleRows(dst, h*i/workers, h*(i+1)/workers, w, src, kx, ky)
		})
	}
	wg.Wait()
	// Re-raised here so the HTTP server's per-request recovery can catch it.
	for _, p := range panics {
		if p != nil {
			panic(p)
		}
	}
}

// scaleRows keeps only the source rows it currently needs, already scaled across, in a ring.
func scaleRows(dst []byte, from, to, w int, src plane, kx, ky kernel) {
	n := w * src.channels
	ring := make([]int16, ky.taps*n)
	acc := make([]int32, n)
	buf := make([]byte, src.w*src.channels)
	next := 0
	for y := from; y < to; y++ {
		first := ky.start[y]
		for next = max(next, first); next < first+ky.taps; next++ {
			scaleAcross(ring[next%ky.taps*n:][:n], src.row(next, buf), kx, src.channels)
		}
		for x := range acc {
			acc[x] = 1 << (weightBits + rowBits - 1)
		}
		weights := ky.weights[y*ky.taps:][:ky.taps]
		row := func(j int) []int16 { return ring[(first+j)%ky.taps*n:][:len(acc)] }
		j := 0
		for ; j+4 <= len(weights); j += 4 {
			w0, w1, w2, w3 := weights[j], weights[j+1], weights[j+2], weights[j+3]
			r0, r1, r2, r3 := row(j), row(j+1), row(j+2), row(j+3)
			for x := range acc {
				acc[x] += w0*int32(r0[x]) + w1*int32(r1[x]) + w2*int32(r2[x]) + w3*int32(r3[x])
			}
		}
		for ; j < len(weights); j++ {
			wj, rj := weights[j], row(j)
			for x := range acc {
				acc[x] += wj * int32(rj[x])
			}
		}
		out := dst[y*n:][:len(acc)]
		for x, v := range acc {
			out[x] = uint8(min(max(v>>(weightBits+rowBits), 0), 255))
		}
		if src.channels == 4 {
			// Sharpening can push a premultiplied colour above its alpha.
			for x := 0; x+4 <= len(out); x += 4 {
				a := out[x+3]
				out[x], out[x+1], out[x+2] = min(out[x], a), min(out[x+1], a), min(out[x+2], a)
			}
		}
	}
}

func scaleAcross(out []int16, row []byte, k kernel, channels int) {
	const shift, half = weightBits - rowBits, 1 << (weightBits - rowBits - 1)
	if channels == 1 {
		for x := range out {
			w := k.weights[x*k.taps:][:k.taps]
			px := row[k.start[x]:][:len(w)]
			sum := int32(half)
			for j, v := range w {
				sum += v * int32(px[j])
			}
			out[x] = int16(sum >> shift)
		}
		return
	}
	for x := range k.start {
		w := k.weights[x*k.taps:][:k.taps]
		px := row[k.start[x]*4:][:len(w)*4]
		r, g, b, a := int32(half), int32(half), int32(half), int32(half)
		for _, v := range w {
			p := px[:4:4]
			r += v * int32(p[0])
			g += v * int32(p[1])
			b += v * int32(p[2])
			a += v * int32(p[3])
			px = px[4:]
		}
		o := out[x*4:][:4]
		o[0], o[1], o[2], o[3] = int16(r>>shift), int16(g>>shift), int16(b>>shift), int16(a>>shift)
	}
}
