package media

import (
	"fmt"
	"image"
	"io"

	"github.com/gen2brain/webp"
)

const DefaultWebPQuality = 80

// EncodeWebP encodes pixel data to WebP using gen2brain/webp, dropping EXIF/GPS metadata.
func EncodeWebP(w io.Writer, img image.Image, quality int) error {
	if quality <= 0 || quality > 100 {
		quality = DefaultWebPQuality
	}
	opts := webp.Options{
		Quality:  quality,
		Lossless: false,
	}
	if err := webp.Encode(w, img, opts); err != nil {
		return fmt.Errorf("encode webp: %w", err)
	}
	return nil
}
