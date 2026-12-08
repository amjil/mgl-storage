package media

import "image"

// GenerateThumbnail scales img down to fit the thumbnail longest-edge constraint.
func GenerateThumbnail(img image.Image, maxEdge int) image.Image {
	return ResizeMaxEdge(img, maxEdge)
}
