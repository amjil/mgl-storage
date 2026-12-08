package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"io"
	"os"

	"mgl-storage/internal/model"
)

type ProcessorConfig struct {
	MaxPixels        int64
	MediumMaxEdge    int
	ThumbnailMaxEdge int
	WebPQuality      int
	TempDir          string
}

type EncodedVariant struct {
	VariantType string
	TempPath    string
	MimeType    string
	FileSize    int64
	Width       int
	Height      int
	SHA256      string
}

type ProcessedImage struct {
	OriginalWidth  int
	OriginalHeight int
	Variants       []EncodedVariant
}

// Cleanup removes temporary variant files produced during processing.
func (p *ProcessedImage) Cleanup() {
	if p == nil {
		return
	}
	for _, v := range p.Variants {
		if v.TempPath != "" {
			_ = os.Remove(v.TempPath)
		}
	}
}

type Processor struct {
	cfg ProcessorConfig
}

func NewProcessor(cfg ProcessorConfig) *Processor {
	if cfg.WebPQuality <= 0 {
		cfg.WebPQuality = DefaultWebPQuality
	}
	return &Processor{cfg: cfg}
}

// Process enforces DecodeConfig pixel checks, corrects EXIF orientation, and writes medium/thumbnail WebP files.
func (p *Processor) Process(ctx context.Context, src *os.File) (*ProcessedImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 1. Pre-check dimensions before allocating full pixel buffers.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind source image: %w", err)
	}
	if _, _, err := ValidateDimensions(src, p.cfg.MaxPixels); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 2. Decode image and apply EXIF orientation transforms.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind source image for decode: %w", err)
	}
	decoded, err := DecodeWithOrientation(src)
	if err != nil {
		return nil, err
	}

	origBounds := decoded.Bounds()
	origW, origH := origBounds.Dx(), origBounds.Dy()
	if origW <= 0 || origH <= 0 {
		return nil, ErrInvalidImage
	}
	if int64(origW)*int64(origH) > p.cfg.MaxPixels {
		return nil, ErrImageTooLargePixels
	}

	res := &ProcessedImage{
		OriginalWidth:  origW,
		OriginalHeight: origH,
		Variants:       make([]EncodedVariant, 0, 2),
	}

	// 3. Encode medium variant.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mediumImg := ResizeMaxEdge(decoded, p.cfg.MediumMaxEdge)
	mediumVariant, err := p.encodeToTempFile(model.VariantMedium, mediumImg)
	if err != nil {
		res.Cleanup()
		return nil, err
	}
	res.Variants = append(res.Variants, mediumVariant)

	// 4. Encode thumbnail variant (downscale from medium when possible to reduce CPU work).
	if err := ctx.Err(); err != nil {
		res.Cleanup()
		return nil, err
	}
	thumbSrc := decoded
	if p.cfg.MediumMaxEdge >= p.cfg.ThumbnailMaxEdge {
		thumbSrc = mediumImg
	}
	thumbImg := GenerateThumbnail(thumbSrc, p.cfg.ThumbnailMaxEdge)
	thumbVariant, err := p.encodeToTempFile(model.VariantThumbnail, thumbImg)
	if err != nil {
		res.Cleanup()
		return nil, err
	}
	res.Variants = append(res.Variants, thumbVariant)

	return res, nil
}

func (p *Processor) encodeToTempFile(variantType string, img image.Image) (EncodedVariant, error) {
	tmpFile, err := os.CreateTemp(p.cfg.TempDir, "image-variant-*")
	if err != nil {
		return EncodedVariant{}, fmt.Errorf("create variant temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	cleanupOnErr := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmpFile.Chmod(0o600); err != nil {
		cleanupOnErr()
		return EncodedVariant{}, fmt.Errorf("chmod variant temp file: %w", err)
	}

	hasher := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(tmpFile, hasher)}

	if err := EncodeWebP(cw, img, p.cfg.WebPQuality); err != nil {
		cleanupOnErr()
		return EncodedVariant{}, err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return EncodedVariant{}, fmt.Errorf("close variant temp file: %w", err)
	}

	bounds := img.Bounds()
	return EncodedVariant{
		VariantType: variantType,
		TempPath:    tmpPath,
		MimeType:    "image/webp",
		FileSize:    cw.n,
		Width:       bounds.Dx(),
		Height:      bounds.Dy(),
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
