package s3store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// The same methods as imgup.Store, so this module does not have to depend on it.
var _ interface {
	Put(ctx context.Context, key, contentType string, data []byte) error
	Delete(ctx context.Context, key string) error
} = Store{}

func client(endpoint, id, secret string) *s3.Client {
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: &endpoint, UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
		}),
	})
}

func TestRequests(t *testing.T) {
	var got []string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("Cache-Control"))
	}))
	defer srv.Close()
	s := Store{Client: client(srv.URL, "id", "secret"), Bucket: "b", Prefix: "photos/", CacheControl: "max-age=60"}
	if err := errors.Join(s.Put(t.Context(), "k.jpg", "image/jpeg", []byte("x")), s.Delete(t.Context(), "k.jpg")); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "PUT /b/photos/k.jpg image/jpeg max-age=60" || got[1] != "DELETE /b/photos/k.jpg  " {
		t.Errorf("got %q", got)
	}
	fail = true
	if s.Put(t.Context(), "k.jpg", "image/jpeg", nil) == nil || s.Delete(t.Context(), "k.jpg") == nil {
		t.Error("a refused request was reported as success")
	}
}

// Set S3_ENDPOINT, S3_KEY and S3_SECRET to run against a real S3-compatible server.
func TestRealServer(t *testing.T) {
	endpoint := os.Getenv("S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_ENDPOINT is not set")
	}
	s := Store{Client: client(endpoint, os.Getenv("S3_KEY"), os.Getenv("S3_SECRET")), Bucket: "imgup-test", Prefix: "photos/", CacheControl: "max-age=60"}
	ctx := t.Context()
	var exists *types.BucketAlreadyOwnedByYou
	if _, err := s.Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.Bucket}); err != nil && !errors.As(err, &exists) {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "a.jpg", "image/jpeg", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	in := &s3.GetObjectInput{Bucket: &s.Bucket, Key: aws.String("photos/a.jpg")}
	out, err := s.Client.GetObject(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(out.Body)
	if string(body) != "hello" || aws.ToString(out.ContentType) != "image/jpeg" || aws.ToString(out.CacheControl) != "max-age=60" {
		t.Errorf("got %q %v %v", body, aws.ToString(out.ContentType), aws.ToString(out.CacheControl))
	}
	for range 2 { // the second time the file is already gone
		if err := s.Delete(ctx, "a.jpg"); err != nil {
			t.Error(err)
		}
	}
	if _, err := s.Client.GetObject(ctx, in); err == nil {
		t.Error("file still exists")
	}
}
