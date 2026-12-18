package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// Blobs stores object bytes. Keys are opaque to it; the API decides them.
type Blobs interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	// Head returns the size and content type, or ErrNotFound.
	Head(ctx context.Context, key string) (size int64, contentType string, err error)
	// SignGet returns a URL anyone can GET until it expires.
	SignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// S3Config points at any S3-compatible store: SeaweedFS locally, or Google
// Cloud Storage through its XML API with HMAC keys.
type S3Config struct {
	Endpoint  string // e.g. http://seaweedfs-s3:8333 or https://storage.googleapis.com
	Region    string // default us-east-1; GCS accepts "auto"
	Bucket    string // one physical bucket per project env
	AccessKey string
	SecretKey string
	// PublicEndpoint, if set, is used in signed URLs instead of Endpoint, for
	// stores whose in-cluster address callers cannot reach.
	PublicEndpoint string
}

// S3 is Blobs on an S3-compatible store.
type S3 struct {
	client *s3.Client
	signer *s3.PresignClient
	bucket string
}

// NewS3 builds the client. It does not touch the network.
func NewS3(c S3Config) *S3 {
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	opts := func(endpoint string) s3.Options {
		return s3.Options{
			Region:       c.Region,
			BaseEndpoint: aws.String(endpoint),
			UsePathStyle: true,
			Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, ""),
			// Only checksums every S3-compatible store understands.
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		}
	}
	pub := c.PublicEndpoint
	if pub == "" {
		pub = c.Endpoint
	}
	return &S3{
		client: s3.New(opts(c.Endpoint)),
		signer: s3.NewPresignClient(s3.New(opts(pub))),
		bucket: c.Bucket,
	}
}

// EnsureBucket creates the bucket if it does not exist.
func (s *S3) EnsureBucket(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket})
	if err == nil {
		return nil
	}
	_, err = s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.bucket})
	var owned *s3types.BucketAlreadyOwnedByYou
	if err != nil && !errors.As(err, &owned) {
		return err
	}
	// Some stores (SeaweedFS) answer CreateBucket before the bucket takes
	// writes. A streamed PutObject can't be retried, so wait until the
	// bucket is visible.
	for i := 0; ; i++ {
		_, err = s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket})
		if err == nil || i == 50 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// retryableSize is the largest upload Put reads into memory first, so the
// SDK can resend it when the store fails a request (SeaweedFS can answer a
// 5xx or drop a connection under load); a stream can only be sent once.
const retryableSize = 16 << 20

// Put implements Blobs.
func (s *S3) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if _, seekable := body.(io.Seeker); !seekable && size >= 0 && size <= retryableSize {
		buf := make([]byte, size)
		n, err := io.ReadFull(body, buf)
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: body was %d bytes, Content-Length %d", ErrBadInput, n, size)
		}
		if err != nil {
			return err
		}
		body = bytes.NewReader(buf)
	}
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &key, Body: body,
		ContentLength: aws.Int64(size), ContentType: aws.String(contentType),
	}, // The body is a stream; sign it as UNSIGNED-PAYLOAD instead of hashing it first.
		s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
	return err
}

// Head implements Blobs.
func (s *S3) Head(ctx context.Context, key string) (int64, string, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		var re interface{ HTTPStatusCode() int }
		var ae smithy.APIError
		if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound ||
			errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey") {
			return 0, "", ErrNotFound
		}
		return 0, "", err
	}
	return aws.ToInt64(out.ContentLength), aws.ToString(out.ContentType), nil
}

// SignGet implements Blobs.
func (s *S3) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s.signer.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key},
		s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return req.URL, nil
}

// Get reads a whole object, or returns ErrNotFound.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		var nsk *s3types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	return io.ReadAll(out.Body)
}

// List returns every key under prefix, in lexical order.
func (s *S3) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}
