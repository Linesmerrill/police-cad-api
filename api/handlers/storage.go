package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/linesmerrill/police-cad-api/api/imagestorage"
	"github.com/linesmerrill/police-cad-api/config"
	"go.uber.org/zap"
)

// Storage tells clients where to upload images and media, and signs direct
// uploads to Cloudflare R2 when that is the answer.
//
// The Cloudinary path (/api/v1/generate-signature) is untouched and stays
// available whatever the setting, because released app versions call it
// directly and will keep doing so.
type Storage struct {
	Config imagestorage.Config
	// Presigner is nil when R2 is not configured.
	Presigner imagestorage.Presigner
}

// NewStorage builds the handler from the environment and logs the decision,
// so a deploy's logs say plainly which provider clients are being sent to.
func NewStorage() Storage {
	cfg := imagestorage.ConfigFromEnv()
	s := Storage{Config: cfg}
	if cfg.R2Configured() {
		p, err := imagestorage.NewPresigner(cfg)
		if err != nil {
			zap.S().Errorw("image storage: could not build R2 presigner", "error", err)
		} else {
			s.Presigner = p
		}
	}
	switch {
	case cfg.Misconfigured():
		zap.S().Errorw("image storage: IMAGE_STORAGE=r2 but R2 is not fully configured; serving cloudinary",
			"bucket", cfg.Bucket, "publicBaseUrl", cfg.PublicBaseURL)
	case cfg.UnknownValue():
		zap.S().Errorw("image storage: unknown IMAGE_STORAGE value; serving cloudinary", "value", cfg.Requested)
	}
	zap.S().Infow("image storage provider", "provider", s.provider())
	return s
}

// provider is the effective answer: R2 only when the flag says so AND a
// presigner exists.
func (s Storage) provider() string {
	if s.Config.Provider() == imagestorage.ProviderR2 && s.Presigner != nil {
		return imagestorage.ProviderR2
	}
	return imagestorage.ProviderCloudinary
}

// storageConfigResponse is what clients read before every upload.
type storageConfigResponse struct {
	Provider string `json:"provider"`
	// The rest only matter for R2, but are always present so a client can
	// rely on the shape.
	PublicBaseURL string           `json:"publicBaseUrl"`
	ImageMaxWidth int              `json:"imageMaxWidth"`
	MaxBytes      map[string]int64 `json:"maxBytes"`
}

// GetStorageConfigHandler reports which storage clients should upload to.
//
// GET /api/v1/storage/config
//
// Read before each upload, so flipping IMAGE_STORAGE reaches the website and
// every installed app without a release. Not cached by intermediaries, for
// the same reason.
func (s Storage) GetStorageConfigHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, storageConfigResponse{
		Provider:      s.provider(),
		PublicBaseURL: s.Config.PublicBaseURL,
		ImageMaxWidth: imagestorage.ImageMaxWidth,
		MaxBytes: map[string]int64{
			string(imagestorage.KindImage): imagestorage.MaxImageBytes,
			string(imagestorage.KindMap):   imagestorage.MaxMapBytes,
			string(imagestorage.KindAudio): imagestorage.MaxAudioBytes,
		},
	})
}

type uploadURLRequest struct {
	Folder      string `json:"folder"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
}

type uploadURLResponse struct {
	Provider  string            `json:"provider"`
	Method    string            `json:"method"`
	UploadURL string            `json:"uploadUrl"`
	Headers   map[string]string `json:"headers"`
	Key       string            `json:"key"`
	PublicURL string            `json:"publicUrl"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

// maxUploadURLBody caps the JSON request; the real one is under 200 bytes.
const maxUploadURLBody = 4 * 1024

// CreateUploadURLHandler signs a single direct upload to R2.
//
// POST /api/v1/storage/upload-url
// Body: {"folder": "civilians", "contentType": "image/jpeg", "size": 123456}
//
// The key (<folder>/<uuid>.<ext>), the content type, the exact size and an
// immutable Cache-Control are all fixed here and signed into the URL, so the
// client cannot store anything other than what was approved. The client sends
// the returned headers on the PUT, then saves publicUrl wherever it would have
// saved the Cloudinary secure_url.
//
// Only answers while R2 is the active provider. With the flag at its default
// this endpoint refuses every request, so merging it changes nothing.
func (s Storage) CreateUploadURLHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if s.provider() != imagestorage.ProviderR2 {
		config.InfoStatus("uploads are going to cloudinary; read /api/v1/storage/config", http.StatusConflict, w, nil)
		return
	}

	var req uploadURLRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUploadURLBody))
	if err := dec.Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}

	upload, err := imagestorage.Validate(req.Folder, req.ContentType, req.Size)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, imagestorage.ErrTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		config.ErrorStatus("upload not allowed", status, w, err)
		return
	}

	key := upload.Key()
	signed, err := s.Presigner.PresignPut(r.Context(), key, upload.ContentType, upload.Size)
	if err != nil {
		config.ErrorStatus("failed to sign upload", http.StatusInternalServerError, w, err)
		return
	}

	writeJSON(w, http.StatusOK, uploadURLResponse{
		Provider:  imagestorage.ProviderR2,
		Method:    signed.Method,
		UploadURL: signed.URL,
		Headers:   signed.Headers,
		Key:       key,
		PublicURL: s.Config.PublicURL(key),
		ExpiresAt: signed.ExpiresAt,
	})
}
