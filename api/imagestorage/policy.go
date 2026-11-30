package imagestorage

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	mib = 1024 * 1024

	// MaxImageBytes is the ceiling for ordinary images: avatars, records,
	// community and department art, events, promotions. Clients already refuse
	// anything over 5 MB before uploading, and in R2 mode they also scale to
	// ImageMaxWidth first, so a real upload is a small fraction of this.
	MaxImageBytes int64 = 5 * mib

	// MaxMapBytes is the separate, higher ceiling for community maps, which
	// are kept at full resolution. Both map compressors (website
	// public/js/image-compress.js, app services/imageCompress.js) aim for
	// 10 MiB at their highest setting; the extra room is for the rare case
	// where their 12-step shrink loop stops just above that.
	MaxMapBytes int64 = 15 * mib

	// MaxAudioBytes is the ceiling for custom tones, matching the website's
	// existing 2 MB check.
	MaxAudioBytes int64 = 2 * mib

	// ImageMaxWidth is what Cloudinary's ml_default preset does to every
	// non-map upload (c_scale,w_800 + q_auto). Clients reproduce it before an
	// R2 upload, downscaling only: R2 stores the bytes exactly as sent.
	ImageMaxWidth = 800

	// CacheControl is stored on every object. Keys are random UUIDs and an
	// object is never rewritten under the same key, so it can be cached
	// forever by browsers and Cloudflare alike.
	CacheControl = "public, max-age=31536000, immutable"
)

// Kind is what a folder holds.
type Kind string

const (
	KindImage Kind = "image"
	KindMap   Kind = "map"
	KindAudio Kind = "audio"
)

// imageTypes and audioTypes map every accepted Content-Type to the canonical
// type that is signed and stored, and the file extension used in the key. The
// extension always comes from the type, never from a client-supplied name.
var imageTypes = map[string]typeInfo{
	"image/jpeg": {"image/jpeg", "jpg"},
	"image/jpg":  {"image/jpeg", "jpg"},
	"image/png":  {"image/png", "png"},
	"image/webp": {"image/webp", "webp"},
	"image/gif":  {"image/gif", "gif"},
}

// Maps are re-encoded by the map compressor (JPEG), or passed through when the
// original is already small enough, so the same three still-image formats the
// map pickers accept. No GIF: neither map picker accepts one.
var mapTypes = map[string]typeInfo{
	"image/jpeg": {"image/jpeg", "jpg"},
	"image/jpg":  {"image/jpeg", "jpg"},
	"image/png":  {"image/png", "png"},
	"image/webp": {"image/webp", "webp"},
}

// The website's tone picker accepts mp3, wav and ogg. Browsers disagree on how
// they label the first two, so every common spelling is accepted and stored
// under one canonical type.
var audioTypes = map[string]typeInfo{
	"audio/mpeg":     {"audio/mpeg", "mp3"},
	"audio/mp3":      {"audio/mpeg", "mp3"},
	"audio/wav":      {"audio/wav", "wav"},
	"audio/x-wav":    {"audio/wav", "wav"},
	"audio/wave":     {"audio/wav", "wav"},
	"audio/vnd.wave": {"audio/wav", "wav"},
	"audio/ogg":      {"audio/ogg", "ogg"},
}

type typeInfo struct {
	contentType string
	ext         string
}

// folders is the complete list of places an upload may go. Each existing
// Cloudinary folder that still receives uploads is here under the same name,
// so the backfill can keep objects in the same place. Anything not listed is
// refused: a client cannot invent a prefix.
var folders = map[string]Kind{
	"civilians":            KindImage,
	"vehicles":             KindImage,
	"firearms":             KindImage,
	"communities":          KindImage,
	"community-promotions": KindImage,
	"departments":          KindImage,
	"events":               KindImage,
	"profile-pictures":     KindImage,
	"feature-requests":     KindImage,
	"content-creators":     KindImage,
	// The mobile app's catch-all, used only when a screen does not say.
	"lpc_app":        KindImage,
	"community-maps": KindMap,
	"tones":          KindAudio,
}

// Errors returned by Validate. The handler maps them to status codes.
var (
	ErrUnknownFolder   = errors.New("unknown upload folder")
	ErrUnsupportedType = errors.New("unsupported content type")
	ErrEmpty           = errors.New("file is empty")
	ErrTooLarge        = errors.New("file is too large")
)

// Upload is one validated upload request.
type Upload struct {
	Folder      string
	Kind        Kind
	ContentType string // canonical
	Ext         string
	Size        int64
}

// Validate checks a requested upload against the folder's rules and returns
// it with the canonical content type. size is the exact byte count the client
// will send; it is signed into the URL, so it must be the real one.
func Validate(folder, contentType string, size int64) (Upload, error) {
	folder = strings.TrimSpace(folder)
	kind, ok := folders[folder]
	if !ok {
		return Upload{}, fmt.Errorf("%w: %q", ErrUnknownFolder, folder)
	}

	// Ignore parameters such as "; charset=binary" that some pickers append.
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	info, ok := typesFor(kind)[ct]
	if !ok {
		return Upload{}, fmt.Errorf("%w: %q for %s", ErrUnsupportedType, contentType, folder)
	}

	if size <= 0 {
		return Upload{}, ErrEmpty
	}
	if max := MaxBytes(kind); size > max {
		return Upload{}, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, max)
	}

	return Upload{Folder: folder, Kind: kind, ContentType: info.contentType, Ext: info.ext, Size: size}, nil
}

func typesFor(k Kind) map[string]typeInfo {
	switch k {
	case KindMap:
		return mapTypes
	case KindAudio:
		return audioTypes
	default:
		return imageTypes
	}
}

// MaxBytes is the size ceiling for a kind of upload.
func MaxBytes(k Kind) int64 {
	switch k {
	case KindMap:
		return MaxMapBytes
	case KindAudio:
		return MaxAudioBytes
	default:
		return MaxImageBytes
	}
}

// Key is the object key for an upload: <folder>/<uuid>.<ext>. A fresh random
// name every time, so an object is never overwritten and can be cached forever.
func (u Upload) Key() string {
	return u.Folder + "/" + uuid.NewString() + "." + u.Ext
}
