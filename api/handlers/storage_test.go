package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/linesmerrill/police-cad-api/api/imagestorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePresigner struct {
	calls []fakePresignCall
	err   error
}

type fakePresignCall struct {
	key, contentType string
	size             int64
}

func (f *fakePresigner) PresignPut(_ context.Context, key, contentType string, size int64) (imagestorage.Presigned, error) {
	f.calls = append(f.calls, fakePresignCall{key, contentType, size})
	if f.err != nil {
		return imagestorage.Presigned{}, f.err
	}
	return imagestorage.Presigned{
		URL:    "https://acct.r2.cloudflarestorage.com/lpc-images/" + key + "?X-Amz-Signature=x",
		Method: http.MethodPut,
		Headers: map[string]string{
			"Content-Type":  contentType,
			"Cache-Control": imagestorage.CacheControl,
		},
		ExpiresAt: time.Now().Add(imagestorage.PresignTTL),
	}, nil
}

func r2Config() imagestorage.Config {
	return imagestorage.Config{
		Requested:       imagestorage.ProviderR2,
		AccountID:       "acct",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
		Bucket:          imagestorage.DefaultBucket,
		PublicBaseURL:   imagestorage.DefaultPublicBaseURL,
	}
}

func r2Storage() (Storage, *fakePresigner) {
	p := &fakePresigner{}
	return Storage{Config: r2Config(), Presigner: p}, p
}

func cloudinaryStorage() (Storage, *fakePresigner) {
	// R2 credentials present but the flag at its default: what production
	// looks like between phase 1 and the flip.
	cfg := r2Config()
	cfg.Requested = ""
	p := &fakePresigner{}
	return Storage{Config: cfg, Presigner: p}, p
}

func getStorageConfig(t *testing.T, s Storage) storageConfigResponse {
	t.Helper()
	rr := httptest.NewRecorder()
	s.GetStorageConfigHandler(rr, httptest.NewRequest(http.MethodGet, "/api/v1/storage/config", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"), "must never be cached, or a flip would not reach clients")
	var body storageConfigResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	return body
}

func postUploadURL(s Storage, body string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/upload-url", bytes.NewBufferString(body))
	s.CreateUploadURLHandler(rr, req)
	return rr
}

func TestStorageConfig_DefaultIsCloudinary(t *testing.T) {
	s, _ := cloudinaryStorage()
	body := getStorageConfig(t, s)
	assert.Equal(t, "cloudinary", body.Provider)
	// Shape is stable whatever the provider.
	assert.Equal(t, 800, body.ImageMaxWidth)
	assert.Equal(t, imagestorage.MaxImageBytes, body.MaxBytes["image"])
	assert.Equal(t, imagestorage.MaxMapBytes, body.MaxBytes["map"])
	assert.Equal(t, imagestorage.MaxAudioBytes, body.MaxBytes["audio"])

	// Nothing configured at all is also Cloudinary.
	body = getStorageConfig(t, Storage{Config: imagestorage.Config{}})
	assert.Equal(t, "cloudinary", body.Provider)
}

func TestStorageConfig_R2WhenFlagged(t *testing.T) {
	s, _ := r2Storage()
	body := getStorageConfig(t, s)
	assert.Equal(t, "r2", body.Provider)
	assert.Equal(t, "https://images.linespolice-cad.com", body.PublicBaseURL)
}

func TestStorageConfig_R2FlagWithoutPresignerFallsBack(t *testing.T) {
	// Flag set but the presigner could not be built: clients must stay on
	// Cloudinary rather than be sent to an endpoint that will refuse them.
	s := Storage{Config: r2Config(), Presigner: nil}
	assert.Equal(t, "cloudinary", getStorageConfig(t, s).Provider)
	assert.Equal(t, http.StatusConflict, postUploadURL(s, `{"folder":"civilians","contentType":"image/jpeg","size":10}`).Code)
}

func TestUploadURL_RefusedWhileCloudinary(t *testing.T) {
	s, p := cloudinaryStorage()
	rr := postUploadURL(s, `{"folder":"civilians","contentType":"image/jpeg","size":1000}`)
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.Empty(t, p.calls, "nothing is signed with the flag at its default")
}

var publicURLRE = regexp.MustCompile(`^https://images\.linespolice-cad\.com/civilians/[0-9a-f-]{36}\.jpg$`)

func TestUploadURL_SignsValidatedUpload(t *testing.T) {
	s, p := r2Storage()
	rr := postUploadURL(s, `{"folder":"civilians","contentType":"image/JPG","size":204800}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))

	var body uploadURLResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, "r2", body.Provider)
	assert.Equal(t, http.MethodPut, body.Method)
	assert.Regexp(t, publicURLRE, body.PublicURL)
	assert.Equal(t, "https://images.linespolice-cad.com/"+body.Key, body.PublicURL)
	assert.Equal(t, "image/jpeg", body.Headers["Content-Type"], "canonical type, not the client's spelling")
	assert.Equal(t, imagestorage.CacheControl, body.Headers["Cache-Control"])

	require.Len(t, p.calls, 1)
	assert.Equal(t, body.Key, p.calls[0].key)
	assert.Equal(t, "image/jpeg", p.calls[0].contentType)
	assert.Equal(t, int64(204800), p.calls[0].size, "the exact size is what gets signed")
}

func TestUploadURL_MapsGetTheHigherLimit(t *testing.T) {
	s, _ := r2Storage()
	twelveMiB := int64(12 * 1024 * 1024)

	rr := postUploadURL(s, `{"folder":"community-maps","contentType":"image/jpeg","size":`+itoa(twelveMiB)+`}`)
	assert.Equal(t, http.StatusOK, rr.Code, "a 12 MiB map is fine")

	rr = postUploadURL(s, `{"folder":"civilians","contentType":"image/jpeg","size":`+itoa(twelveMiB)+`}`)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, "a 12 MiB avatar is not")
}

func TestUploadURL_Rejections(t *testing.T) {
	cases := map[string]struct {
		body string
		want int
	}{
		"unknown folder":      {`{"folder":"secrets","contentType":"image/jpeg","size":10}`, http.StatusBadRequest},
		"path escape":         {`{"folder":"../x","contentType":"image/jpeg","size":10}`, http.StatusBadRequest},
		"missing folder":      {`{"contentType":"image/jpeg","size":10}`, http.StatusBadRequest},
		"svg":                 {`{"folder":"civilians","contentType":"image/svg+xml","size":10}`, http.StatusBadRequest},
		"html":                {`{"folder":"civilians","contentType":"text/html","size":10}`, http.StatusBadRequest},
		"audio in images":     {`{"folder":"civilians","contentType":"audio/mpeg","size":10}`, http.StatusBadRequest},
		"image in tones":      {`{"folder":"tones","contentType":"image/png","size":10}`, http.StatusBadRequest},
		"zero size":           {`{"folder":"civilians","contentType":"image/jpeg","size":0}`, http.StatusBadRequest},
		"negative size":       {`{"folder":"civilians","contentType":"image/jpeg","size":-1}`, http.StatusBadRequest},
		"oversize image":      {`{"folder":"civilians","contentType":"image/jpeg","size":` + itoa(imagestorage.MaxImageBytes+1) + `}`, http.StatusRequestEntityTooLarge},
		"oversize map":        {`{"folder":"community-maps","contentType":"image/jpeg","size":` + itoa(imagestorage.MaxMapBytes+1) + `}`, http.StatusRequestEntityTooLarge},
		"oversize tone":       {`{"folder":"tones","contentType":"audio/mpeg","size":` + itoa(imagestorage.MaxAudioBytes+1) + `}`, http.StatusRequestEntityTooLarge},
		"not json":            {`folder=civilians`, http.StatusBadRequest},
		"size as string":      {`{"folder":"civilians","contentType":"image/jpeg","size":"10"}`, http.StatusBadRequest},
		"oversized json body": {`{"folder":"civilians","contentType":"image/jpeg","size":10,"pad":"` + string(bytes.Repeat([]byte("a"), 5000)) + `"}`, http.StatusBadRequest},
	}
	for name, c := range cases {
		s, p := r2Storage()
		rr := postUploadURL(s, c.body)
		assert.Equal(t, c.want, rr.Code, name)
		assert.Empty(t, p.calls, name+": nothing may be signed")
	}
}

func TestUploadURL_SignerFailureIs500(t *testing.T) {
	s, p := r2Storage()
	p.err = errors.New("boom")
	rr := postUploadURL(s, `{"folder":"civilians","contentType":"image/jpeg","size":10}`)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
}

func TestUploadURL_TonesAndMaps(t *testing.T) {
	s, _ := r2Storage()
	for _, c := range []struct{ body, prefix string }{
		{`{"folder":"tones","contentType":"audio/x-wav","size":10}`, "tones/"},
		{`{"folder":"community-maps","contentType":"image/webp","size":10}`, "community-maps/"},
	} {
		rr := postUploadURL(s, c.body)
		require.Equal(t, http.StatusOK, rr.Code, c.body)
		var body uploadURLResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Regexp(t, "^"+regexp.QuoteMeta(c.prefix), body.Key)
	}
}

// The legacy endpoint must behave identically whatever IMAGE_STORAGE says:
// every released app version calls it directly.
func TestGenerateSignature_UnaffectedByStorageFlag(t *testing.T) {
	for _, mode := range []string{"", "cloudinary", "r2"} {
		t.Setenv("IMAGE_STORAGE", mode)
		t.Setenv("CLOUDINARY_API_SECRET", "test-secret")
		t.Setenv("CLOUDINARY_UPLOAD_PRESET", "ml_default")

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/generate-signature",
			bytes.NewBufferString(`{"folder":"community-maps","upload_preset":"community-maps"}`))
		CloudinaryHandler{}.GenerateSignature(rr, req)

		require.Equal(t, http.StatusOK, rr.Code, mode)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Equal(t, "community-maps", body["upload_preset"], mode)
		assert.NotEmpty(t, body["signature"], mode)
		assert.NotEmpty(t, body["timestamp"], mode)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
