package media

import (
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"strings"
)

var (
	ErrUnsupportedImageFormat = errors.New("unsupported image format")
	ErrInvalidImage           = errors.New("invalid image data")
	ErrImageTooLargePixels    = errors.New("image pixel count exceeds limit")
)

var allowedImageMIMEs = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/webp": {},
}

var allowedDecodeFormats = map[string]struct{}{
	"jpeg": {},
	"png":  {},
	"webp": {},
}

// ValidateHeader sniffs the actual MIME type from leading file bytes.
func ValidateHeader(header []byte) (string, error) {
	if len(header) == 0 {
		return "", ErrInvalidImage
	}
	raw := http.DetectContentType(header)
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", ErrUnsupportedImageFormat
	}
	mediaType = strings.ToLower(mediaType)
	if _, ok := allowedImageMIMEs[mediaType]; !ok {
		return "", ErrUnsupportedImageFormat
	}
	return mediaType, nil
}

// ValidateDimensions reads only image metadata via image.DecodeConfig before full decoding.
func ValidateDimensions(r io.Reader, maxPixels int64) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(r)
	if err != nil {
		if errors.Is(err, image.ErrFormat) {
			return image.Config{}, "", ErrUnsupportedImageFormat
		}
		return image.Config{}, "", fmt.Errorf("%w: %v", ErrInvalidImage, err)
	}

	format = strings.ToLower(format)
	if _, ok := allowedDecodeFormats[format]; !ok {
		return image.Config{}, "", ErrUnsupportedImageFormat
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return image.Config{}, "", ErrInvalidImage
	}

	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels <= 0 || pixels > maxPixels {
		return image.Config{}, "", ErrImageTooLargePixels
	}

	return cfg, format, nil
}
