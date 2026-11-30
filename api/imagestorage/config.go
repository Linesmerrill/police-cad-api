// Package imagestorage decides where clients upload images and media, and
// signs direct-to-bucket uploads when that place is Cloudflare R2.
//
// The API never handles file bytes itself, for either provider. With
// Cloudinary it signs the upload parameters (/api/v1/generate-signature, left
// exactly as it was so released app versions keep working). With R2 it hands
// out a short-lived presigned PUT URL for one object whose key, type, size and
// cache headers are fixed by the server.
//
// Which one clients use is decided here, server side, and published at
// GET /api/v1/storage/config. Flipping IMAGE_STORAGE therefore needs no
// client release: the website and the app ask before every upload.
package imagestorage

import (
	"os"
	"strings"
)

const (
	// ProviderCloudinary is the default and the fallback for anything else.
	ProviderCloudinary = "cloudinary"
	// ProviderR2 is Cloudflare R2.
	ProviderR2 = "r2"

	// DefaultBucket and DefaultPublicBaseURL are the production values, so
	// prod needs only the credentials. Both can be overridden for dev/test.
	DefaultBucket        = "lpc-images"
	DefaultPublicBaseURL = "https://images.linespolice-cad.com"
)

// Config is everything the storage decision depends on. Read once at startup:
// a Heroku config-var change restarts the dyno, so there is nothing to watch.
type Config struct {
	// Requested is IMAGE_STORAGE as set, lowercased. Not what clients get:
	// see Provider.
	Requested string

	AccountID       string
	AccessKeyID     string
	SecretAccessKey string
	Bucket          string
	PublicBaseURL   string
	// Endpoint overrides the S3 endpoint derived from AccountID. Only for
	// local testing against an S3-compatible server; empty in production.
	Endpoint string
}

// ConfigFromEnv reads the storage settings from the environment.
func ConfigFromEnv() Config {
	c := Config{
		Requested:       strings.ToLower(strings.TrimSpace(os.Getenv("IMAGE_STORAGE"))),
		AccountID:       strings.TrimSpace(os.Getenv("R2_ACCOUNT_ID")),
		AccessKeyID:     strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID")),
		SecretAccessKey: strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY")),
		Bucket:          strings.TrimSpace(os.Getenv("R2_BUCKET")),
		PublicBaseURL:   strings.TrimSpace(os.Getenv("R2_PUBLIC_BASE_URL")),
		Endpoint:        strings.TrimSpace(os.Getenv("R2_ENDPOINT")),
	}
	if c.Bucket == "" {
		c.Bucket = DefaultBucket
	}
	if c.PublicBaseURL == "" {
		c.PublicBaseURL = DefaultPublicBaseURL
	}
	c.PublicBaseURL = strings.TrimRight(c.PublicBaseURL, "/")
	return c
}

// R2Configured reports whether there is enough to sign an R2 upload.
func (c Config) R2Configured() bool {
	hasEndpoint := c.AccountID != "" || c.Endpoint != ""
	return hasEndpoint && c.AccessKeyID != "" && c.SecretAccessKey != "" &&
		c.Bucket != "" && c.PublicBaseURL != ""
}

// Provider is where clients should upload right now.
//
// R2 only when it is both asked for and fully configured. Every other case —
// unset, a typo, or "r2" with a credential missing — is Cloudinary, which is
// what every client did before this existed. A half-finished config change
// therefore can never leave people unable to upload.
func (c Config) Provider() string {
	if c.Requested == ProviderR2 && c.R2Configured() {
		return ProviderR2
	}
	return ProviderCloudinary
}

// Misconfigured reports that R2 was asked for but cannot be used, so the
// caller can say so loudly at startup instead of silently serving Cloudinary.
func (c Config) Misconfigured() bool {
	return c.Requested == ProviderR2 && !c.R2Configured()
}

// UnknownValue reports an IMAGE_STORAGE value that is neither provider.
func (c Config) UnknownValue() bool {
	return c.Requested != "" && c.Requested != ProviderR2 && c.Requested != ProviderCloudinary
}

// PublicURL is the address an object is served from once uploaded.
func (c Config) PublicURL(key string) string {
	return c.PublicBaseURL + "/" + key
}
