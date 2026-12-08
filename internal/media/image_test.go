package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"sync"
	"testing"

	"mgl-storage/internal/model"
)

func makeTestImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(w, 1)),
				G: uint8((y * 255) / max(h, 1)),
				B: 120,
				A: 255,
			})
		}
	}
	return img
}

func writeTempBytes(t *testing.T, dir string, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(dir, "test-img-*")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	t.Cleanup(func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	})
	return f
}

// injectEXIFOrientation6 inserts an APP1 EXIF segment with Orientation=6 (90 CW) right after JPEG SOI.
func injectEXIFOrientation6(jpegBytes []byte) []byte {
	exifSegment := []byte{
		0xFF, 0xE1, // APP1 marker
		0x00, 0x22, // Segment length (34 bytes)
		'E', 'x', 'i', 'f', 0x00, 0x00,
		'I', 'I', // Little-endian TIFF header
		0x2A, 0x00, // TIFF magic 42
		0x08, 0x00, 0x00, 0x00, // IFD0 offset = 8
		0x01, 0x00, // 1 IFD entry
		0x12, 0x01, // Tag 0x0112 (Orientation)
		0x03, 0x00, // Type SHORT
		0x01, 0x00, 0x00, 0x00, // Count 1
		0x06, 0x00, 0x00, 0x00, // Value 6 (Rotate 90 CW)
		0x00, 0x00, 0x00, 0x00, // Next IFD offset = 0
	}
	out := make([]byte, 0, len(jpegBytes)+len(exifSegment))
	out = append(out, jpegBytes[:2]...) // SOI (FF D8)
	out = append(out, exifSegment...)
	out = append(out, jpegBytes[2:]...)
	return out
}

func TestProcessor_JPEG_EXIFOrientationAndStrip(t *testing.T) {
	tmpDir := t.TempDir()

	// Stored pixels are 1600x800; EXIF Orientation=6 represents portrait 800x1600.
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, makeTestImage(1600, 800), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	withEXIF := injectEXIFOrientation6(buf.Bytes())

	src := writeTempBytes(t, tmpDir, withEXIF)
	proc := NewProcessor(ProcessorConfig{
		MaxPixels:        20_000_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		WebPQuality:      80,
		TempDir:          tmpDir,
	})

	res, err := proc.Process(context.Background(), src)
	if err != nil {
		t.Fatalf("process failed: %v", err)
	}
	defer res.Cleanup()

	if res.OriginalWidth != 800 || res.OriginalHeight != 1600 {
		t.Fatalf("want EXIF-corrected original 800x1600, got %dx%d", res.OriginalWidth, res.OriginalHeight)
	}
	if len(res.Variants) != 2 {
		t.Fatalf("want 2 variants, got %d", len(res.Variants))
	}

	variantsByType := make(map[string]EncodedVariant)
	for _, v := range res.Variants {
		variantsByType[v.VariantType] = v
		raw, err := os.ReadFile(v.TempPath)
		if err != nil {
			t.Fatalf("read variant %s: %v", v.VariantType, err)
		}
		if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WEBP" {
			t.Fatalf("variant %s is not valid WebP", v.VariantType)
		}
		if bytes.Contains(raw, []byte("Exif")) {
			t.Fatalf("variant %s must not retain EXIF metadata", v.VariantType)
		}
		if _, fmtName, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || fmtName != "webp" {
			t.Fatalf("DecodeConfig on variant %s failed: format=%q err=%v", v.VariantType, fmtName, err)
		}
	}

	med := variantsByType[model.VariantMedium]
	if med.Width != 512 || med.Height != 1024 {
		t.Errorf("want medium 512x1024, got %dx%d", med.Width, med.Height)
	}
	thumb := variantsByType[model.VariantThumbnail]
	if thumb.Width != 160 || thumb.Height != 320 {
		t.Errorf("want thumbnail 160x320, got %dx%d", thumb.Width, thumb.Height)
	}
}

func TestProcessor_PNG_And_WebP_NoUpscale(t *testing.T) {
	tmpDir := t.TempDir()
	proc := NewProcessor(ProcessorConfig{
		MaxPixels:        20_000_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		WebPQuality:      80,
		TempDir:          tmpDir,
	})

	// 1. Small PNG (200x100) must not be upscaled.
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, makeTestImage(200, 100)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngFile := writeTempBytes(t, tmpDir, pngBuf.Bytes())

	res, err := proc.Process(context.Background(), pngFile)
	if err != nil {
		t.Fatalf("process png failed: %v", err)
	}
	defer res.Cleanup()

	for _, v := range res.Variants {
		if v.Width != 200 || v.Height != 100 {
			t.Errorf("variant %s should not upscale: got %dx%d", v.VariantType, v.Width, v.Height)
		}
	}

	// 2. Feed generated WebP back as input to verify WebP decoding.
	webpBytes, err := os.ReadFile(res.Variants[0].TempPath)
	if err != nil {
		t.Fatalf("read webp: %v", err)
	}
	webpFile := writeTempBytes(t, tmpDir, webpBytes)

	res2, err := proc.Process(context.Background(), webpFile)
	if err != nil {
		t.Fatalf("process webp input failed: %v", err)
	}
	defer res2.Cleanup()

	if res2.OriginalWidth != 200 || res2.OriginalHeight != 100 {
		t.Fatalf("want webp input 200x100, got %dx%d", res2.OriginalWidth, res2.OriginalHeight)
	}
}

func TestProcessor_RejectsPixelLimitAndUnsupportedFormats(t *testing.T) {
	tmpDir := t.TempDir()

	// Exceeds pixel limit (200x200 = 40,000 > 10,000).
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, makeTestImage(200, 200)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngFile := writeTempBytes(t, tmpDir, pngBuf.Bytes())

	proc := NewProcessor(ProcessorConfig{
		MaxPixels:        10_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		TempDir:          tmpDir,
	})
	if _, err := proc.Process(context.Background(), pngFile); !errors.Is(err, ErrImageTooLargePixels) {
		t.Fatalf("want ErrImageTooLargePixels, got %v", err)
	}

	// GIF must be rejected during header sniff and DecodeConfig.
	var gifBuf bytes.Buffer
	if err := gif.Encode(&gifBuf, makeTestImage(16, 16), nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	if _, err := ValidateHeader(gifBuf.Bytes()); !errors.Is(err, ErrUnsupportedImageFormat) {
		t.Fatalf("want ErrUnsupportedImageFormat for GIF header, got %v", err)
	}
	if _, _, err := ValidateDimensions(bytes.NewReader(gifBuf.Bytes()), 20_000_000); !errors.Is(err, ErrUnsupportedImageFormat) {
		t.Fatalf("want ErrUnsupportedImageFormat for GIF DecodeConfig, got %v", err)
	}
}

func TestProcessor_ConcurrentProcessing(t *testing.T) {
	tmpDir := t.TempDir()
	proc := NewProcessor(ProcessorConfig{
		MaxPixels:        20_000_000,
		MediumMaxEdge:    1024,
		ThumbnailMaxEdge: 320,
		WebPQuality:      80,
		TempDir:          tmpDir,
	})

	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, makeTestImage(1200, 900), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := os.CreateTemp(tmpDir, "concurrent-img-*")
			if err != nil {
				errs <- err
				return
			}
			defer func() {
				_ = f.Close()
				_ = os.Remove(f.Name())
			}()
			if _, err := f.Write(jpgBuf.Bytes()); err != nil {
				errs <- err
				return
			}
			res, err := proc.Process(context.Background(), f)
			if err != nil {
				errs <- err
				return
			}
			defer res.Cleanup()
			if len(res.Variants) != 2 {
				errs <- errors.New("expected 2 variants")
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent processing failed: %v", err)
		}
	}
}

func BenchmarkEncodeWebP_1024px(b *testing.B) {
	img := makeTestImage(1024, 768)
	var buf bytes.Buffer
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		if err := EncodeWebP(&buf, img, DefaultWebPQuality); err != nil {
			b.Fatalf("encode webp failed: %v", err)
		}
	}
}
