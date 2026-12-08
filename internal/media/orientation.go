package media

import (
	"fmt"
	"image"
	"io"

	"github.com/disintegration/imaging"
)

// DecodeWithOrientation decodes the image and normalizes pixel orientation using EXIF metadata.
func DecodeWithOrientation(r io.Reader) (image.Image, error) {
	img, err := imaging.Decode(r, imaging.AutoOrientation(true))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidImage, err)
	}
	return img, nil
}
