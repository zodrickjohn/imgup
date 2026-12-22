// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package jpeg

import (
	"image"
	"runtime"
	"sync"
)

// makeImg allocates and initializes the destination image.
func (d *decoder) makeImg(mxx, myy int) {
	visible := image.Rect(0, 0, (d.width+d.shrink-1)/d.shrink, (d.height+d.shrink-1)/d.shrink)
	if d.nComp == 1 {
		m := image.NewGray(image.Rect(0, 0, d.size*mxx, d.size*myy))
		d.img1 = m.SubImage(visible).(*image.Gray)
		return
	}

	// Determine if we need flex mode for non-standard subsampling.
	// Flex mode is needed when:
	// - Cb and Cr have different sampling factors, or
	// - The Y component doesn't have the maximum sampling factors, or
	// - The ratio doesn't match any standard YCbCrSubsampleRatio.
	subsampleRatio := image.YCbCrSubsampleRatio444
	if d.comp[1].h != d.comp[2].h || d.comp[1].v != d.comp[2].v ||
		d.maxH != d.comp[0].h || d.maxV != d.comp[0].v {
		d.flex = true
	} else {
		hRatio := d.maxH / d.comp[1].h
		vRatio := d.maxV / d.comp[1].v
		switch hRatio<<4 | vRatio {
		case 0x11:
			subsampleRatio = image.YCbCrSubsampleRatio444
		case 0x12:
			subsampleRatio = image.YCbCrSubsampleRatio440
		case 0x21:
			subsampleRatio = image.YCbCrSubsampleRatio422
		case 0x22:
			subsampleRatio = image.YCbCrSubsampleRatio420
		case 0x41:
			subsampleRatio = image.YCbCrSubsampleRatio411
		case 0x42:
			subsampleRatio = image.YCbCrSubsampleRatio410
		default:
			d.flex = true
		}
	}

	m := image.NewYCbCr(image.Rect(0, 0, d.size*d.maxH*mxx, d.size*d.maxV*myy), subsampleRatio)
	d.img3 = m.SubImage(visible).(*image.YCbCr)

	if d.nComp == 4 {
		h3, v3 := d.comp[3].h, d.comp[3].v
		d.blackPix = make([]byte, d.size*h3*mxx*d.size*v3*myy)
		d.blackStride = d.size * h3 * mxx
	}
}

// Specified in section B.2.3.
func (d *decoder) processSOS(n int) error {
	if d.nComp == 0 {
		return FormatError("missing SOF marker")
	}
	if d.scans++; d.scans > maxScans {
		return UnsupportedError("too many scans")
	}
	if n < 6 || 4+2*d.nComp < n || n%2 != 0 {
		return FormatError("SOS has wrong length")
	}
	if err := d.readFull(d.tmp[:n]); err != nil {
		return err
	}
	nComp := int(d.tmp[0])
	if n != 4+2*nComp {
		return FormatError("SOS length inconsistent with number of components")
	}
	var scan [maxComponents]struct {
		compIndex uint8
		td        uint8 // DC table selector.
		ta        uint8 // AC table selector.
	}
	totalHV := 0
	for i := 0; i < nComp; i++ {
		cs := d.tmp[1+2*i] // Component selector.
		compIndex := -1
		for j, comp := range d.comp[:d.nComp] {
			if cs == comp.c {
				compIndex = j
			}
		}
		if compIndex < 0 {
			return FormatError("unknown component selector")
		}
		scan[i].compIndex = uint8(compIndex)
		// Section B.2.3 states that "the value of Cs_j shall be different from
		// the values of Cs_1 through Cs_(j-1)". Since we have previously
		// verified that a frame's component identifiers (C_i values in section
		// B.2.2) are unique, it suffices to check that the implicit indexes
		// into d.comp are unique.
		for j := 0; j < i; j++ {
			if scan[i].compIndex == scan[j].compIndex {
				return FormatError("repeated component selector")
			}
		}
		totalHV += d.comp[compIndex].h * d.comp[compIndex].v

		// The baseline t <= 1 restriction is specified in table B.3.
		scan[i].td = d.tmp[2+2*i] >> 4
		if t := scan[i].td; t > maxTh || (d.baseline && t > 1) {
			return FormatError("bad Td value")
		}
		scan[i].ta = d.tmp[2+2*i] & 0x0f
		if t := scan[i].ta; t > maxTh || (d.baseline && t > 1) {
			return FormatError("bad Ta value")
		}
	}
	// Section B.2.3 states that if there is more than one component then the
	// total H*V values in a scan must be <= 10.
	if d.nComp > 1 && totalHV > 10 {
		return FormatError("total sampling factors too large")
	}

	// zigStart and zigEnd are the spectral selection bounds.
	// ah and al are the successive approximation high and low values.
	// The spec calls these values Ss, Se, Ah and Al.
	//
	// For progressive JPEGs, these are the two more-or-less independent
	// aspects of progression. Spectral selection progression is when not
	// all of a block's 64 DCT coefficients are transmitted in one pass.
	// For example, three passes could transmit coefficient 0 (the DC
	// component), coefficients 1-5, and coefficients 6-63, in zig-zag
	// order. Successive approximation is when not all of the bits of a
	// band of coefficients are transmitted in one pass. For example,
	// three passes could transmit the 6 most significant bits, followed
	// by the second-least significant bit, followed by the least
	// significant bit.
	//
	// For sequential JPEGs, these parameters are hard-coded to 0/63/0/0, as
	// per table B.3.
	zigStart, zigEnd, ah, al := int32(0), int32(blockSize-1), uint32(0), uint32(0)
	if d.progressive {
		zigStart = int32(d.tmp[1+2*nComp])
		zigEnd = int32(d.tmp[2+2*nComp])
		ah = uint32(d.tmp[3+2*nComp] >> 4)
		al = uint32(d.tmp[3+2*nComp] & 0x0f)
		if (zigStart == 0 && zigEnd != 0) || zigStart > zigEnd || blockSize <= zigEnd {
			return FormatError("bad spectral selection bounds")
		}
		if zigStart != 0 && nComp != 1 {
			return FormatError("progressive AC coefficients for more than one component")
		}
		if ah != 0 && ah != al+1 {
			return FormatError("bad successive approximation values")
		}
	}

	// mxx and myy are the number of MCUs (Minimum Coded Units) in the image.
	// The MCU dimensions are based on the maximum sampling factors.
	// For standard subsampling, maxH/maxV equals h0/v0 (Y's factors).
	// For flex mode, Y may not have the maximum factors.
	mxx := (d.width + 8*d.maxH - 1) / (8 * d.maxH)
	myy := (d.height + 8*d.maxV - 1) / (8 * d.maxV)
	if d.img1 == nil && d.img3 == nil {
		d.makeImg(mxx, myy)
	}
	if d.progressive {
		for i := 0; i < nComp; i++ {
			compIndex := scan[i].compIndex
			if d.progCoeffs[compIndex] == nil {
				d.progCoeffs[compIndex] = make([]coeffs, mxx*myy*d.comp[compIndex].h*d.comp[compIndex].v)
			}
		}
	}

	d.acc, d.nBits = 0, 0
	mcu, expectedRST := 0, uint8(rst0Marker)
	var (
		// b is a sequential image's dequantized coefficients, in natural (not zig-zag) order.
		b  block
		dc [maxComponents]int32
		// bx and by are the location of the current block, in units of 8x8
		// blocks: the third block in the first row has (bx, by) = (2, 0).
		bx, by     int
		blockCount int
	)
	for my := 0; my < myy; my++ {
		for mx := 0; mx < mxx; mx++ {
			for i := 0; i < nComp; i++ {
				compIndex := scan[i].compIndex
				hi := d.comp[compIndex].h
				vi := d.comp[compIndex].v
				for j := 0; j < hi*vi; j++ {
					// The blocks are traversed one MCU at a time. For 4:2:0 chroma
					// subsampling, there are four Y 8x8 blocks in every 16x16 MCU.
					//
					// For a sequential 32x16 pixel image, the Y blocks visiting order is:
					//	0 1 4 5
					//	2 3 6 7
					//
					// For progressive images, the interleaved scans (those with nComp > 1)
					// are traversed as above, but non-interleaved scans are traversed left
					// to right, top to bottom:
					//	0 1 2 3
					//	4 5 6 7
					// Only DC scans (zigStart == 0) can be interleaved. AC scans must have
					// only one component.
					//
					// To further complicate matters, for non-interleaved scans, there is no
					// data for any blocks that are inside the image at the MCU level but
					// outside the image at the pixel level. For example, a 24x16 pixel 4:2:0
					// progressive image consists of two 16x16 MCUs. The interleaved scans
					// will process 8 Y blocks:
					//	0 1 4 5
					//	2 3 6 7
					// The non-interleaved scans will process only 6 Y blocks:
					//	0 1 2
					//	3 4 5
					if nComp != 1 {
						bx = hi*mx + j%hi
						by = vi*my + j/hi
					} else {
						q := mxx * hi
						bx = blockCount % q
						by = blockCount / q
						blockCount++
						if bx*8 >= d.width || by*8 >= d.height {
							continue
						}
					}

					huff := &d.huff[acTable][scan[i].ta]
					if d.progressive {
						c := &d.progCoeffs[compIndex][by*mxx*hi+bx]
						if ah != 0 {
							if err := d.refine(c, huff, zigStart, zigEnd, 1<<al); err != nil {
								return err
							}
							continue
						}
						zig := zigStart
						if zig == 0 {
							zig++
							dcDelta, err := d.decodeDC(&d.huff[dcTable][scan[i].td])
							if err != nil {
								return err
							}
							dc[compIndex] += dcDelta
							c[0] = int16(dc[compIndex] << al)
						}
						if zig > zigEnd {
							continue
						}
						if d.eobRun > 0 {
							d.eobRun--
							continue
						}
						for ; zig <= zigEnd; zig++ {
							value, err := d.decodeHuffman(huff)
							if err != nil {
								return err
							}
							val0, val1 := value>>4, value&0x0f
							if val1 == 0 {
								if val0 != 0x0f {
									if err := d.readEOBRun(val0); err != nil {
										return err
									}
									d.eobRun--
									break
								}
								zig += 0x0f
								continue
							}
							zig += int32(val0)
							if zig > zigEnd {
								break
							}
							ac, err := d.receiveExtend(val1)
							if err != nil {
								return err
							}
							c[unzig[zig]] = int16(ac << al)
						}
						continue
					}

					dcDelta, err := d.decodeDC(&d.huff[dcTable][scan[i].td])
					if err != nil {
						return err
					}
					dc[compIndex] += dcDelta
					qt := &d.quant[d.comp[compIndex].tq]
					b[0] = dc[compIndex] * qt[0]
					flat := true
					if d.eobRun > 0 {
						d.eobRun--
					} else {
						if flat, err = d.decodeAC(&b, huff, qt); err != nil {
							return err
						}
					}
					d.reconstructBlock(&b, flat, bx, by, int(compIndex))
					if !flat {
						b = block{}
					}
				} // for j
			} // for i
			mcu++
			if d.ri > 0 && mcu%d.ri == 0 && mcu < mxx*myy {
				// For well-formed input, the RST[0-7] restart marker follows
				// immediately. For corrupt input, call findRST to try to
				// resynchronize.
				if err := d.readFull(d.tmp[:2]); err != nil {
					return err
				} else if d.tmp[0] != 0xff || d.tmp[1] != expectedRST {
					if err := d.findRST(expectedRST); err != nil {
						return err
					}
				}
				expectedRST++
				if expectedRST == rst7Marker+1 {
					expectedRST = rst0Marker
				}
				// Reset the Huffman decoder.
				d.acc, d.nBits = 0, 0
				// Reset the DC components, as per section F.2.1.3.1.
				dc = [maxComponents]int32{}
				// Reset the progressive decoder state, as per section G.1.2.2.
				d.eobRun = 0
			}
		} // for mx
	} // for my

	return nil
}

// decodeAC reads and dequantizes a sequential block's coefficients after the first.
func (d *decoder) decodeAC(b *block, h *huffman, qt *block) (flat bool, err error) {
	flat = true
	// Local copies let the compiler keep the bit reader in registers.
	acc, n := d.acc, d.nBits
	for zig := uint32(1); zig < blockSize; zig++ {
		if n < 32 {
			d.acc, d.nBits = acc, n
			d.refill()
			acc, n = d.acc, d.nBits
		}
		var value uint8
		var v uint16
		if n >= 32 {
			v = h.lut[uint8(acc>>(uint32(n-lutSize)&63))]
		}
		if v != 0 {
			value = uint8(v >> 8)
			n -= int32(v&0xff) - 1
		} else {
			// Long codes, and the last few bytes before a marker.
			d.nBits = n
			if value, err = d.decodeHuffman(h); err != nil {
				return flat, err
			}
			acc, n = d.acc, d.nBits
		}
		run, size := uint32(value>>4), int32(value&0x0f)
		if size == 0 {
			if run == 0x0f {
				zig += 0x0f
				continue
			}
			d.acc, d.nBits = acc, n
			if run != 0 {
				if err = d.readEOBRun(uint8(run)); err != nil {
					return flat, err
				}
				d.eobRun--
			}
			return flat, nil
		}
		if zig += run; zig >= blockSize {
			break
		}
		if n < size {
			d.acc, d.nBits = acc, n
			if err = d.need(size); err != nil {
				return flat, err
			}
			acc, n = d.acc, d.nBits
		}
		n -= size
		x := int32(acc>>(uint32(n)&63)) & (1<<uint32(size) - 1)
		// Same branchless sign extension as receiveExtend.
		x += (x>>(uint32(size-1)&31) - 1) & (-1<<uint32(size) + 1)
		b[unzig[zig]&63] = x * qt[zig]
		flat = false
	}
	d.acc, d.nBits = acc, n
	return flat, nil
}

func (d *decoder) decodeDC(h *huffman) (int32, error) {
	value, err := d.decodeHuffman(h)
	if err != nil {
		return 0, err
	}
	if value > 16 {
		return 0, UnsupportedError("excessive DC component")
	}
	return d.receiveExtend(value)
}

func (d *decoder) readEOBRun(n uint8) error {
	extra, err := d.decodeBits(int32(n))
	d.eobRun = uint16(1<<n | extra)
	return err
}

// refine decodes a successive approximation refinement block, as specified in
// section G.1.2.
func (d *decoder) refine(b *coeffs, h *huffman, zigStart, zigEnd, delta int32) error {
	// Refining a DC component is trivial.
	if zigStart == 0 {
		if zigEnd != 0 {
			panic("unreachable")
		}
		bit, err := d.decodeBit()
		if err != nil {
			return err
		}
		if bit {
			b[0] |= int16(delta)
		}
		return nil
	}

	// Refining AC components is more complicated; see sections G.1.2.2 and G.1.2.3.
	zig := zigStart
	if d.eobRun == 0 {
	loop:
		for ; zig <= zigEnd; zig++ {
			z := int32(0)
			value, err := d.decodeHuffman(h)
			if err != nil {
				return err
			}
			val0 := value >> 4
			val1 := value & 0x0f

			switch val1 {
			case 0:
				if val0 != 0x0f {
					if err := d.readEOBRun(val0); err != nil {
						return err
					}
					break loop
				}
			case 1:
				z = delta
				bit, err := d.decodeBit()
				if err != nil {
					return err
				}
				if !bit {
					z = -z
				}
			default:
				return FormatError("unexpected Huffman code")
			}

			zig, err = d.refineNonZeroes(b, zig, zigEnd, int32(val0), delta)
			if err != nil {
				return err
			}
			if zig > zigEnd {
				return FormatError("too many coefficients")
			}
			if z != 0 {
				b[unzig[zig]] = int16(z)
			}
		}
	}
	if d.eobRun > 0 {
		d.eobRun--
		if _, err := d.refineNonZeroes(b, zig, zigEnd, -1, delta); err != nil {
			return err
		}
	}
	return nil
}

// refineNonZeroes refines non-zero entries of b in zig-zag order. If nz >= 0,
// the first nz zero entries are skipped over.
func (d *decoder) refineNonZeroes(b *coeffs, zig, zigEnd, nz, delta int32) (int32, error) {
	for ; zig <= zigEnd; zig++ {
		u := unzig[zig]
		if b[u] == 0 {
			if nz == 0 {
				break
			}
			nz--
			continue
		}
		bit, err := d.decodeBit()
		if err != nil {
			return 0, err
		}
		if !bit {
			continue
		}
		if b[u] >= 0 {
			b[u] += int16(delta)
		} else {
			b[u] -= int16(delta)
		}
	}
	return zig, nil
}

// reconstructProgressiveImage splits the rows of blocks between CPU cores.
func (d *decoder) reconstructProgressiveImage() {
	mxx := (d.width + 8*d.maxH - 1) / (8 * d.maxH)
	workers := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	for i := range d.nComp {
		if d.progCoeffs[i] == nil {
			continue
		}
		v := 8 * d.maxV / d.comp[i].v
		h := 8 * d.maxH / d.comp[i].h
		stride := mxx * d.comp[i].h
		rows := (d.height + v - 1) / v
		qt := &d.quant[d.comp[i].tq]
		for w := range workers {
			wg.Go(func() {
				var b block
				for by := rows * w / workers; by < rows*(w+1)/workers; by++ {
					for bx := 0; bx*h < d.width; bx++ {
						c := &d.progCoeffs[i][by*stride+bx]
						var ac int16
						for zig, u := range unzig {
							b[u] = int32(c[u]) * qt[zig]
							if zig > 0 {
								ac |= c[u]
							}
						}
						d.reconstructBlock(&b, ac == 0, bx, by, i)
					}
				}
			})
		}
	}
	wg.Wait()
}

// reconstructBlock performs the inverse DCT and stores the block to the image.
// flat means that all coefficients except the first are zero.
func (d *decoder) reconstructBlock(b *block, flat bool, bx, by, compIndex int) {
	size := d.size
	comp := &d.comp[compIndex]
	h, v := 1, 1
	if d.flex {
		h, v = comp.expandH, comp.expandV
	}
	var dst []byte
	var stride int
	switch {
	case d.nComp == 1:
		dst, stride = d.img1.Pix, d.img1.Stride
	case compIndex == 0:
		dst, stride = d.img3.Y, d.img3.YStride
	case compIndex == 1:
		dst, stride = d.img3.Cb, d.img3.CStride
	case compIndex == 2:
		dst, stride = d.img3.Cr, d.img3.CStride
	default:
		dst, stride = d.blackPix, d.blackStride
	}
	dst = dst[size*(by*v*stride+bx*h):]

	if flat {
		val := clamp((b[0]+4)>>3 + 128)
		for y := range size * v {
			row := dst[y*stride:][:size*h]
			for x := range row {
				row[x] = val
			}
		}
		return
	}
	switch size {
	case 8:
		idct(b)
	case 4:
		idct4(b)
	case 2:
		idct2(b)
	}
	if d.flex {
		// Flex mode: expand each source pixel to h x v destination pixels.
		for y := range size * v {
			for x := range size * h {
				dst[y*stride+x] = clamp(b[y/v*8+x/h] + 128)
			}
		}
		return
	}
	for y := range size {
		row, src := dst[y*stride:][:size], b[y*8:][:size]
		for x, s := range src {
			row[x] = clamp(s + 128)
		}
	}
}

func clamp(v int32) uint8 { return uint8(max(0, min(255, v))) }

// findRST advances past the next RST restart marker that matches expectedRST.
// Other than I/O errors, it is also an error if we encounter an {0xFF, M}
// two-byte marker sequence where M is not 0x00, 0xFF or the expectedRST.
//
// This is similar to libjpeg's jdmarker.c's next_marker function.
// https://github.com/libjpeg-turbo/libjpeg-turbo/blob/2dfe6c0fe9e18671105e94f7cbf044d4a1d157e6/jdmarker.c#L892-L935
//
// Precondition: d.tmp[:2] holds the next two bytes of JPEG-encoded input
// (input in the d.readFull sense).
func (d *decoder) findRST(expectedRST uint8) error {
	for {
		// i is the index such that, at the bottom of the loop, we read 2-i
		// bytes into d.tmp[i:2], maintaining the invariant that d.tmp[:2]
		// holds the next two bytes of JPEG-encoded input. It is either 0 or 1,
		// so that each iteration advances by 1 or 2 bytes (or returns).
		i := 0

		if d.tmp[0] == 0xff {
			if d.tmp[1] == expectedRST {
				return nil
			} else if d.tmp[1] == 0xff {
				i = 1
			} else if d.tmp[1] != 0x00 {
				// libjpeg's jdmarker.c's jpeg_resync_to_restart does something
				// fancy here, treating RST markers within two (modulo 8) of
				// expectedRST differently from RST markers that are 'more
				// distant'. Until we see evidence that recovering from such
				// cases is frequent enough to be worth the complexity, we take
				// a simpler approach for now. Any marker that's not 0x00, 0xff
				// or expectedRST is a fatal FormatError.
				return FormatError("bad RST marker")
			}

		} else if d.tmp[1] == 0xff {
			d.tmp[0] = 0xff
			i = 1
		}

		if err := d.readFull(d.tmp[i:2]); err != nil {
			return err
		}
	}
}
