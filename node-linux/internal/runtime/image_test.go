// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	goruntime "runtime"
	"testing"
)

// noisy fills pix with a fixed pattern.
func noisy(pix []byte) {
	x := uint32(1)
	for i := range pix {
		x = x*1664525 + 1013904223
		pix[i] = byte(uint32(i/4096) + x>>29)
	}
}

func photo(t testing.TB, w, h int) []byte {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	noisy(m.Pix)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// decode's pixels are the plain average of each box of colours, for every kind of image the decoders return.
func TestDecodePixels(t *testing.T) {
	enc := func(m image.Image) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, m); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	r := image.Rect(0, 0, 1500, 90)
	nrgba, n64, gray, g16 := image.NewNRGBA(r), image.NewNRGBA64(r), image.NewGray(r), image.NewGray16(r)
	pal := image.NewPaletted(r, color.Palette{color.NRGBA{200, 10, 30, 255}, color.NRGBA{1, 2, 3, 128}, color.White})
	for _, p := range [][]byte{nrgba.Pix, n64.Pix, gray.Pix, g16.Pix, pal.Pix} {
		noisy(p)
	}
	for i := range pal.Pix {
		pal.Pix[i] %= 3
	}
	var g bytes.Buffer
	if err := gif.Encode(&g, pal, nil); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"jpeg": photo(t, 2050, 33), "small jpeg": photo(t, 41, 33), "alpha": enc(nrgba), "16 bit": enc(n64),
		"gray": enc(gray), "gray 16 bit": enc(g16), "palette": enc(pal), "gif": g.Bytes()} {
		got, err := decode(body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		img, _, err := image.Decode(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		w, h := img.Bounds().Dx(), img.Bounds().Dy()
		step := w / got.w
		for y := 0; y < got.h; y++ {
			for x := 0; x < got.w; x++ {
				var sum [3]uint32
				var n uint32
				for sy := y * step; sy < min(h, (y+1)*step); sy++ {
					for sx := x * step; sx < min(w, (x+1)*step); sx++ {
						r, g, b, _ := img.At(sx, sy).RGBA()
						sum[0], sum[1], sum[2], n = sum[0]+r>>8, sum[1]+g>>8, sum[2]+b>>8, n+1
					}
				}
				i := 3 * (y*got.w + x)
				if want := [3]byte{byte(sum[0] / n), byte(sum[1] / n), byte(sum[2] / n)}; [3]byte(got.px[i:i+3]) != want {
					t.Fatalf("%s: pixel %d,%d is %v, want %v", name, x, y, got.px[i:i+3], want)
				}
			}
		}
	}
}

func TestDecodeAllocations(t *testing.T) {
	body := photo(t, 1000, 1000)
	if n := testing.AllocsPerRun(2, func() {
		if _, err := decode(body); err != nil {
			t.Fatal(err)
		}
	}); n > 100 {
		t.Errorf("%.0f allocations for 1 megapixel", n)
	}
}

// pngHeader is a PNG of w x h that ends after its header.
func pngHeader(w, h, depth, colour int) []byte {
	b := binary.BigEndian.AppendUint32([]byte("IHDR"), uint32(w))
	b = append(binary.BigEndian.AppendUint32(b, uint32(h)), byte(depth), byte(colour), 0, 0, 0)
	out := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0d"), b...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(b))
}

// jpegHeader is a small JPEG whose frame header says marker (0xc0 baseline, 0xc2 progressive), w x h and its first
// component's sampling.
func jpegHeader(t *testing.T, marker byte, w, h int, sampling byte) []byte {
	b := photo(t, 16, 16)
	i := bytes.Index(b, []byte{0xff, 0xc0})
	b[i+1] = marker
	binary.BigEndian.PutUint16(b[i+5:], uint16(h))
	binary.BigEndian.PutUint16(b[i+7:], uint16(w))
	b[i+11] = sampling
	// progressive: the first scan has the DC coefficients only
	if j := bytes.Index(b, []byte{0xff, 0xda}); marker == 0xc2 {
		n := int(b[j+4])
		b[j+5+2*n], b[j+6+2*n], b[j+7+2*n] = 0, 0, 0
	}
	return b
}

// The limit counts the memory decoding takes: 8-bit images up to 100 megapixels as before, 16-bit and progressive
// ones less. An image over it is ErrTooLarge before anything is allocated for it.
func TestDecodeTooLarge(t *testing.T) {
	stray := func(b []byte) []byte { // bytes between the segments, which image/jpeg skips
		return append([]byte{0xff, 0xd8, 0x01, 0x00, 0xff, 0x00, 0xff, 0xd0, 0xff}, b[2:]...)
	}
	for _, x := range []struct {
		name     string
		body     []byte
		perPixel float64
		tooLarge bool
	}{
		{"8-bit png, 100 MP", pngHeader(10000, 10000, 8, 6), 4, false},
		{"8-bit png, more", pngHeader(10000, 10001, 8, 6), 4, true},
		{"gray png, 100 MP", pngHeader(10000, 10000, 8, 0), 4, false},
		{"16-bit png, 50 MP", pngHeader(10000, 5000, 16, 6), 8, false},
		{"16-bit png, more", pngHeader(10000, 5001, 16, 2), 8, true},
		{"baseline jpeg, 100 MP", jpegHeader(t, 0xc0, 10000, 10000, 0x22), 4, false},
		{"baseline jpeg, more", jpegHeader(t, 0xc0, 10000, 10001, 0x22), 4, true},
		{"progressive jpeg 4:2:0, 53 MP", jpegHeader(t, 0xc2, 10000, 5333, 0x22), 7.5, false},
		{"progressive jpeg 4:2:0, more", jpegHeader(t, 0xc2, 10000, 5334, 0x22), 7.5, true},
		{"progressive jpeg 4:4:4, 26 MP", jpegHeader(t, 0xc2, 10000, 2666, 0x11), 15, false},
		{"progressive jpeg 4:4:4, more", jpegHeader(t, 0xc2, 10000, 2667, 0x11), 15, true},
		{"stray bytes", stray(jpegHeader(t, 0xc2, 10000, 5334, 0x22)), 7.5, true},
	} {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(x.body))
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		n := decodedBytes(cfg, x.body)
		if n != x.perPixel*float64(cfg.Width)*float64(cfg.Height) || n > maxDecoded != x.tooLarge {
			t.Errorf("%s: %.0f bytes", x.name, n)
		}
		if !x.tooLarge {
			continue
		}
		var before, after goruntime.MemStats
		goruntime.ReadMemStats(&before)
		_, err = decode(x.body)
		goruntime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; err != ErrTooLarge || got > 1<<20 {
			t.Errorf("%s: %v, %d bytes allocated", x.name, err, got)
		}
	}
	// cut off anywhere, the header is no reason to panic
	b := jpegHeader(t, 0xc2, 10, 10, 0x22)
	for i := range b {
		progressiveSamples(b[:i])
	}
}

func BenchmarkDecode12MP(b *testing.B) {
	body := photo(b, 4000, 3000)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decode(body); err != nil {
			b.Fatal(err)
		}
	}
}
