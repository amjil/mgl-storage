package media

import (
	"image"

	"github.com/disintegration/imaging"
)

// ResizeMaxEdge scales img down preserving aspect ratio so its longest edge fits within maxEdge.
func ResizeMaxEdge(img image.Image, maxEdge int) image.Image {
	if maxEdge <= 0 {
		return img
	}
	bounds := img.Bounds()
	if bounds.Dx() <= maxEdge && bounds.Dy() <= maxEdge {
		return img
	}
	return imaging.Fit(img, maxEdge, maxEdge, imaging.Lanczos)
}
