package jpeg

import (
	"bytes"
	"image"
	"image/color"
	stdjpeg "image/jpeg"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func sample(t testing.TB, m interface {
	image.Image
	Set(x, y int, c color.Color)
}) []byte {
	b := m.Bounds()
	for y := range b.Dy() {
		for x := range b.Dx() {
			v := 128 + 90*math.Sin(float64(x)/37)*math.Cos(float64(y)/23)
			m.Set(x, y, color.RGBA{uint8(v), uint8(v * .8), uint8(255 - v), 255})
		}
	}
	var out bytes.Buffer
	if err := stdjpeg.Encode(&out, m, &stdjpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// lowpass is the exact 1-D definition of reduced-size decoding: DCT, keep the n lowest
// frequencies, inverse DCT of size n. The decoder does this with fast integer maths.
func lowpass(n int) [][8]float64 {
	m := make([][8]float64, n)
	for out := range m {
		for in := range 8 {
			for k := range n {
				scale := 2.0 / 8
				if k == 0 {
					scale = 1.0 / 8
				}
				m[out][in] += scale * math.Cos(float64((2*in+1)*k)*math.Pi/16) * math.Cos(float64((2*out+1)*k)*math.Pi/float64(2*n))
			}
		}
	}
	return m
}

func brightness(m image.Image) (pix []byte, stride int) {
	switch m := m.(type) {
	case *image.YCbCr:
		return m.Y, m.YStride
	case *image.Gray:
		return m.Pix, m.Stride
	}
	return nil, 0
}

// Go 1.26 refuses some valid files that this decoder and Go 1.27 can read.
const go126Limit = stdjpeg.UnsupportedError("luma/chroma subsampling ratio")

// compare checks full size against the standard library and reduced sizes against lowpass.
func compare(t *testing.T, name string, data []byte) (decoded bool) {
	want, wantErr := stdjpeg.Decode(bytes.NewReader(data))
	got, err := Decode(data, 1)
	if err == nil && wantErr == go126Limit {
		want, wantErr = got, nil
	}
	if (err == nil) != (wantErr == nil) {
		t.Errorf("%s: error %v, standard library %v", name, err, wantErr)
		return false
	}
	if err != nil {
		return false
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: pixels differ from the standard library", name)
	}
	b := want.Bounds()
	full, fullStride := brightness(want)
	for _, shrink := range []int{2, 4} {
		small, err := Decode(data, shrink)
		if err != nil {
			t.Errorf("%s at 1/%d: %v", name, shrink, err)
			continue
		}
		s := small.Bounds()
		if s.Dx() != (b.Dx()+shrink-1)/shrink || s.Dy() != (b.Dy()+shrink-1)/shrink {
			t.Errorf("%s at 1/%d: size %v from %v", name, shrink, s, b)
		}
		pix, stride := brightness(small)
		if full == nil || b.Dx() < 8 || b.Dy() < 8 {
			continue
		}
		n := 8 / shrink
		lp := lowpass(n)
		diff, count := 0.0, 0.0
		for by := range b.Dy() / 8 {
			for bx := range b.Dx() / 8 {
				for y := range n {
					for x := range n {
						sum := 0.0
						for j := range 8 {
							for i := range 8 {
								sum += lp[y][j] * lp[x][i] * float64(full[(by*8+j)*fullStride+bx*8+i])
							}
						}
						diff += math.Abs(max(0, min(255, sum)) - float64(pix[(by*n+y)*stride+bx*n+x]))
						count++
					}
				}
			}
		}
		if diff/count > 1 {
			t.Errorf("%s at 1/%d: average difference %.2f", name, shrink, diff/count)
		}
	}
	return true
}

func TestMatchesStandardLibrary(t *testing.T) {
	for _, r := range []image.Rectangle{image.Rect(0, 0, 1, 1), image.Rect(0, 0, 17, 9), image.Rect(0, 0, 321, 203)} {
		if !compare(t, "colour "+r.String(), sample(t, image.NewRGBA(r))) || !compare(t, "gray "+r.String(), sample(t, image.NewGray(r))) {
			t.Errorf("%v did not decode", r)
		}
	}
}

// The test files were made with libjpeg-turbo's cjpeg.
func testFiles(t testing.TB) map[string][]byte {
	paths, err := filepath.Glob("testdata/*.jpg")
	if err != nil || len(paths) == 0 {
		t.Fatal("no test files", err)
	}
	files := map[string][]byte{}
	for _, p := range paths {
		if files[p], err = os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func TestJPEGVariants(t *testing.T) {
	for name, data := range testFiles(t) {
		if !compare(t, name, data) {
			t.Errorf("%s did not decode", name)
		}
	}
}

// Set JPEG_CORPUS to a folder to compare every JPEG in it.
func TestCorpus(t *testing.T) {
	dir := os.Getenv("JPEG_CORPUS")
	if dir == "" {
		t.Skip("JPEG_CORPUS is not set")
	}
	ok, refused := 0, 0
	filepath.WalkDir(dir, func(path string, e os.DirEntry, _ error) error {
		if ext := strings.ToLower(filepath.Ext(path)); ext != ".jpg" && ext != ".jpeg" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if compare(t, strings.TrimPrefix(path, dir), data) {
			ok++
		} else {
			refused++
		}
		return nil
	})
	t.Logf("%d decoded, %d refused by both", ok, refused)
}

func FuzzDecode(f *testing.F) {
	f.Add(sample(f, image.NewRGBA(image.Rect(0, 0, 33, 18))), uint8(1))
	f.Add(sample(f, image.NewGray(image.Rect(0, 0, 9, 9))), uint8(0))
	for _, data := range testFiles(f) {
		f.Add(data, uint8(2))
	}
	f.Fuzz(func(t *testing.T, data []byte, s uint8) {
		c, err := DecodeConfig(data)
		if err != nil || c.Width*c.Height > 100_000 {
			return
		}
		_, err = Decode(data, 1<<(s%3))
		_, stdErr := stdjpeg.Decode(bytes.NewReader(data))
		if (err == nil) != (stdErr == nil) && err != UnsupportedError("too many scans") && stdErr != go126Limit {
			t.Fatalf("error %v, standard library %v", err, stdErr)
		}
	})
}

func benchmark(b *testing.B, decode func([]byte)) {
	data, err := os.ReadFile(os.Getenv("JPEG_BENCH"))
	if err != nil {
		data = sample(b, image.NewRGBA(image.Rect(0, 0, 2000, 1500)))
	}
	b.ReportAllocs()
	for b.Loop() {
		decode(data)
	}
}

func BenchmarkStandardLibrary(b *testing.B) {
	benchmark(b, func(d []byte) { stdjpeg.Decode(bytes.NewReader(d)) })
}
func BenchmarkFull(b *testing.B)    { benchmark(b, func(d []byte) { Decode(d, 1) }) }
func BenchmarkHalf(b *testing.B)    { benchmark(b, func(d []byte) { Decode(d, 2) }) }
func BenchmarkQuarter(b *testing.B) { benchmark(b, func(d []byte) { Decode(d, 4) }) }
