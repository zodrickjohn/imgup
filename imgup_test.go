package imgup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	webpenc "github.com/deepteams/webp"
)

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func toJPEG(t testing.TB, m image.Image) []byte {
	var b bytes.Buffer
	check(t, jpeg.Encode(&b, m, &jpeg.Options{Quality: 95}))
	return b.Bytes()
}

func toPNG(t testing.TB, m image.Image) []byte {
	var b bytes.Buffer
	check(t, png.Encode(&b, m))
	return b.Bytes()
}

func gradient(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			v := 128 + 90*math.Sin(float64(x)/97)*math.Cos(float64(y)/61)
			m.SetRGBA(x, y, color.RGBA{uint8(v), uint8(v * .8), uint8(255 - v), 255})
		}
	}
	return m
}

// exifWith builds EXIF holding a camera name, a GPS pointer and an orientation.
func exifWith(orientation int) []byte {
	e := []byte("MM\x00*\x00\x00\x00\x08\x00\x03")
	e = append(e, "\x01\x0f\x00\x02\x00\x00\x00\x04CAM\x00"...)
	e = append(e, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, byte(orientation), 0, 0)
	return append(e, "\x88\x25\x00\x04\x00\x00\x00\x01\x00\x00\x00\x00SECRETGPS"...)
}

func segment(marker byte, body []byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(body)+2)), body...)
}

func fakeICC(space string) []byte {
	p := make([]byte, 200)
	copy(p[16:], space)
	copy(p[36:], "acsp")
	return p
}

func newUploader(t testing.TB, change func(*Config)) (*Uploader, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{Sizes: map[string]Size{"thumb": Fit(200), "large": Fit(1200)}, Store: Disk(dir)}
	if change != nil {
		change(&cfg)
	}
	u, err := New(cfg)
	check(t, err)
	return u, dir
}

func files(t testing.TB, dir string) int {
	e, err := os.ReadDir(dir)
	check(t, err)
	return len(e)
}

// webpFrom converts to a WebP carrying EXIF, XMP and a colour profile.
func webpFrom(t testing.TB, m image.Image, orientation int) []byte {
	var b bytes.Buffer
	o := webpenc.DefaultOptions()
	o.EXIF, o.XMP, o.ICC = exifWith(orientation), []byte("<x>SECRETXMP</x>"), fakeICC("RGB ")
	check(t, webpenc.Encode(&b, m, o))
	return b.Bytes()
}

func load(t testing.TB, dir string, f File) ([]byte, image.Image) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, f.Key))
	check(t, err)
	m, _, err := image.Decode(bytes.NewReader(data))
	check(t, err)
	if m.Bounds().Dx() != f.Width || m.Bounds().Dy() != f.Height || len(data) != f.Bytes {
		t.Fatalf("result says %+v, file is %v with %d bytes", f, m.Bounds(), len(data))
	}
	return data, m
}

func near(a, b color.Color, tolerance int) bool {
	r1, g1, b1, a1 := a.RGBA()
	r2, g2, b2, a2 := b.RGBA()
	for _, p := range [][2]uint32{{r1, r2}, {g1, g2}, {b1, b2}, {a1, a2}} {
		if d := int(p[0]>>8) - int(p[1]>>8); d > tolerance || d < -tolerance {
			return false
		}
	}
	return true
}

func TestSizesAndPrivacy(t *testing.T) {
	u, dir := newUploader(t, nil)
	photo := toJPEG(t, gradient(1600, 1000))
	photo = insert(photo, 2, append(segment(0xe1, append([]byte(exifMagic), exifWith(6)...)), segment(0xe2, append([]byte(iccPrefix+"\x01\x01"), fakeICC("RGB ")...))...))
	res, err := u.SaveReader(t.Context(), bytes.NewReader(photo))
	check(t, err)
	for name, want := range map[string]image.Point{"thumb": {125, 200}, "large": {750, 1200}} {
		f := res.Files[name]
		if (image.Point{f.Width, f.Height}) != want || f.ContentType != "image/jpeg" {
			t.Errorf("%s: got %+v, want %v", name, f, want)
		}
		data, _ := load(t, dir, f)
		for _, secret := range []string{"Exif", "SECRETGPS", "CAM"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s still contains %q", name, secret)
			}
		}
		if _, icc := jpegMeta(data); !bytes.Equal(icc, fakeICC("RGB ")) {
			t.Errorf("%s lost its colour profile", name)
		}
	}
	if n := files(t, dir); n != 2 {
		t.Errorf("%d files on disk, want 2", n)
	}
}

func TestPlace(t *testing.T) {
	for _, c := range []struct {
		size       Size
		w, h       int
		part       region
		outW, outH int
	}{
		{Fit(200), 4000, 3000, region{0, 0, 4000, 3000}, 200, 150},
		{Fit(200), 90, 50, region{0, 0, 90, 50}, 90, 50},
		{Fit(200), 10000, 3, region{0, 0, 10000, 3}, 200, 1},
		{Crop(200, 200), 4000, 3000, region{500, 0, 3000, 3000}, 200, 200},
		{Crop(200, 100), 1000, 1000, region{0, 250, 1000, 500}, 200, 100},
		{Crop(200, 200), 100, 80, region{10, 0, 80, 80}, 80, 80},
		{Crop(200, 200), 1000, 50, region{475, 0, 50, 50}, 50, 50},
	} {
		if part, w, h := c.size.place(c.w, c.h); part != c.part || w != c.outW || h != c.outH {
			t.Errorf("%v of %dx%d: got %v %dx%d", c.size, c.w, c.h, part, w, h)
		}
	}
}

// Three bands: a centred square crop of 1200x400 must contain only the middle one.
func TestCropShowsTheCentre(t *testing.T) {
	bands := image.NewRGBA(image.Rect(0, 0, 1200, 400))
	for i, c := range []color.RGBA{{255, 0, 0, 255}, {0, 160, 0, 255}, {0, 0, 255, 255}} {
		draw.Draw(bands, image.Rect(i*400, 0, i*400+400, 400), image.NewUniform(c), image.Point{}, draw.Src)
	}
	// The third size is made from the second, so that path is covered too.
	u, dir := newUploader(t, func(c *Config) {
		c.Sizes = map[string]Size{"square": Crop(300, 300), "all": Fit(1000), "tiny": Crop(60, 60), "wide": Crop(300, 100)}
	})
	sideways := insert(toJPEG(t, orient(bands, 8)), 2, segment(0xe1, append([]byte(exifMagic), exifWith(6)...)))
	for name, data := range map[string][]byte{"png": toPNG(t, bands), "jpeg": toJPEG(t, bands), "rotated jpeg": sideways} {
		res, err := u.SaveReader(t.Context(), bytes.NewReader(data))
		check(t, err)
		for size, edge := range map[string]int{"square": 300, "tiny": 60} {
			_, m := load(t, dir, res.Files[size])
			if m.Bounds().Dx() != edge || m.Bounds().Dy() != edge {
				t.Errorf("%s %s: %v", name, size, m.Bounds())
			}
			for _, p := range []image.Point{{3, 3}, {edge - 4, 3}, {edge / 2, edge / 2}, {3, edge - 4}, {edge - 4, edge - 4}} {
				if c := m.At(p.X, p.Y); !near(c, color.RGBA{0, 160, 0, 255}, 12) {
					t.Errorf("%s %s at %v: %v is not the middle band", name, size, p, c)
				}
			}
		}
		_, m := load(t, dir, res.Files["wide"])
		if m.Bounds().Dx() != 300 || m.Bounds().Dy() != 100 || !near(m.At(10, 50), color.RGBA{255, 0, 0, 255}, 12) || !near(m.At(290, 50), color.RGBA{0, 0, 255, 255}, 12) {
			t.Errorf("%s wide: %v left %v right %v", name, m.Bounds(), m.At(10, 50), m.At(290, 50))
		}
	}
}

func TestWebPOutput(t *testing.T) {
	u, dir := newUploader(t, func(c *Config) { c.Format = WebP() })
	photo := insert(toJPEG(t, gradient(1600, 1000)), 2, segment(0xe2, append([]byte(iccPrefix+"\x01\x01"), fakeICC("RGB ")...)))
	res, err := u.SaveReader(t.Context(), bytes.NewReader(photo))
	check(t, err)
	f := res.Files["large"]
	data, err := os.ReadFile(filepath.Join(dir, f.Key))
	check(t, err)
	src, err := inspect(data, 1e7)
	check(t, err)
	got, _, err := src.decode(1)
	check(t, err)
	want := resize(gradient(1600, 1000), 1200, 750)
	if f.ContentType != "image/webp" || filepath.Ext(f.Key) != ".webp" || f.Width != 1200 || f.Height != 750 || got.Bounds() != want.Bounds() {
		t.Errorf("got %+v, %v", f, got.Bounds())
	}
	for _, p := range []image.Point{{5, 5}, {600, 375}, {1190, 740}} {
		if !near(got.At(p.X, p.Y), want.At(p.X, p.Y), 6) {
			t.Errorf("at %v: %v, want %v", p, got.At(p.X, p.Y), want.At(p.X, p.Y))
		}
	}
	if !bytes.Equal(src.icc, fakeICC("RGB ")) {
		t.Error("lost the colour profile")
	}

	half := image.NewNRGBA(image.Rect(0, 0, 300, 200))
	draw.Draw(half, image.Rect(0, 0, 150, 200), image.NewUniform(color.NRGBA{200, 40, 40, 128}), image.Point{}, draw.Src)
	res, err = u.SaveReader(t.Context(), bytes.NewReader(toPNG(t, half)))
	check(t, err)
	_, m := load(t, dir, res.Files["large"])
	if _, _, _, a := m.At(290, 100).RGBA(); a != 0 {
		t.Error("transparent area became visible")
	}
	if _, _, _, a := m.At(50, 100).RGBA(); a>>8 != 128 {
		t.Errorf("half-transparent area has alpha %d", a>>8)
	}
}

func TestKeepOriginal(t *testing.T) {
	u, dir := newUploader(t, func(c *Config) { c.KeepOriginal = true })
	m := gradient(320, 200)
	jfif := segment(0xe0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x01\x01SECRETTHUMB"))
	extra := slices.Concat(jfif, segment(0xe1, append([]byte(exifMagic), exifWith(6)...)), segment(0xed, []byte("SECRETIPTC")), segment(0xfe, []byte("SECRETCOMMENT")),
		segment(0xe2, append([]byte(iccPrefix+"\x01\x01"), fakeICC("RGB ")...)), segment(0xe2, []byte("MPF\x00SECRETMPF")))
	photo := append(insert(toJPEG(t, m), 2, extra), "SECRETVIDEO"...)
	pic := toPNG(t, m)
	pic = insert(pic, len(pngMagic)+25, slices.Concat(pngChunk("tEXt", []byte("Comment\x00SECRETTEXT")), pngChunk("eXIf", exifWith(6))))
	pic = append(pic, "SECRETTAIL"...)
	for ext, data := range map[string][]byte{".jpg": photo, ".png": pic, ".webp": webpFrom(t, m, 6)} {
		if !bytes.Contains(data, []byte("SECRET")) {
			t.Fatalf("%s: test file has no secrets", ext)
		}
		res, err := u.SaveReader(t.Context(), bytes.NewReader(data))
		check(t, err)
		f := res.Files["original"]
		out, err := os.ReadFile(filepath.Join(dir, f.Key))
		check(t, err)
		if filepath.Ext(f.Key) != ext || f.Width != 200 || f.Height != 320 || f.Bytes != len(out) {
			t.Errorf("%s: got %+v", ext, f)
		}
		for _, secret := range []string{"SECRET", "CAM"} {
			if bytes.Contains(out, []byte(secret)) {
				t.Errorf("%s still contains %q", ext, secret)
			}
		}
		before, err := inspect(data, 1e7)
		check(t, err)
		after, err := inspect(out, 1e7)
		check(t, err)
		a, _, err := before.decode(1)
		check(t, err)
		b, _, err := after.decode(1)
		check(t, err)
		if after.orientation != 6 || !bytes.Equal(before.icc, after.icc) || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: orientation %d, same profile %v, same pixels %v", ext, after.orientation, bytes.Equal(before.icc, after.icc), reflect.DeepEqual(a, b))
		}
	}
}

// Uses the sample files that ship with golang.org/x/image.
func TestWebPColours(t *testing.T) {
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "golang.org/x/image").Output()
	check(t, err)
	mean := func(name string) (sum [3]int) {
		data, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "testdata", name))
		check(t, err)
		src, err := inspect(data, 1e7)
		check(t, err)
		m, _, err := src.decode(1)
		check(t, err)
		b := m.Bounds()
		for y := range b.Dy() {
			for x := range b.Dx() {
				c := color.RGBAModel.Convert(m.At(x, y)).(color.RGBA)
				sum[0], sum[1], sum[2] = sum[0]+int(c.R), sum[1]+int(c.G), sum[2]+int(c.B)
			}
		}
		for i := range sum {
			sum[i] /= b.Dx() * b.Dy()
		}
		return sum
	}
	want := mean("blue-purple-pink.png")
	for _, name := range []string{"blue-purple-pink.lossy.webp", "blue-purple-pink.lossless.webp"} {
		got := mean(name)
		for i := range got {
			if d := got[i] - want[i]; d < -1 || d > 1 {
				t.Errorf("%s: mean colour %v, want %v", name, got, want)
				break
			}
		}
	}
}

func TestNeverEnlarges(t *testing.T) {
	u, _ := newUploader(t, nil)
	res, err := u.SaveReader(t.Context(), bytes.NewReader(toJPEG(t, gradient(90, 50))))
	check(t, err)
	if f := res.Files["large"]; f.Width != 90 || f.Height != 50 {
		t.Errorf("got %dx%d", f.Width, f.Height)
	}
}

func TestTransparentPNG(t *testing.T) {
	u, dir := newUploader(t, nil)
	m := image.NewNRGBA(image.Rect(0, 0, 600, 400))
	draw.Draw(m, image.Rect(0, 0, 300, 400), image.NewUniform(color.NRGBA{255, 0, 0, 128}), image.Point{}, draw.Src)
	data := toPNG(t, m)
	src := output{data: data}
	withICC, err := encode(m, fakeICC("RGB "), Format{}, 80)
	check(t, err)
	for _, in := range [][]byte{src.data, withICC.data} {
		res, err := u.SaveReader(t.Context(), bytes.NewReader(in))
		check(t, err)
		f := res.Files["thumb"]
		out, img := load(t, dir, f)
		if f.ContentType != "image/png" || !strings.HasSuffix(f.Key, ".png") {
			t.Errorf("got %+v", f)
		}
		if !near(img.At(20, 60), color.NRGBA{255, 0, 0, 128}, 2) || !near(img.At(180, 60), color.NRGBA{}, 0) {
			t.Errorf("wrong pixels: %v %v", img.At(20, 60), img.At(180, 60))
		}
		_, before := pngMeta(in)
		if _, after := pngMeta(out); !bytes.Equal(before, after) {
			t.Error("colour profile changed")
		}
	}
}

// The expected position comes from the EXIF spec: where row 0 and column 0 of the file appear.
func TestOrientations(t *testing.T) {
	const w, h = 7, 5
	stored := image.NewRGBA(image.Rect(0, 0, w, h))
	gray := image.NewGray(stored.Rect)
	for i := range w * h {
		stored.SetRGBA(i%w, i/w, color.RGBA{uint8(i), uint8(100 + i), 7, 255})
		gray.Pix[i] = uint8(i)
	}
	spec := map[int]func(r, c int) (x, y int){
		1: func(r, c int) (int, int) { return c, r },
		2: func(r, c int) (int, int) { return w - 1 - c, r },
		3: func(r, c int) (int, int) { return w - 1 - c, h - 1 - r },
		4: func(r, c int) (int, int) { return c, h - 1 - r },
		5: func(r, c int) (int, int) { return r, c },
		6: func(r, c int) (int, int) { return h - 1 - r, c },
		7: func(r, c int) (int, int) { return h - 1 - r, w - 1 - c },
		8: func(r, c int) (int, int) { return r, w - 1 - c },
	}
	for o, place := range spec {
		if got := exifOrientation(exifWith(o)); got != o {
			t.Errorf("read orientation %d, want %d", got, o)
		}
		rgba, g := orient(stored, o), orient(gray, o)
		for r := range h {
			for c := range w {
				x, y := place(r, c)
				if rgba.At(x, y) != stored.At(c, r) || g.At(x, y) != gray.At(c, r) {
					t.Fatalf("orientation %d: wrong pixel at %d,%d", o, x, y)
				}
			}
		}
	}
	// Colour JPEGs take the separate YCbCr path.
	m := image.NewRGBA(image.Rect(0, 0, 160, 80))
	draw.Draw(m, m.Rect, image.NewUniform(color.RGBA{0, 0, 255, 255}), image.Point{}, draw.Src)
	draw.Draw(m, image.Rect(0, 0, 80, 40), image.NewUniform(color.RGBA{255, 0, 0, 255}), image.Point{}, draw.Src)
	photo := resize(m, 160, 80)
	ycc, err := jpeg.Decode(bytes.NewReader(toJPEG(t, photo)))
	check(t, err)
	for o, corner := range map[int]image.Point{2: {140, 10}, 3: {140, 70}, 4: {20, 70}, 5: {10, 20}, 6: {70, 20}, 7: {70, 140}, 8: {10, 140}} {
		if got := orient(resize(ycc, 160, 80), o).At(corner.X, corner.Y); !near(got, color.RGBA{255, 0, 0, 255}, 8) {
			t.Errorf("orientation %d: red corner is %v", o, got)
		}
	}
}

func TestFlatColoursStayExact(t *testing.T) {
	c := color.RGBA{200, 90, 30, 255}
	m := image.NewRGBA(image.Rect(0, 0, 301, 199))
	draw.Draw(m, m.Rect, image.NewUniform(c), image.Point{}, draw.Src)
	nrgba := image.NewNRGBA(m.Rect)
	draw.Draw(nrgba, m.Rect, m, image.Point{}, draw.Src)
	for _, src := range []image.Image{m, nrgba} {
		for _, s := range [][2]int{{301, 199}, {150, 99}, {7, 5}, {1, 1}} {
			out := resize(src, s[0], s[1])
			for y := range s[1] {
				for x := range s[0] {
					if out.At(x, y) != color.Color(c) {
						t.Fatalf("%v: pixel %d,%d is %v", s, x, y, out.At(x, y))
					}
				}
			}
		}
	}
	for _, ratio := range []image.YCbCrSubsampleRatio{image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410} {
		y := image.NewYCbCr(image.Rect(0, 0, 33, 21), ratio)
		for i := range y.Y {
			y.Y[i] = 120
		}
		for i := range y.Cb {
			y.Cb[i], y.Cr[i] = 60, 190
		}
		for _, s := range [][2]int{{33, 21}, {9, 6}, {1, 1}} {
			if got := resize(y, s[0], s[1]).At(s[0]-1, s[1]-1); got != color.Color(color.YCbCr{120, 60, 190}) {
				t.Errorf("%v %v: got %v", ratio, s, got)
			}
		}
	}
}

func TestRejects(t *testing.T) {
	photo := toJPEG(t, gradient(300, 200))
	bomb := toPNG(t, image.NewPaletted(image.Rect(0, 0, 9000, 9000), color.Palette{color.Black}))
	strip := toPNG(t, image.NewGray(image.Rect(0, 0, 70000, 1)))
	deep := toPNG(t, image.NewNRGBA64(image.Rect(0, 0, 800, 800)))
	animated := append([]byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02"), make([]byte, 9)...)
	for name, c := range map[string]struct {
		data []byte
		want error
	}{
		"empty":           {nil, ErrUnsupported},
		"html":            {[]byte("<script>alert(1)</script>"), ErrUnsupported},
		"gif":             {[]byte("GIF89a........."), ErrUnsupported},
		"truncated":       {photo[:len(photo)/2], ErrCorrupt},
		"header only":     {[]byte("\xff\xd8\xff"), ErrCorrupt},
		"animated webp":   {animated, ErrUnsupported},
		"bomb":            {bomb, ErrTooManyPixels},
		"very long strip": {strip, ErrTooManyPixels},
		"16-bit":          {deep, ErrTooManyPixels},
		"too many bytes":  {make([]byte, 1<<20+1), ErrTooLarge},
	} {
		u, dir := newUploader(t, func(c *Config) { c.MaxBytes = 1 << 20; c.MaxPixels = 1_000_000 })
		if _, err := u.SaveReader(t.Context(), bytes.NewReader(c.data)); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
		if files(t, dir) != 0 {
			t.Errorf("%s: left files behind", name)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	store := Disk(t.TempDir())
	ok := map[string]Size{"a": Fit(1)}
	for i, c := range []Config{
		{Sizes: ok}, {Store: store}, {Store: store, Sizes: map[string]Size{"../x": Fit(5)}}, {Store: store, Sizes: map[string]Size{"a": Fit(0)}},
		{Store: store, Sizes: map[string]Size{"original": Fit(5)}}, {Store: store, Sizes: map[string]Size{"a": Crop(5, 0)}}, {Store: store, Sizes: map[string]Size{"a": {}}},
		{Store: store, Sizes: map[string]Size{"a": Fit(20000)}, Format: WebP()}, {Store: store, Sizes: ok, Quality: 101}, {Store: store, Sizes: ok, MaxBytes: -1}, {Store: store, Sizes: ok, MaxConcurrent: -1},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("config %d was accepted", i)
		}
	}
}

func form(t testing.TB, field string, data []byte) *http.Request {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	check(t, w.WriteField("title", "holiday"))
	p, err := w.CreateFormFile(field, "../../etc/passwd.php")
	check(t, err)
	p.Write(data)
	w.Close()
	r := httptest.NewRequest("POST", "/", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestSaveFromRequest(t *testing.T) {
	photo := toJPEG(t, gradient(300, 200))
	u, dir := newUploader(t, func(c *Config) { c.MaxBytes = 100_000 })
	r := form(t, "avatar", photo)
	res, err := u.Save(r, "avatar")
	check(t, err)
	load(t, dir, res.Files["thumb"])
	if r.FormValue("title") != "holiday" {
		t.Error("other form fields were lost")
	}
	if strings.Contains(res.Files["thumb"].Key, "passwd") {
		t.Error("used the client's filename")
	}
	if _, err := u.Save(form(t, "other", photo), "avatar"); !errors.Is(err, ErrNoFile) {
		t.Errorf("missing field: %v", err)
	}
	// One size just over the file limit, one over the limit for the whole form.
	for _, n := range []int{100_001, 3 << 20} {
		if _, err := u.Save(form(t, "avatar", make([]byte, n)), "avatar"); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
}

type failingStore struct {
	Store
	puts int
}

func (s *failingStore) Put(ctx context.Context, key, ct string, data []byte) error {
	if s.puts++; s.puts == 2 {
		return errors.New("disk full")
	}
	return s.Store.Put(ctx, key, ct, data)
}

func TestFailedStoreLeavesNothing(t *testing.T) {
	u, dir := newUploader(t, func(c *Config) { c.Store = &failingStore{Store: c.Store} })
	_, err := u.SaveReader(t.Context(), bytes.NewReader(toJPEG(t, gradient(300, 200))))
	if err == nil || !strings.Contains(err.Error(), "disk full") || files(t, dir) != 0 {
		t.Errorf("err %v, %d files left", err, files(t, dir))
	}
}

func TestDiskRejectsEscapes(t *testing.T) {
	d := Disk(t.TempDir())
	if d.Put(t.Context(), "../x", "", nil) == nil || d.Delete(t.Context(), "/etc/x") == nil {
		t.Error("key escaped the folder")
	}
}

func TestWaitingRespectsCancel(t *testing.T) {
	u, _ := newUploader(t, func(c *Config) { c.MaxConcurrent = 1 })
	u.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := u.SaveReader(ctx, bytes.NewReader(toJPEG(t, gradient(30, 20)))); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

func TestConcurrent(t *testing.T) {
	u, dir := newUploader(t, nil)
	photo := toJPEG(t, gradient(400, 300))
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if _, err := u.SaveReader(t.Context(), bytes.NewReader(photo)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := files(t, dir); n != 80 {
		t.Errorf("%d files, want 80", n)
	}
}

type nullStore struct{}

func (nullStore) Put(context.Context, string, string, []byte) error { return nil }
func (nullStore) Delete(context.Context, string) error              { return nil }

func FuzzUpload(f *testing.F) {
	photo := toJPEG(f, gradient(40, 30))
	f.Add(insert(photo, 2, segment(0xe1, append([]byte(exifMagic), exifWith(6)...))))
	m := image.NewNRGBA(image.Rect(0, 0, 20, 10))
	withICC, err := encode(m, fakeICC("RGB "), Format{}, 80)
	check(f, err)
	f.Add(withICC.data)
	f.Add(toPNG(f, image.NewGray(image.Rect(0, 0, 9, 9))))
	f.Add([]byte("RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00"))
	u, _ := newUploader(f, func(c *Config) {
		c.Sizes = map[string]Size{"a": Fit(16), "b": Crop(5, 9)}
		c.KeepOriginal = true
		c.MaxPixels = 100_000
		c.Store = nullStore{}
	})
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := u.SaveReader(t.Context(), bytes.NewReader(data))
		if err != nil && !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrUnsupported) && !errors.Is(err, ErrTooManyPixels) {
			t.Fatal(err)
		}
		if err == nil && len(res.Files) != 3 {
			t.Fatal("missing sizes")
		}
	})
}

func FuzzOrientation(f *testing.F) {
	f.Add(exifWith(8))
	f.Fuzz(func(t *testing.T, data []byte) {
		if o := exifOrientation(data); o < 1 || o > 8 {
			t.Fatal(o)
		}
	})
}

// Set PHOTO to a JPEG file to benchmark with a real picture.
func BenchmarkPhoto12MP(b *testing.B) {
	photo, err := os.ReadFile(os.Getenv("PHOTO"))
	if err != nil {
		photo = toJPEG(b, gradient(4032, 3024))
	}
	u, _ := newUploader(b, func(c *Config) { c.Store = nullStore{} })
	b.ReportAllocs()
	for b.Loop() {
		_, err := u.SaveReader(b.Context(), bytes.NewReader(photo))
		check(b, err)
	}
}

func BenchmarkResize12MP(b *testing.B) {
	photo, err := jpeg.Decode(bytes.NewReader(toJPEG(b, gradient(4032, 3024))))
	check(b, err)
	b.ReportAllocs()
	for b.Loop() {
		resize(photo, 1200, 900)
	}
}
