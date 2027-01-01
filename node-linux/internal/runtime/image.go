// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
)

// MaxDecodeSide: photos are reduced so their long side is at most this before preprocessing (as on Android).
const MaxDecodeSide = 1024

// ErrDecode is a body that is not a decodable image (HTTP 415).
var ErrDecode = errors.New("body is not a decodable image (JPEG, PNG or GIF)")

// ErrTooLarge is an image that would take more than maxDecoded bytes to decode (HTTP 413).
var ErrTooLarge = errors.New("image too large (over 100 megapixels; less for a 16-bit or progressive one)")

// maxDecoded bounds the memory decoding one photo takes: 100 megapixels with four 8-bit channels.
const maxDecoded = 400e6

// rgb is a decoded photo, 8-bit RGB, row-major.
type rgb struct {
	w, h int
	px   []byte
}

func decode(body []byte) (*rgb, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return nil, ErrDecode
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, ErrDecode
	}
	if decodedBytes(cfg, body) > maxDecoded {
		return nil, ErrTooLarge
	}
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, ErrDecode
	}
	src, ok := img.(image.RGBA64Image) // every image type of the decoders above is one; At would allocate for each pixel
	if !ok {
		return nil, ErrDecode
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	// integer box reduction first (like BitmapFactory's inSampleSize), so the long side is ≤ MaxDecodeSide
	step := 1
	for max(w, h)/step > MaxDecodeSide {
		step *= 2
	}
	ow, oh := max(1, w/step), max(1, h/step)
	out := &rgb{w: ow, h: oh, px: make([]byte, 3*ow*oh)}
	for y := 0; y < oh; y++ {
		for x := 0; x < ow; x++ {
			var r, g, bl, n uint32
			for dy := 0; dy < step; dy++ {
				for dx := 0; dx < step; dx++ {
					sx, sy := x*step+dx, y*step+dy
					if sx >= w || sy >= h {
						continue
					}
					c := src.RGBA64At(b.Min.X+sx, b.Min.Y+sy)
					r, g, bl, n = r+uint32(c.R>>8), g+uint32(c.G>>8), bl+uint32(c.B>>8), n+1
				}
			}
			i := 3 * (y*ow + x)
			out.px[i], out.px[i+1], out.px[i+2] = byte(r/n), byte(g/n), byte(bl/n)
		}
	}
	return out, nil
}

// decodedBytes is the memory decoding body takes at most, from its header.
func decodedBytes(cfg image.Config, body []byte) float64 {
	perPixel := 4.0
	if cfg.ColorModel == color.RGBA64Model || cfg.ColorModel == color.NRGBA64Model {
		perPixel = 8
	}
	// a progressive JPEG keeps a 4-byte coefficient besides each sample until its last scan is read
	perPixel = max(perPixel, 5*progressiveSamples(body))
	return perPixel * float64(cfg.Width) * float64(cfg.Height)
}

// progressiveSamples is the number of samples per pixel of a progressive JPEG (1.5 with the usual 4:2:0 colour, 3
// without subsampling), 0 for any other image. It finds the frame header the way image/jpeg does, stray bytes
// between the segments included.
func progressiveSamples(b []byte) float64 {
	if !bytes.HasPrefix(b, []byte{0xff, 0xd8}) {
		return 0
	}
	for i := 2; i+9 < len(b); {
		m := b[i+1]
		switch {
		case b[i] != 0xff || m == 0 || m == 0xff || 0xd0 <= m && m <= 0xd7: // no segment starts here
			i++
		case m == 0xc0 || m == 0xc1: // a frame, not progressive
			return 0
		case m == 0xc2:
			sum, maxH, maxV := 0, 1, 1
			for c := 0; c < int(b[i+9]) && i+11+3*c < len(b); c++ {
				h, v := int(b[i+11+3*c]>>4), int(b[i+11+3*c]&15)
				sum, maxH, maxV = sum+h*v, max(maxH, h), max(maxV, v)
			}
			return float64(sum) / float64(maxH*maxV)
		default:
			i += 2 + int(b[i+2])<<8 + int(b[i+3])
		}
	}
	return 0
}

// view is a source rectangle drawn into a destination rectangle of the s×s tile (docs/MODEL_PACKAGE.md,
// Preprocessing; the same arithmetic as Android's ViewGeometry).
type view struct {
	sl, st, sr, sb int
	dl, dt, dr, db float64
	padded         bool
}

func views(pre string, w, h, s int) []view {
	side := min(w, h)
	crop := view{(w - side) / 2, (h - side) / 2, (w + side) / 2, (h + side) / 2, 0, 0, float64(s), float64(s), false}
	switch pre {
	case "clip-two-view":
		big := max(w, h)
		sc := float64(s) / float64(big)
		dw, dh := float64(w)*sc, float64(h)*sc
		return []view{{0, 0, w, h, (float64(s) - dw) / 2, (float64(s) - dh) / 2, (float64(s) + dw) / 2, (float64(s) + dh) / 2, true}, crop}
	case "resize":
		return []view{{0, 0, w, h, 0, 0, float64(s), float64(s), false}}
	}
	return []view{crop}
}

// padColour is the CLIP mean colour used for letterboxing.
var padColour = [3]byte{122, 116, 104}

// render draws v of img into an s×s RGB tile with bilinear filtering.
func render(img *rgb, v view, s int) []byte {
	tile := make([]byte, 3*s*s)
	for i := 0; i < s*s; i++ {
		tile[3*i], tile[3*i+1], tile[3*i+2] = padColour[0], padColour[1], padColour[2]
	}
	sw, sh := float64(v.sr-v.sl), float64(v.sb-v.st)
	dw, dh := v.dr-v.dl, v.db-v.dt
	for y := 0; y < s; y++ {
		cy := float64(y) + 0.5
		if cy < v.dt || cy >= v.db {
			continue
		}
		fy := (cy-v.dt)/dh*sh - 0.5 + float64(v.st)
		for x := 0; x < s; x++ {
			cx := float64(x) + 0.5
			if cx < v.dl || cx >= v.dr {
				continue
			}
			fx := (cx-v.dl)/dw*sw - 0.5 + float64(v.sl)
			r, g, b := bilinear(img, fx, fy, v)
			i := 3 * (y*s + x)
			tile[i], tile[i+1], tile[i+2] = r, g, b
		}
	}
	return tile
}

func bilinear(img *rgb, fx, fy float64, v view) (byte, byte, byte) {
	clamp := func(a, lo, hi int) int { return max(lo, min(hi, a)) }
	x0 := int(math.Floor(fx))
	y0 := int(math.Floor(fy))
	ax, ay := fx-float64(x0), fy-float64(y0)
	xa, xb := clamp(x0, v.sl, v.sr-1), clamp(x0+1, v.sl, v.sr-1)
	ya, yb := clamp(y0, v.st, v.sb-1), clamp(y0+1, v.st, v.sb-1)
	var out [3]byte
	for c := 0; c < 3; c++ {
		p := func(x, y int) float64 { return float64(img.px[3*(y*img.w+x)+c]) }
		top := p(xa, ya)*(1-ax) + p(xb, ya)*ax
		bot := p(xa, yb)*(1-ax) + p(xb, yb)*ax
		out[c] = byte(math.Round(top*(1-ay) + bot*ay))
	}
	return out[0], out[1], out[2]
}

// pack converts an RGB tile into the model's input bytes: uint8 raw 0–255, or float32 (v/255 − mean)/std, in
// NHWC or NCHW order.
func pack(tile []byte, s int, layout, dtype string, mean, std []float32) []byte {
	n := s * s
	if dtype == "uint8" {
		if layout == "NHWC" {
			return tile
		}
		out := make([]byte, 3*n)
		for i := 0; i < n; i++ {
			for c := 0; c < 3; c++ {
				out[c*n+i] = tile[3*i+c]
			}
		}
		return out
	}
	out := make([]byte, 4*3*n)
	for i := 0; i < n; i++ {
		for c := 0; c < 3; c++ {
			v := (float32(tile[3*i+c])/255 - mean[c]) / std[c]
			idx := 3*i + c
			if layout == "NCHW" {
				idx = c*n + i
			}
			binary.LittleEndian.PutUint32(out[4*idx:], math.Float32bits(v))
		}
	}
	return out
}
