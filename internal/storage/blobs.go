package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash from the ETag, not security
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"

	"github.com/ns-consult/flyerbase/internal/privateca"
)

// Blobs stores object bytes. Keys are opaque to it; the API decides them.
type Blobs interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	// Head returns the size and content type, or ErrNotFound.
	Head(ctx context.Context, key string) (size int64, contentType string, err error)
	// SignGet returns a URL anyone can GET until it expires.
	SignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// Info is what the store holds about an object.
type Info struct {
	Size        int64
	ContentType string
	// MD5Hash is base64, as in events; empty when the store's ETag is not
	// an MD5 (multipart uploads).
	MD5Hash string
	// Generation is the id of the event that registered the object; empty
	// for an object copied into the store that is not registered yet.
	Generation string
	// Modified is when the object was last written at its source: rclone's
	// mtime metadata when it kept one, else when the store wrote it.
	Modified time.Time
	// ETag names the object's content, if the store has one.
	ETag string
	// Written is when the store itself wrote the object, whatever its source says.
	Written time.Time
}

// Registry is a store that keeps a generation on each object, so objects
// copied in from elsewhere can be registered once. S3 implements it with
// user metadata (x-amz-meta-fb-generation).
type Registry interface {
	Stat(ctx context.Context, key string) (Info, error)
	// PutGeneration is Put that also stores the generation.
	PutGeneration(ctx context.Context, key string, body io.Reader, size int64, contentType, generation string) error
	// Mark stores the generation on an existing object, keeping its bytes,
	// content type and other metadata.
	Mark(ctx context.Context, key, contentType, generation string) error
	// ListPage returns up to limit keys under prefix, in key order, after
	// the key startAfter.
	ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]string, error)
}

// Deleter is a store that can delete objects.
type Deleter interface {
	// Delete removes the object; a missing one is not an error.
	Delete(ctx context.Context, key string) error
}

// Copier is a store that can copy an object to another key inside the store.
type Copier interface {
	// Copy duplicates srcKey to dstKey with contentType and generation metadata.
	Copy(ctx context.Context, srcKey, dstKey, contentType, generation string) error
}

// DispositionSigner is a store that can sign a GET URL with a
// response-content-disposition query parameter.
type DispositionSigner interface {
	SignGetWithDisposition(ctx context.Context, key string, ttl time.Duration, contentDisposition string) (string, error)
}

// generationKey is the user metadata key of the generation.
const generationKey = "fb-generation"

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

// NewS3 builds the client. It does not touch the network. The store's certificate
// may come from an authority that privateca.Trust was told of before.
func NewS3(c S3Config) *S3 {
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	client := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) { privateca.Use(t, privateca.Roots()) })
	opts := func(endpoint string) s3.Options {
		return s3.Options{
			HTTPClient:   client,
			Region:       c.Region,
			BaseEndpoint: aws.String(endpoint),
			UsePathStyle: true,
			Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, ""),
			// Only checksums every S3-compatible store understands.
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
			APIOptions:                 []func(*middleware.Stack) error{signForGoogle},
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

// ErrTaken says that an object has the name already.
var ErrTaken = errors.New("a file has this name already")

type onlyNewKey struct{}

// onlyNew marks a write that only makes an object where there is none.
func onlyNew(ctx context.Context) context.Context { return context.WithValue(ctx, onlyNewKey{}, true) }

// OnlyNew makes the S3 store's writes with this context fail with ErrTaken where there is
// an object already.
func OnlyNew(ctx context.Context) context.Context { return onlyNew(ctx) }

// IsOnlyNew says whether OnlyNew made the context.
func IsOnlyNew(ctx context.Context) bool { v, _ := ctx.Value(onlyNewKey{}).(bool); return v }

func ifNoneMatch(ctx context.Context) *string {
	if IsOnlyNew(ctx) {
		return aws.String("*")
	}
	return nil
}

func refusedAsTaken(err error) bool {
	var re interface{ HTTPStatusCode() int }
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed
}

// ours settles a write that the store refused: it may be the one that it took before,
// when its answer got lost.
func (s *S3) ours(ctx context.Context, key, generation string, err error) error {
	if !IsOnlyNew(ctx) || !refusedAsTaken(err) {
		return err
	}
	info, serr := s.Stat(ctx, key)
	if serr != nil && !errors.Is(serr, ErrNotFound) {
		return serr
	}
	if serr == nil && generation != "" && info.Generation == generation {
		return nil
	}
	return ErrTaken
}

// Put implements Blobs.
func (s *S3) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	return s.PutGeneration(ctx, key, body, size, contentType, "")
}

// PutGeneration uploads like Put and stores generation as user metadata.
func (s *S3) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, contentType, generation string) error {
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
		ContentLength: aws.Int64(size), ContentType: aws.String(contentType), Metadata: meta(generation),
		IfNoneMatch: ifNoneMatch(ctx),
	}, // The body is a stream; sign it as UNSIGNED-PAYLOAD instead of hashing it first.
		s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware))
	return s.ours(ctx, key, generation, err)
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

func meta(generation string) map[string]string {
	if generation == "" {
		return nil
	}
	return map[string]string{generationKey: generation}
}

// Stat reads an object's size, content type, MD5 and generation.
func (s *S3) Stat(ctx context.Context, key string) (Info, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		if notFound(err) {
			return Info{}, ErrNotFound
		}
		return Info{}, err
	}
	return Info{
		Size: aws.ToInt64(out.ContentLength), ContentType: aws.ToString(out.ContentType),
		MD5Hash: etagMD5(aws.ToString(out.ETag)), Generation: out.Metadata[generationKey],
		Modified: modified(out.Metadata["mtime"], aws.ToTime(out.LastModified)),
		ETag:     aws.ToString(out.ETag), Written: aws.ToTime(out.LastModified).UTC(),
	}, nil
}

// modified prefers rclone's mtime metadata (Unix seconds with a fraction).
func modified(mtime string, last time.Time) time.Time {
	if f, err := strconv.ParseFloat(mtime, 64); err == nil && f > 0 {
		sec, frac := math.Modf(f)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC()
	}
	return last.UTC()
}

// Mark copies the object onto itself with the generation added to its metadata.
func (s *S3) Mark(ctx context.Context, key, contentType, generation string) error {
	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		if notFound(err) {
			return ErrNotFound
		}
		return err
	}
	md := map[string]string{}
	maps.Copy(md, head.Metadata)
	maps.Copy(md, meta(generation))
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	src := s.bucket + "/" + strings.Join(segs, "/")
	_, err = s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: &s.bucket, Key: &key, CopySource: &src,
		MetadataDirective: s3types.MetadataDirectiveReplace,
		ContentType:       aws.String(contentType), Metadata: md,
	})
	return err
}

// Copy implements Copier by copying srcKey to dstKey inside the physical bucket.
func (s *S3) Copy(ctx context.Context, srcKey, dstKey, contentType, generation string) error {
	segs := strings.Split(srcKey, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	src := s.bucket + "/" + strings.Join(segs, "/")
	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: &s.bucket, Key: &dstKey, CopySource: &src,
		MetadataDirective: s3types.MetadataDirectiveReplace,
		ContentType:       aws.String(contentType), Metadata: meta(generation),
		IfNoneMatch: ifNoneMatch(ctx),
	})
	if err != nil && notFound(err) {
		return ErrNotFound
	}
	return s.ours(ctx, dstKey, generation, err)
}

// etagMD5 turns a single-part ETag (the hex MD5 in quotes) into base64.
func etagMD5(etag string) string {
	b, err := hex.DecodeString(strings.Trim(etag, `"`))
	if err != nil || len(b) != md5.Size {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

func notFound(err error) bool {
	var re interface{ HTTPStatusCode() int }
	var ae smithy.APIError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound ||
		errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey")
}

// Delete implements Deleter.
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil && notFound(err) {
		return nil
	}
	return err
}

// ListPage implements Registry.
func (s *S3) ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]string, error) {
	in := &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix, MaxKeys: aws.Int32(int32(min(max(limit, 1), 1000)))} //nolint:gosec // clamped to 1000
	if startAfter != "" {
		in.StartAfter = &startAfter
	}
	out, err := s.client.ListObjectsV2(ctx, in)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(out.Contents))
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys, nil
}

// SignGet implements Blobs.
func (s *S3) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.SignGetWithDisposition(ctx, key, ttl, "")
}

// SignGetWithDisposition implements DispositionSigner.
func (s *S3) SignGetWithDisposition(ctx context.Context, key string, ttl time.Duration, contentDisposition string) (string, error) {
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if contentDisposition != "" {
		in.ResponseContentDisposition = aws.String(contentDisposition)
	}
	req, err := s.signer.PresignGetObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return req.URL, nil
}

// Open implements Opener.
func (s *S3) Open(ctx context.Context, key string, info Info, start, length int64) (io.ReadCloser, error) {
	if length == 0 {
		return http.NoBody, nil
	}
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if length != info.Size {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", start, start+length-1))
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		var re interface{ HTTPStatusCode() int }
		switch {
		case notFound(err):
			return nil, ErrNotFound
		case errors.As(err, &re) && re.HTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable:
			return nil, errChanged // it is shorter now
		}
		return nil, fmt.Errorf("store: %w", err)
	}
	same := aws.ToString(out.ETag) == info.ETag && out.Metadata[generationKey] == info.Generation
	// A file that isn't registered has no generation that tells it from an equal one.
	if info.Generation == "" && !aws.ToTime(out.LastModified).Equal(info.Written) {
		same = false
	}
	if got := aws.ToInt64(out.ContentLength); !same || got != length {
		_ = out.Body.Close()
		if same {
			return nil, fmt.Errorf("store: %d bytes, asked for %d", got, length)
		}
		return nil, errChanged
	}
	return out.Body, nil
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
