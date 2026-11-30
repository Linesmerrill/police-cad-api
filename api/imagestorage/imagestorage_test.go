package imagestorage

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fullR2 = Config{
	Requested:       ProviderR2,
	AccountID:       "acct",
	AccessKeyID:     "AKID",
	SecretAccessKey: "SECRET",
	Bucket:          DefaultBucket,
	PublicBaseURL:   DefaultPublicBaseURL,
}

func TestProviderDefaultsToCloudinary(t *testing.T) {
	cases := map[string]Config{
		"unset":                   {},
		"explicit cloudinary":     {Requested: ProviderCloudinary},
		"typo":                    {Requested: "r3"},
		"cloudinary with R2 keys": func() Config { c := fullR2; c.Requested = ProviderCloudinary; return c }(),
	}
	for name, c := range cases {
		assert.Equal(t, ProviderCloudinary, c.Provider(), name)
	}
}

func TestProviderR2OnlyWhenFullyConfigured(t *testing.T) {
	assert.Equal(t, ProviderR2, fullR2.Provider())
	assert.False(t, fullR2.Misconfigured())

	// Every missing piece falls back to Cloudinary and is reported.
	for field, mutate := range map[string]func(*Config){
		"account":   func(c *Config) { c.AccountID = "" },
		"key id":    func(c *Config) { c.AccessKeyID = "" },
		"secret":    func(c *Config) { c.SecretAccessKey = "" },
		"bucket":    func(c *Config) { c.Bucket = "" },
		"publicURL": func(c *Config) { c.PublicBaseURL = "" },
	} {
		c := fullR2
		mutate(&c)
		assert.Equal(t, ProviderCloudinary, c.Provider(), field)
		assert.True(t, c.Misconfigured(), field)
	}

	// An explicit endpoint stands in for the account id (local S3 testing).
	c := fullR2
	c.AccountID = ""
	c.Endpoint = "http://127.0.0.1:9000"
	assert.Equal(t, ProviderR2, c.Provider())
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("IMAGE_STORAGE", "  R2 ")
	t.Setenv("R2_ACCOUNT_ID", "acct")
	t.Setenv("R2_ACCESS_KEY_ID", "AKID")
	t.Setenv("R2_SECRET_ACCESS_KEY", "SECRET")
	t.Setenv("R2_BUCKET", "")
	t.Setenv("R2_PUBLIC_BASE_URL", "")
	t.Setenv("R2_ENDPOINT", "")

	c := ConfigFromEnv()
	assert.Equal(t, ProviderR2, c.Requested, "value is normalised")
	assert.Equal(t, DefaultBucket, c.Bucket)
	assert.Equal(t, DefaultPublicBaseURL, c.PublicBaseURL)
	assert.Equal(t, ProviderR2, c.Provider())

	t.Setenv("R2_PUBLIC_BASE_URL", "https://cdn.example.test/")
	assert.Equal(t, "https://cdn.example.test/a/b.jpg", ConfigFromEnv().PublicURL("a/b.jpg"),
		"a trailing slash on the base must not double up")

	t.Setenv("IMAGE_STORAGE", "")
	assert.Equal(t, ProviderCloudinary, ConfigFromEnv().Provider(), "unset is cloudinary")
}

func TestUnknownValue(t *testing.T) {
	assert.False(t, Config{}.UnknownValue())
	assert.False(t, Config{Requested: "cloudinary"}.UnknownValue())
	assert.False(t, Config{Requested: "r2"}.UnknownValue())
	assert.True(t, Config{Requested: "s3"}.UnknownValue())
}

func TestValidateAcceptsEveryKnownFolder(t *testing.T) {
	for folder, kind := range folders {
		ct := "image/jpeg"
		if kind == KindAudio {
			ct = "audio/mpeg"
		}
		u, err := Validate(folder, ct, 1000)
		require.NoError(t, err, folder)
		assert.Equal(t, kind, u.Kind, folder)
	}
}

func TestValidateRefusesUnknownFolders(t *testing.T) {
	// "https:" and "maps" are legacy Cloudinary folders that nothing should
	// write to again; the others are attempts to escape the folder scheme.
	for _, folder := range []string{"", "https:", "maps", "../civilians", "civilians/sub", "Civilians", "random"} {
		_, err := Validate(folder, "image/jpeg", 1000)
		assert.ErrorIs(t, err, ErrUnknownFolder, folder)
	}
}

func TestValidateCanonicalisesTypes(t *testing.T) {
	cases := []struct {
		folder, in, wantType, wantExt string
	}{
		{"civilians", "image/jpeg", "image/jpeg", "jpg"},
		{"civilians", "IMAGE/JPG", "image/jpeg", "jpg"},
		{"civilians", "image/png; charset=binary", "image/png", "png"},
		{"events", "image/webp", "image/webp", "webp"},
		{"communities", "image/gif", "image/gif", "gif"},
		{"community-maps", "image/jpeg", "image/jpeg", "jpg"},
		{"community-maps", "image/png", "image/png", "png"},
		{"tones", "audio/mp3", "audio/mpeg", "mp3"},
		{"tones", "audio/x-wav", "audio/wav", "wav"},
		{"tones", "audio/ogg", "audio/ogg", "ogg"},
	}
	for _, c := range cases {
		u, err := Validate(c.folder, c.in, 10)
		require.NoError(t, err, c.in)
		assert.Equal(t, c.wantType, u.ContentType, c.in)
		assert.Equal(t, c.wantExt, u.Ext, c.in)
	}
}

func TestValidateRefusesWrongTypeForFolder(t *testing.T) {
	cases := [][2]string{
		{"civilians", "image/svg+xml"}, // scriptable
		{"civilians", "text/html"},
		{"civilians", "application/octet-stream"},
		{"civilians", "audio/mpeg"},
		{"community-maps", "image/gif"},
		{"tones", "image/jpeg"},
		{"tones", "video/mp4"},
		{"civilians", ""},
	}
	for _, c := range cases {
		_, err := Validate(c[0], c[1], 10)
		assert.ErrorIs(t, err, ErrUnsupportedType, c[0]+" "+c[1])
	}
}

func TestValidateSizeLimitsPerKind(t *testing.T) {
	_, err := Validate("civilians", "image/jpeg", 0)
	assert.ErrorIs(t, err, ErrEmpty)
	_, err = Validate("civilians", "image/jpeg", -5)
	assert.ErrorIs(t, err, ErrEmpty)

	limits := []struct {
		folder, ct string
		max        int64
	}{
		{"civilians", "image/jpeg", MaxImageBytes},
		{"community-maps", "image/jpeg", MaxMapBytes},
		{"tones", "audio/mpeg", MaxAudioBytes},
	}
	for _, l := range limits {
		_, err := Validate(l.folder, l.ct, l.max)
		assert.NoError(t, err, "exactly the limit is allowed: "+l.folder)
		_, err = Validate(l.folder, l.ct, l.max+1)
		assert.ErrorIs(t, err, ErrTooLarge, "one byte over: "+l.folder)
	}

	assert.Greater(t, MaxMapBytes, MaxImageBytes, "maps get the higher limit")
	assert.GreaterOrEqual(t, MaxMapBytes, int64(10*mib), "maps must fit the compressors' 10 MiB ceiling")
}

var keyRE = regexp.MustCompile(`^([a-z_-]+)/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.([a-z0-9]+)$`)

func TestKeyShapeAndUniqueness(t *testing.T) {
	u, err := Validate("community-maps", "image/png", 10)
	require.NoError(t, err)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		k := u.Key()
		m := keyRE.FindStringSubmatch(k)
		require.NotNil(t, m, k)
		assert.Equal(t, "community-maps", m[1])
		assert.Equal(t, "png", m[2])
		assert.False(t, seen[k], "keys never repeat")
		seen[k] = true
	}
}

func TestNewPresignerRequiresConfig(t *testing.T) {
	_, err := NewPresigner(Config{})
	assert.True(t, errors.Is(err, ErrNotConfigured))
}

func TestPresignSignsTypeSizeAndCacheHeaders(t *testing.T) {
	p, err := NewPresigner(fullR2)
	require.NoError(t, err)

	got, err := p.PresignPut(context.Background(), "civilians/abc.jpg", "image/jpeg", 12345)
	require.NoError(t, err)

	u, err := url.Parse(got.URL)
	require.NoError(t, err)
	assert.Equal(t, "https", u.Scheme)
	assert.Equal(t, "acct.r2.cloudflarestorage.com", u.Host)
	assert.Equal(t, "/lpc-images/civilians/abc.jpg", u.Path, "path-style: bucket then key")
	assert.Equal(t, "PUT", got.Method)

	q := u.Query()
	signed := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	// These four, and nothing the browser could not produce. A checksum
	// header here would make every browser upload fail.
	assert.ElementsMatch(t, []string{"cache-control", "content-length", "content-type", "host"}, signed)
	assert.Equal(t, "900", q.Get("X-Amz-Expires"))
	for k := range q {
		assert.NotContains(t, strings.ToLower(k), "checksum", "no checksum parameter may be signed")
	}

	assert.Equal(t, map[string]string{
		"Content-Type":  "image/jpeg",
		"Cache-Control": "public, max-age=31536000, immutable",
	}, got.Headers)
}

func TestPresignHonoursEndpointOverride(t *testing.T) {
	c := fullR2
	c.Endpoint = "http://127.0.0.1:9000"
	p, err := NewPresigner(c)
	require.NoError(t, err)
	got, err := p.PresignPut(context.Background(), "tones/x.mp3", "audio/mpeg", 1)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got.URL, "http://127.0.0.1:9000/lpc-images/tones/x.mp3?"), got.URL)
}
