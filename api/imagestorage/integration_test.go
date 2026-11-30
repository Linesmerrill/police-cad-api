package imagestorage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPresignedPutAgainstRealBucket proves the bucket enforces what the URL
// signs. Unit tests can only show the headers are signed; this shows a
// mismatched upload is actually refused.
//
// Skipped unless pointed at a real bucket, so it never runs in CI. Phase 3:
//
//	IMAGESTORAGE_IT=1 R2_ACCOUNT_ID=... R2_ACCESS_KEY_ID=... \
//	R2_SECRET_ACCESS_KEY=... R2_BUCKET=<dev bucket> \
//	R2_PUBLIC_BASE_URL=<its public URL> go test -mod=mod ./api/imagestorage/ -run RealBucket -v
//
// It writes three small objects under it-test/ and leaves them (it has no
// delete permission by design; the token is bucket-scoped to put/get).
// R2_ENDPOINT can point it at a local MinIO instead.
func TestPresignedPutAgainstRealBucket(t *testing.T) {
	if os.Getenv("IMAGESTORAGE_IT") != "1" {
		t.Skip("set IMAGESTORAGE_IT=1 and R2_* to run against a real bucket")
	}
	cfg := ConfigFromEnv()
	require.True(t, cfg.R2Configured(), "R2_* variables are incomplete")
	p, err := NewPresigner(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	body := bytes.Repeat([]byte{0xFF}, 1024)

	put := func(t *testing.T, url string, headers map[string]string, payload []byte) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(payload))
		require.NoError(t, err)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}

	t.Run("a matching upload succeeds and is served with the cache header", func(t *testing.T) {
		key := "it-test/" + time.Now().UTC().Format("20060102T150405") + "-ok.jpg"
		s, err := p.PresignPut(ctx, key, "image/jpeg", int64(len(body)))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, put(t, s.URL, s.Headers, body))

		res, err := http.Get(cfg.PublicURL(key))
		require.NoError(t, err)
		defer res.Body.Close()
		assert.Equal(t, http.StatusOK, res.StatusCode)
		assert.Equal(t, "image/jpeg", res.Header.Get("Content-Type"))
		assert.Equal(t, CacheControl, res.Header.Get("Cache-Control"))
	})

	t.Run("a different content type is refused", func(t *testing.T) {
		s, err := p.PresignPut(ctx, "it-test/type.jpg", "image/jpeg", int64(len(body)))
		require.NoError(t, err)
		h := map[string]string{"Content-Type": "text/html", "Cache-Control": CacheControl}
		assert.GreaterOrEqual(t, put(t, s.URL, h, body), 400)
	})

	t.Run("a larger body than signed is refused", func(t *testing.T) {
		s, err := p.PresignPut(ctx, "it-test/size.jpg", "image/jpeg", int64(len(body)))
		require.NoError(t, err)
		assert.GreaterOrEqual(t, put(t, s.URL, s.Headers, append(body, body...)), 400)
	})

	t.Run("a different key is refused", func(t *testing.T) {
		s, err := p.PresignPut(ctx, "it-test/a.jpg", "image/jpeg", int64(len(body)))
		require.NoError(t, err)
		other := strings.Replace(s.URL, "it-test/a.jpg", "it-test/b.jpg", 1)
		assert.GreaterOrEqual(t, put(t, other, s.Headers, body), 400)
	})
}
