package llm

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // decode PNG pages too
)

// fitImage scales a JPEG or PNG down so its long side is at most maxSide,
// as a JPEG. A local vision model's memory and time grow with the
// picture's pixels (a 2,200 px page is twice the tokens of a 1,600 px
// one), and a printed invoice reads as well at 1,600 px. Anything already
// small enough, not decodable (WebP), or maxSide <= 0 comes back as it was.
func fitImage(mediaType string, data []byte, maxSide int) (string, []byte) {
	if maxSide <= 0 || (mediaType != "image/jpeg" && mediaType != "image/png") {
		return mediaType, data
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || max(cfg.Width, cfg.Height) <= maxSide {
		return mediaType, data
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return mediaType, data
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dw, dh := sw*maxSide/max(sw, sh), sh*maxSide/max(sw, sh)
	if dw < 1 || dh < 1 {
		return mediaType, data
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	// Area average: every destination pixel is the mean of the source
	// pixels it covers, which keeps thin print legible (no skipped rows).
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, max((y+1)*sh/dh, y*sh/dh+1)
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, max((x+1)*sw/dw, x*sw/dw+1)
			var r, g, bl, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, _ := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r, g, bl, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), n+1
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88}); err != nil {
		return mediaType, data
	}
	return "image/jpeg", out.Bytes()
}
