// Package s3store saves imgup files in Amazon S3 or a compatible service such as Cloudflare R2 or MinIO.
package s3store

import (
	"bytes"
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Store is an imgup.Store. Client and Bucket are required.
type Store struct {
	Client       *s3.Client
	Bucket       string
	Prefix       string // put before every key, for example "photos/"
	CacheControl string // for example "public, max-age=31536000, immutable"
}

func (s Store) Put(ctx context.Context, key, contentType string, data []byte) error {
	in := &s3.PutObjectInput{
		Bucket:      &s.Bucket,
		Key:         aws.String(s.Prefix + key),
		ContentType: &contentType,
		Body:        bytes.NewReader(data),
	}
	if s.CacheControl != "" {
		in.CacheControl = &s.CacheControl
	}
	_, err := s.Client.PutObject(ctx, in)
	return err
}

// Delete succeeds when the key does not exist, because S3 does.
func (s Store) Delete(ctx context.Context, key string) error {
	_, err := s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.Bucket, Key: aws.String(s.Prefix + key)})
	return err
}
