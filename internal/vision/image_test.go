package vision

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadImagePassThrough(t *testing.T) {
	p := writePNG(t, t.TempDir(), "a.png", 100, 50, color.White)
	img, err := LoadImage(p, 200, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if !bytes.Equal(img.Data, raw) || img.MediaType != "image/png" || img.Width != 100 || img.Height != 50 {
		t.Errorf("got %s %dx%d, %d bytes", img.MediaType, img.Width, img.Height, len(img.Data))
	}
}

func TestLoadImageJPEGPassThrough(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 30, 20)), nil); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, buf.Bytes(), 0o644)
	img, err := LoadImage(p, 2576, 1<<20)
	if err != nil || img.MediaType != "image/jpeg" {
		t.Errorf("got %v, %v", img.MediaType, err)
	}
}

func TestLoadImageDownscalesAndFlattens(t *testing.T) {
	// A tablet-shaped render with a transparent background.
	p := writePNG(t, t.TempDir(), "page.png", 1404, 1872, color.NRGBA{0, 0, 0, 0})
	img, err := LoadImage(p, 936, 1<<22)
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != 702 || img.Height != 936 || img.MediaType != "image/png" {
		t.Fatalf("got %s %dx%d", img.MediaType, img.Width, img.Height)
	}
	dec, err := png.Decode(bytes.NewReader(img.Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, a := dec.At(10, 10).RGBA(); r != 0xffff || g != 0xffff || b != 0xffff || a != 0xffff {
		t.Errorf("transparent pixel became %v %v %v %v, want opaque white", r, g, b, a)
	}
}

func TestDownscaleAverages(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 2))
	// left 2x2 black, right 2x2 white
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			c := color.RGBA{0, 0, 0, 255}
			if x >= 2 {
				c = color.RGBA{255, 255, 255, 255}
			}
			src.Set(x, y, c)
		}
	}
	dst := downscale(src, 2)
	if dst.Bounds().Dx() != 2 || dst.Bounds().Dy() != 1 {
		t.Fatalf("size %v", dst.Bounds())
	}
	if c := dst.RGBAAt(0, 0); c.R != 0 {
		t.Errorf("left = %v", c)
	}
	if c := dst.RGBAAt(1, 0); c.R != 255 {
		t.Errorf("right = %v", c)
	}
	// A 1 px stroke across 4 px averages to grey, not lost.
	line := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			line.Set(x, y, color.White)
		}
	}
	for x := 0; x < 4; x++ {
		line.Set(x, 1, color.Black)
	}
	if c := downscale(line, 2).RGBAAt(0, 0); c.R < 100 || c.R > 200 {
		t.Errorf("stroke averaged to %v", c)
	}
	if downscale(src, 10) != src {
		t.Error("should not upscale")
	}
}

func TestLoadImageFallsBackToJPEGForSize(t *testing.T) {
	// Noise compresses badly as PNG, so a tight byte limit forces JPEG.
	rng := rand.New(rand.NewSource(1))
	img := image.NewRGBA(image.Rect(0, 0, 600, 800))
	rng.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	p := filepath.Join(t.TempDir(), "noise.png")
	var buf bytes.Buffer
	png.Encode(&buf, img)
	os.WriteFile(p, buf.Bytes(), 0o644)

	got, err := LoadImage(p, 2576, 300_000)
	if err != nil {
		t.Fatal(err)
	}
	if got.MediaType != "image/jpeg" || len(got.Data) > 300_000 {
		t.Errorf("got %s, %d bytes", got.MediaType, len(got.Data))
	}
	if _, err := LoadImage(p, 2576, 100); err == nil {
		t.Error("impossible limit should fail")
	}
}

func TestLoadImageErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.png")
	os.WriteFile(bad, []byte("not an image"), 0o644)
	if _, err := LoadImage(bad, 100, 100); err == nil {
		t.Error("garbage accepted")
	}
	if _, err := LoadImage(filepath.Join(dir, "missing.png"), 100, 100); err == nil {
		t.Error("missing file accepted")
	}
}
