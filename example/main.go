// Example server: go run ./example, then open http://localhost:8080.
package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/zodrickjohn/imgup"
)

const page = `<form method="post" action="/upload" enctype="multipart/form-data">
<label>Photo <input type="file" name="photo" accept="image/jpeg,image/png,image/webp" required></label>
<button>Upload</button></form>`

func main() {
	photos, err := imgup.New(imgup.Config{
		Sizes: map[string]imgup.Size{"avatar": imgup.Crop(200, 200), "large": imgup.Fit(1200)},
		Store: imgup.Disk("./uploads"),
	})
	if err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	})
	http.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		res, err := photos.Save(r, "photo")
		switch {
		case errors.Is(err, imgup.ErrTooLarge), errors.Is(err, imgup.ErrTooManyPixels):
			http.Error(w, "That image is too large.", http.StatusRequestEntityTooLarge)
		case errors.Is(err, imgup.ErrUnsupported), errors.Is(err, imgup.ErrCorrupt):
			http.Error(w, "Please upload a valid JPEG, PNG or WebP image.", http.StatusUnsupportedMediaType)
		case errors.Is(err, imgup.ErrNoFile):
			http.Error(w, "Please choose a photo.", http.StatusBadRequest)
		case err != nil:
			log.Print(err)
			http.Error(w, "Upload failed.", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(res)
		}
	})
	log.Print("listening on http://localhost:8080")
	log.Fatal(http.ListenAndServe("localhost:8080", nil))
}
