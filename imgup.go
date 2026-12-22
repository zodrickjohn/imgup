// Package imgup turns an uploaded image into checked, cleaned, resized and stored files.
package imgup

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"image"
	"io"
	"maps"
	"math"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Errors caused by the upload itself; check them with errors.Is.
var (
	ErrNoFile        = errors.New("imgup: no file in this form field")
	ErrTooLarge      = errors.New("imgup: file is too large")
	ErrTooManyPixels = errors.New("imgup: image dimensions are too large")
	ErrUnsupported   = errors.New("imgup: not a supported image type")
	ErrCorrupt       = errors.New("imgup: image is damaged")
)

// Room for the other form fields sent along with the file.
const formOverhead = 1 << 20

const originalName = "original"

var sizeName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// Config describes what to accept and what to produce. Sizes and Store are required.
type Config struct {
	Sizes         map[string]Size // made with Fit or Crop, keyed by a name you choose
	Store         Store           // where finished files go
	Format        Format          // default JPEG, or PNG for images with transparency
	KeepOriginal  bool            // also store the full-size upload, without its private data, as "original"
	MaxBytes      int64           // largest upload; default 10 MB
	MaxPixels     int64           // largest width x height; default 50 million
	MaxConcurrent int             // images processed at once; default half the CPU cores
	Quality       int             // JPEG and WebP quality 1-100; default 82
}

// Store saves finished files. Delete must succeed when the key does not exist.
type Store interface {
	Put(ctx context.Context, key, contentType string, data []byte) error
	Delete(ctx context.Context, key string) error
}

// File is one stored size of an image.
type File struct {
	Key           string
	ContentType   string
	Width, Height int
	Bytes         int
}

// Result describes one saved upload.
type Result struct {
	ID    string
	Files map[string]File // keyed by size name
}

// Size says how large an output is. Images are never enlarged.
type Size struct {
	w, h int
	crop bool
}

// Fit shrinks the image so its longest side is at most this many pixels, keeping its shape.
func Fit(longest int) Size { return Size{longest, longest, false} }

// Crop fills exactly width x height, cutting off what sticks out equally on both sides.
// Images too small for that give the largest possible result of the same shape.
func Crop(width, height int) Size { return Size{width, height, true} }

// place returns the part of a w x h image to use and the size of the output.
func (s Size) place(w, h int) (part region, outW, outH int) {
	part = region{0, 0, float64(w), float64(h)}
	boxW, boxH := float64(s.w), float64(s.h)
	shrink := max(part.w/boxW, part.h/boxH, 1)
	if s.crop {
		if part.w*boxH > part.h*boxW {
			part.w = part.h * boxW / boxH
			part.x = (float64(w) - part.w) / 2
		} else {
			part.h = part.w * boxH / boxW
			part.y = (float64(h) - part.h) / 2
		}
		shrink = max(part.w/boxW, 1)
	}
	return part, max(1, int(math.Round(part.w/shrink))), max(1, int(math.Round(part.h/shrink)))
}

// Uploader is safe for concurrent use.
type Uploader struct {
	cfg   Config
	slots chan struct{}
}

// New checks the config and fills in the defaults.
func New(cfg Config) (*Uploader, error) {
	if cfg.Store == nil {
		return nil, errors.New("imgup: Config.Store is required")
	}
	if len(cfg.Sizes) == 0 {
		return nil, errors.New("imgup: Config.Sizes needs at least one size")
	}
	cfg.MaxBytes = cmp.Or(cfg.MaxBytes, 10<<20)
	cfg.MaxPixels = cmp.Or(cfg.MaxPixels, 50_000_000)
	cfg.MaxConcurrent = cmp.Or(cfg.MaxConcurrent, max(1, runtime.GOMAXPROCS(0)/2))
	cfg.Quality = cmp.Or(cfg.Quality, 82)
	if cfg.MaxBytes < 0 || cfg.MaxBytes > math.MaxInt64-formOverhead || cfg.MaxPixels < 0 || cfg.MaxConcurrent < 0 || cfg.Quality < 1 || cfg.Quality > 100 {
		return nil, errors.New("imgup: Config has a limit or quality out of range")
	}
	cfg.Sizes = maps.Clone(cfg.Sizes)
	u := &Uploader{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent)}
	limit := cmp.Or(cfg.Format.maxSide, maxSide)
	for name, s := range cfg.Sizes {
		if !sizeName.MatchString(name) || name == originalName {
			return nil, fmt.Errorf("imgup: size name %q: use a-z, 0-9, _ or -, and not %q", name, originalName)
		}
		if min(s.w, s.h) < 1 || max(s.w, s.h) > limit {
			return nil, fmt.Errorf("imgup: size %q: sides must be 1 to %d pixels", name, limit)
		}
	}
	return u, nil
}

// Save processes the file in one form field. Other fields stay readable with r.FormValue.
// For several files per request, call r.ParseMultipartForm first, then Save for each field.
func (u *Uploader) Save(r *http.Request, field string) (*Result, error) {
	if r.MultipartForm == nil {
		limit := u.cfg.MaxBytes + formOverhead
		r.Body = http.MaxBytesReader(nil, r.Body, limit)
		if err := r.ParseMultipartForm(limit); err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				return nil, ErrTooLarge
			}
			return nil, fmt.Errorf("imgup: reading form: %w", err)
		}
	}
	f, header, err := r.FormFile(field)
	if errors.Is(err, http.ErrMissingFile) {
		return nil, ErrNoFile
	}
	if err != nil {
		return nil, fmt.Errorf("imgup: opening file: %w", err)
	}
	defer f.Close()
	if header.Size > u.cfg.MaxBytes {
		return nil, ErrTooLarge
	}
	data := make([]byte, header.Size)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, fmt.Errorf("imgup: reading upload: %w", err)
	}
	return u.save(r.Context(), data)
}

// SaveReader processes an image from any source.
func (u *Uploader) SaveReader(ctx context.Context, r io.Reader) (*Result, error) {
	data, err := io.ReadAll(io.LimitReader(r, u.cfg.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("imgup: reading upload: %w", err)
	}
	if int64(len(data)) > u.cfg.MaxBytes {
		return nil, ErrTooLarge
	}
	return u.save(ctx, data)
}

func (u *Uploader) save(ctx context.Context, data []byte) (*Result, error) {
	outputs, err := u.process(ctx, data)
	if err != nil {
		return nil, err
	}
	res := &Result{ID: strings.ToLower(rand.Text()), Files: make(map[string]File, len(outputs))}
	var tried []string
	for _, o := range outputs {
		key := res.ID + "-" + o.name + o.ext
		tried = append(tried, key)
		if err := u.cfg.Store.Put(ctx, key, o.contentType, o.data); err != nil {
			err = fmt.Errorf("imgup: storing %s: %w", key, err)
			// Clean up even when the request was cancelled.
			for _, k := range tried {
				err = errors.Join(err, u.cfg.Store.Delete(context.WithoutCancel(ctx), k))
			}
			return nil, err
		}
		res.Files[o.name] = File{key, o.contentType, o.w, o.h, len(o.data)}
	}
	return res, nil
}

// job is one size worked out for one image.
type job struct {
	name string
	part region // of the image as stored, before rotation
	w, h int
}

// reduction is how many times smaller the output is than the source pixels it shows.
func (j job) reduction() float64 { return min(j.part.w/float64(j.w), j.part.h/float64(j.h)) }

// process does all the heavy work inside one slot, so memory use stays bounded.
func (u *Uploader) process(ctx context.Context, data []byte) ([]output, error) {
	src, err := inspect(data, u.cfg.MaxPixels)
	if err != nil {
		return nil, err
	}
	select {
	case u.slots <- struct{}{}:
		defer func() { <-u.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	whole := region{0, 0, float64(src.width), float64(src.height)}
	jobs := make([]job, 0, len(u.cfg.Sizes))
	for name, s := range u.cfg.Sizes {
		if src.orientation >= 5 {
			s.w, s.h = s.h, s.w // these photos are stored on their side
		}
		part, w, h := s.place(src.width, src.height)
		jobs = append(jobs, job{name, part, w, h})
	}
	// Most detailed first, so later sizes can be made from earlier ones.
	slices.SortFunc(jobs, func(a, b job) int {
		return cmp.Or(cmp.Compare(a.reduction(), b.reduction()), strings.Compare(a.name, b.name))
	})
	img, shrink, err := src.decode(jobs[0].reduction())
	if err != nil {
		return nil, err
	}
	var made []image.Image // results that show the whole image
	outputs := make([]output, 0, len(jobs)+1)
	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from, part := img, j.part.scaled(1/float64(shrink), 1/float64(shrink))
		// The smallest earlier result still twice as detailed is much faster to shrink and looks the same.
		for _, m := range slices.Backward(made) {
			p := j.part.scaled(float64(m.Bounds().Dx())/whole.w, float64(m.Bounds().Dy())/whole.h)
			if p.w >= float64(2*j.w) && p.h >= float64(2*j.h) {
				from, part = m, p
				break
			}
		}
		small := resizeRegion(from, part, j.w, j.h)
		if j.part == whole {
			made = append(made, small)
		}
		o, err := encode(orient(small, src.orientation), src.icc, u.cfg.Format, u.cfg.Quality)
		if err != nil {
			return nil, fmt.Errorf("imgup: encoding: %w", err)
		}
		o.name = j.name
		outputs = append(outputs, o)
	}
	if u.cfg.KeepOriginal {
		o, err := src.original()
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, o)
	}
	return outputs, nil
}
