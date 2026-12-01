package vision

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
)

// Image is one page image ready to send.
type Image struct {
	Data          []byte
	MediaType     string // image/png or image/jpeg
	Width, Height int
}

// Base64 returns the data base64-encoded (standard alphabet, no newlines).
func (i Image) Base64() string { return base64.StdEncoding.EncodeToString(i.Data) }

// LoadImage reads a PNG or JPEG and makes it fit the API: the long edge at
// most maxLongEdge px, the encoded size at most maxBytes. An image already
// within both limits is sent byte for byte. Otherwise it is flattened onto
// white (transparent tablet renders would read as black), downscaled with an
// area average (keeps thin pen strokes visible), and re-encoded as PNG, or as
// JPEG if the PNG is still too large; the long edge shrinks further until the
// size fits.
func LoadImage(path string, maxLongEdge, maxBytes int) (Image, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Image{}, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return Image{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if format != "png" && format != "jpeg" {
		return Image{}, fmt.Errorf("%s: unsupported image format %q", path, format)
	}
	if max(cfg.Width, cfg.Height) <= maxLongEdge && len(raw) <= maxBytes {
		return Image{Data: raw, MediaType: "image/" + format, Width: cfg.Width, Height: cfg.Height}, nil
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return Image{}, fmt.Errorf("decode %s: %w", path, err)
	}
	flat := flatten(src)
	edge := min(maxLongEdge, max(cfg.Width, cfg.Height))
	for edge >= 256 {
		img := downscale(flat, edge)
		b := img.Bounds()
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return Image{}, err
		}
		if buf.Len() <= maxBytes {
			return Image{Data: buf.Bytes(), MediaType: "image/png", Width: b.Dx(), Height: b.Dy()}, nil
		}
		buf.Reset()
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			return Image{}, err
		}
		if buf.Len() <= maxBytes {
			return Image{Data: buf.Bytes(), MediaType: "image/jpeg", Width: b.Dx(), Height: b.Dy()}, nil
		}
		edge = edge * 3 / 4
	}
	return Image{}, errors.New(path + ": cannot fit the image size limit")
}

// flatten draws src over white into an RGBA with origin (0,0).
func flatten(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

// downscale returns src scaled so its long edge is at most longEdge, by
// averaging each destination pixel's source box. It never upscales.
func downscale(src *image.RGBA, longEdge int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if max(sw, sh) <= longEdge {
		return src
	}
	var dw, dh int
	if sw >= sh {
		dw, dh = longEdge, max(1, sh*longEdge/sw)
	} else {
		dw, dh = max(1, sw*longEdge/sh), longEdge
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, max((y+1)*sh/dh, y*sh/dh+1)
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, max((x+1)*sw/dw, x*sw/dw+1)
			var r, g, bl, a, n uint32
			for sy := y0; sy < y1; sy++ {
				off := sy*src.Stride + x0*4
				for sx := x0; sx < x1; sx++ {
					p := src.Pix[off : off+4 : off+4]
					r += uint32(p[0])
					g += uint32(p[1])
					bl += uint32(p[2])
					a += uint32(p[3])
					n++
					off += 4
				}
			}
			d := dst.PixOffset(x, y)
			dst.Pix[d] = uint8(r / n)
			dst.Pix[d+1] = uint8(g / n)
			dst.Pix[d+2] = uint8(bl / n)
			dst.Pix[d+3] = uint8(a / n)
		}
	}
	return dst
}
