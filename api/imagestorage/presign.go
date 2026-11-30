package imagestorage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// PresignTTL is how long an upload URL stays usable. Long enough for a slow
// phone connection to finish a full-size map, short enough that a leaked URL
// is useless soon after.
const PresignTTL = 15 * time.Minute

// Presigned is a ready-to-use direct upload.
type Presigned struct {
	URL    string
	Method string
	// Headers the client must send exactly as given. They are part of the
	// signature, so the bucket refuses the upload if any differ.
	Headers   map[string]string
	ExpiresAt time.Time
}

// Presigner signs one PUT of a known key, type and size.
type Presigner interface {
	PresignPut(ctx context.Context, key, contentType string, size int64) (Presigned, error)
}

// ErrNotConfigured means R2 credentials are missing.
var ErrNotConfigured = errors.New("R2 storage is not configured")

type s3Presigner struct {
	client *s3.PresignClient
	bucket string
}

// NewPresigner builds a presigner for the configured bucket. It makes no
// network calls: signing is local.
func NewPresigner(c Config) (Presigner, error) {
	if !c.R2Configured() {
		return nil, ErrNotConfigured
	}
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", c.AccountID)
	}
	client := s3.New(s3.Options{
		Region:       "auto", // R2 ignores regions; SigV4 still needs one
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, ""),
		UsePathStyle: true,
		// Recent SDKs add a CRC32 checksum to every PutObject by default. In a
		// presigned URL that would become a header the browser cannot compute,
		// and every upload would fail. Only checksum when an API demands it.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &s3Presigner{client: s3.NewPresignClient(client), bucket: c.Bucket}, nil
}

func (p *s3Presigner) PresignPut(ctx context.Context, key, contentType string, size int64) (Presigned, error) {
	req, err := p.client.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(p.bucket),
		Key:    aws.String(key),
		// Content-Type, Content-Length and Cache-Control are all signed: the
		// bucket rejects a PUT whose type or size differs from what was
		// validated, and every object carries the immutable cache header.
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(size),
		CacheControl:  aws.String(CacheControl),
	}, s3.WithPresignExpires(PresignTTL))
	if err != nil {
		return Presigned{}, err
	}

	// The browser sets Content-Length itself (it may not be set by script),
	// and it equals the file's size, so only the other two are returned.
	headers := map[string]string{
		"Content-Type":  contentType,
		"Cache-Control": CacheControl,
	}
	method := req.Method
	if method == "" {
		method = http.MethodPut
	}
	return Presigned{
		URL:       req.URL,
		Method:    method,
		Headers:   headers,
		ExpiresAt: time.Now().Add(PresignTTL).UTC(),
	}, nil
}
