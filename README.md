# imgup

[![Go Reference](https://pkg.go.dev/badge/github.com/zodrickjohn/imgup.svg)](https://pkg.go.dev/github.com/zodrickjohn/imgup)
[![test](https://github.com/zodrickjohn/imgup/actions/workflows/test.yml/badge.svg)](https://github.com/zodrickjohn/imgup/actions/workflows/test.yml)

Safe, fast image uploads for Go. One call checks an uploaded image, removes its private data, turns it the right way up, resizes it and saves it.

## Install

```
go get github.com/zodrickjohn/imgup
```

Needs Go 1.26 or newer.

## Use

```go
photos, err := imgup.New(imgup.Config{
	Sizes: map[string]imgup.Size{
		"avatar": imgup.Crop(200, 200), // exactly this size, cut from the centre
		"large":  imgup.Fit(1200),      // longest side in pixels, keeps the shape
	},
	Store: imgup.Disk("./uploads"),
})

func upload(w http.ResponseWriter, r *http.Request) {
	res, err := photos.Save(r, "photo") // "photo" is the form field
	if err != nil {
		http.Error(w, "please upload a JPEG, PNG or WebP photo", http.StatusBadRequest)
		return
	}
	// res.Files["avatar"].Key, .Width, .Height, .Bytes, .ContentType
}
```

A complete server is in [example/main.go](example/main.go): `go run ./example`.

It works with any router that gives you the `*http.Request`, such as chi, gin (`c.Request`) and echo (`c.Request()`). Use `SaveReader` for images from anywhere else.

## What it does

- **Checks the real file type** from its bytes. Accepts JPEG, PNG and WebP.
- **Stops decompression bombs** by reading the dimensions before decoding any pixels.
- **Limits memory** by processing only a few images at once; the rest wait, and stop waiting if the client leaves.
- **Removes private data** such as GPS location and camera details.
- **Keeps colours right**, including Display P3 photos from iPhones.
- **Applies EXIF rotation**, so phone photos are not sideways.
- **Never leaves half an upload**: if one size fails to save, the others are deleted.
- **Never uses the client's filename.** Names are random.

Pure Go, no C libraries.

## Options

**WebP output.** Smaller files for websites: 64 KB instead of 89 KB for the 1200 px version of our test photo. It takes more time to make.

```go
Format: imgup.WebP(),
```

**Keep the original.** Also stores the full-size upload as `res.Files["original"]`. The pixels are untouched, but GPS, camera details, comments, embedded thumbnails and attached videos are removed.

```go
KeepOriginal: true,
```

**Amazon S3**, Cloudflare R2, MinIO and others. This is a separate package, so you only download Amazon's SDK if you use it: `go get github.com/zodrickjohn/imgup/s3store`

```go
cfg, err := config.LoadDefaultConfig(ctx) // github.com/aws/aws-sdk-go-v2/config

Store: s3store.Store{
	Client:       s3.NewFromConfig(cfg),
	Bucket:       "my-bucket",
	Prefix:       "photos/",
	CacheControl: "public, max-age=31536000, immutable",
},
```

For anything else, implement the two-method `Store` interface.

## Good to know

- By default, images are saved as JPEG, or as PNG when they have transparency.
- Images are never enlarged. A photo too small for `Crop(200, 200)` gives the largest square it can.
- Not supported: HEIC and animated WebP. Animated PNGs keep only their still image.
- `MaxPixels` and `MaxConcurrent` together decide peak memory. A 48 megapixel photo allocates about 38 MB, or 184 MB if it is a progressive JPEG, so lower these on small servers.
- `Save` limits the whole form to `MaxBytes` plus 1 MB. For several files in one request, limit the body and call `r.ParseMultipartForm` yourself, then call `Save` for each field.

| Config | Default |
|---|---|
| `MaxBytes` | 10 MB |
| `MaxPixels` | 50 million (16-bit images count double) |
| `MaxConcurrent` | half the CPU cores |
| `Quality` | 82 |

Check errors with `errors.Is`: `ErrNoFile`, `ErrTooLarge`, `ErrTooManyPixels`, `ErrUnsupported`, `ErrCorrupt`.

## Speed

One upload means: check, decode, make 1200 px and 200 px versions, encode as JPEG. Apple M2, 8 cores, photo of a real scene, storage not included.

| Photo | imgup | sharp (Node, C library) |
|---|---|---|
| 9 MP | 45-52 ms | 37 ms |
| 9 MP, progressive | 86-96 ms | 73 ms |
| 48 MP | 182 ms | 92 ms |

WebP output takes about 75-100 ms for the 9 MP photo.

How it stays fast in pure Go:

- JPEGs are decoded straight to 1/2 or 1/4 size when the result looks the same.
- Brightness and colour are resized separately, with no trip through RGB.
- Small sizes are made from bigger ones.

Resizing alone, 4032x3024 to 1200x900: 16 ms and 2.7 MB, against 42 ms and 19.8 MB for disintegration/imaging.

Run `go test -bench .` to measure yours, or `PHOTO=my.jpg go test -bench Photo` for your own picture.

## How it is tested

- The JPEG decoder in `internal/jpeg` is a modified copy of Go's. At full size its output is identical to Go's, pixel for pixel; reduced sizes are checked against the mathematical definition.
- Originals are checked to decode to exactly the same pixels as the upload.
- `s3store` is tested with a real S3-compatible server.
- Fuzz tests cover the whole pipeline and the decoder.
- To compare it on your own photos: `JPEG_CORPUS=/path/to/photos go test ./internal/jpeg`.

## Contributing

Bug reports and pull requests are welcome. For a photo that comes out wrong, please attach it if it is not private. Run `go test ./...` before sending a change.

## Licence

MIT. `internal/jpeg` comes from the Go project and keeps its [BSD licence](internal/jpeg/LICENSE).
