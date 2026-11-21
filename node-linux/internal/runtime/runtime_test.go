// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestViews(t *testing.T) {
	v := views("center-crop", 400, 300, 100)
	if len(v) != 1 || v[0].sl != 50 || v[0].sr != 350 || v[0].st != 0 || v[0].sb != 300 {
		t.Errorf("crop = %+v", v)
	}
	v = views("clip-two-view", 400, 200, 100)
	if len(v) != 2 || !v[0].padded || v[0].dt != 25 || v[0].db != 75 || v[0].dl != 0 || v[0].dr != 100 {
		t.Errorf("two-view = %+v", v)
	}
	if v := views("resize", 10, 20, 5); v[0].sr != 10 || v[0].sb != 20 {
		t.Errorf("resize = %+v", v)
	}
}

func pngBytes(w, h int, f func(x, y int) color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, f(x, y))
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func TestDecodeRenderPack(t *testing.T) {
	// left half red, right half blue, 2000×1000 → reduced to 1000×500
	body := pngBytes(2000, 1000, func(x, y int) color.RGBA {
		if x < 1000 {
			return color.RGBA{255, 0, 0, 255}
		}
		return color.RGBA{0, 0, 255, 255}
	})
	img, err := decode(body)
	if err != nil || img.w != 1000 || img.h != 500 {
		t.Fatalf("decode: %v %dx%d", err, img.w, img.h)
	}
	tile := render(img, views("resize", img.w, img.h, 4)[0], 4)
	if tile[0] != 255 || tile[2] != 0 || tile[3*3] != 0 || tile[3*3+2] != 255 {
		t.Errorf("tile = %v", tile[:12])
	}
	// letterbox pads with the CLIP mean colour
	lb := render(img, views("clip-two-view", img.w, img.h, 4)[0], 4)
	if !reflect.DeepEqual(lb[:3], []byte{122, 116, 104}) {
		t.Errorf("letterbox row 0 = %v", lb[:3])
	}
	nchw := pack(tile, 4, "NCHW", "uint8", nil, nil)
	if nchw[0] != 255 || nchw[16] != 0 || nchw[32+3] != 255 {
		t.Errorf("nchw = %v", nchw)
	}
	f := pack(tile, 4, "NHWC", "float32", []float32{0.5, 0.5, 0.5}, []float32{0.5, 0.5, 0.5})
	if v := math.Float32frombits(binary.LittleEndian.Uint32(f)); v != 1 {
		t.Errorf("float pixel = %v", v)
	}
	if _, err := decode([]byte("not an image")); err != ErrDecode {
		t.Errorf("garbage: %v", err)
	}
}

func TestPostProcess(t *testing.T) {
	got := topK([]float32{0.1, 0.7, 0.7, 0.05}, []string{"a", "b"}, 3)
	if len(got) != 3 || got[0].Label != "b" || got[1].Label != "#2" || got[2].Label != "a" {
		t.Errorf("topK = %+v", got)
	}
	s := softmax([]float32{1, 2, 3})
	if math.Abs(float64(s[0]+s[1]+s[2])-1) > 1e-6 || !(s[2] > s[1]) {
		t.Errorf("softmax = %v", s)
	}
	e := combine([][]float32{{3, 4}, {0, 5}}, true)
	if math.Abs(e[0]*e[0]+e[1]*e[1]-1) > 1e-6 {
		t.Errorf("combine = %v", e)
	}
	if Percentile([]float64{5, 1, 4, 2, 3}, 50) != 3 || Percentile([]float64{1, 2, 3, 4, 100}, 95) != 100 || Percentile(nil, 50) != 0 {
		t.Error("percentile")
	}
}

func TestRefModelsAreFlatbuffers(t *testing.T) {
	for name, b := range map[string][]byte{"cnn": RefCNN(), "fp32": MatmulFP32(), "int8": MatmulInt8()} {
		if len(b) < 8 || string(b[4:8]) != "TFL3" {
			t.Errorf("%s: no TFL3 identifier", name)
		}
	}
	if !bytes.Equal(RefCNN(), RefCNN()) {
		t.Error("reference model is not deterministic")
	}
	if n := len(MatmulFP32()); n < MatN*MatK*4 {
		t.Errorf("fp32 matmul model is only %d bytes", n)
	}
}

// TestRuntimeIntegration runs the reference models on the real TFLite library (Linux with the library only).
func TestRuntimeIntegration(t *testing.T) {
	info, err := Info()
	if err != nil {
		t.Skip("no TFLite runtime:", err)
	}
	t.Logf("runtime %+v", info)
	b := Bencher(t.TempDir(), 2)
	res := b(context.Background(), 1500*time.Millisecond, 2)
	if len(res) != 1 || res[0].Error != "" || res[0].FP32MatmulGflops <= 0 || res[0].Int8MatmulGops <= 0 || res[0].RefModelP50Ms <= 0 {
		t.Fatalf("bench = %+v", res)
	}
	t.Logf("bench %+v", res[0])
}
