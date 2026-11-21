// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"encoding/binary"
	"math"

	flatbuffers "github.com/google/flatbuffers/go"
)

// Reference models are generated here (TFLite flatbuffers, schema v3) instead of being shipped: they need no
// download, their weights are deterministic, and the same bytes run on every node, so their timings are
// comparable across devices (docs/DEVICE_PROBE.md, *bench*).

// TFLite schema constants used below.
const (
	ttFloat32 = 0
	ttInt32   = 2
	ttInt8    = 9

	opAvgPool2D       = 1
	opConv2D          = 3
	opDepthwiseConv2D = 4
	opFullyConnected  = 9

	boConv2D       = 1
	boDepthwise    = 2
	boPool2D       = 5
	boFullyConnect = 8

	padSame  = 0
	padValid = 1
	actNone  = 0
	actRelu6 = 3
)

// RefCNNName names the reference model built by RefCNN.
const RefCNNName = "aigw-ref-cnn-v1"

type tensorSpec struct {
	shape []int32
	typ   int8
	data  []byte // nil = activation
	name  string
	scale []float32
	zero  []int64
	qdim  int32
}

type opSpec struct {
	code    int32
	version int32
	inputs  []int32
	outputs []int32
	optType byte
	options func(b *flatbuffers.Builder) flatbuffers.UOffsetT
}

type graph struct {
	tensors []tensorSpec
	ops     []opSpec
	inputs  []int32
	outputs []int32
	desc    string
}

func (g *graph) tensor(t tensorSpec) int32 {
	g.tensors = append(g.tensors, t)
	return int32(len(g.tensors) - 1)
}

// build serialises the graph as a .tflite file.
func (g *graph) build() []byte {
	b := flatbuffers.NewBuilder(1 << 20)

	// buffers: 0 is the empty sentinel, then one per constant tensor
	bufIdx := make([]uint32, len(g.tensors))
	var bufOffs []flatbuffers.UOffsetT
	b.StartObject(3)
	bufOffs = append(bufOffs, b.EndObject())
	for i, t := range g.tensors {
		if t.data == nil {
			continue
		}
		b.StartVector(1, len(t.data), 16) // Buffer.data is force_align: 16
		for j := len(t.data) - 1; j >= 0; j-- {
			b.PlaceByte(t.data[j])
		}
		data := b.EndVector(len(t.data))
		b.StartObject(3)
		b.PrependUOffsetTSlot(0, data, 0)
		bufOffs = append(bufOffs, b.EndObject())
		bufIdx[i] = uint32(len(bufOffs) - 1)
	}

	// tensors
	tOffs := make([]flatbuffers.UOffsetT, len(g.tensors))
	for i, t := range g.tensors {
		shape := int32Vec(b, t.shape)
		name := b.CreateString(t.name)
		var q flatbuffers.UOffsetT
		if len(t.scale) > 0 {
			b.StartVector(4, len(t.scale), 4)
			for j := len(t.scale) - 1; j >= 0; j-- {
				b.PrependFloat32(t.scale[j])
			}
			sc := b.EndVector(len(t.scale))
			b.StartVector(8, len(t.zero), 8)
			for j := len(t.zero) - 1; j >= 0; j-- {
				b.PrependInt64(t.zero[j])
			}
			zp := b.EndVector(len(t.zero))
			b.StartObject(7)
			b.PrependUOffsetTSlot(2, sc, 0)
			b.PrependUOffsetTSlot(3, zp, 0)
			b.PrependInt32Slot(6, t.qdim, 0)
			q = b.EndObject()
		}
		b.StartObject(8)
		b.PrependUOffsetTSlot(0, shape, 0)
		b.PrependInt8Slot(1, t.typ, 0)
		b.PrependUint32Slot(2, bufIdx[i], 0)
		b.PrependUOffsetTSlot(3, name, 0)
		if q != 0 {
			b.PrependUOffsetTSlot(4, q, 0)
		}
		tOffs[i] = b.EndObject()
	}

	// operator codes, one per distinct (code, version)
	type cv struct{ code, version int32 }
	codeIdx := map[cv]uint32{}
	var codes []cv
	for _, op := range g.ops {
		k := cv{op.code, op.version}
		if _, ok := codeIdx[k]; !ok {
			codeIdx[k] = uint32(len(codes))
			codes = append(codes, k)
		}
	}
	codeOffs := make([]flatbuffers.UOffsetT, len(codes))
	for i, c := range codes {
		b.StartObject(4)
		b.PrependInt8Slot(0, int8(c.code), 0)
		b.PrependInt32Slot(2, c.version, 1)
		b.PrependInt32Slot(3, c.code, 0)
		codeOffs[i] = b.EndObject()
	}

	opOffs := make([]flatbuffers.UOffsetT, len(g.ops))
	for i, op := range g.ops {
		in, out := int32Vec(b, op.inputs), int32Vec(b, op.outputs)
		var opt flatbuffers.UOffsetT
		if op.options != nil {
			opt = op.options(b)
		}
		b.StartObject(9)
		b.PrependUint32Slot(0, codeIdx[cv{op.code, op.version}], 0)
		b.PrependUOffsetTSlot(1, in, 0)
		b.PrependUOffsetTSlot(2, out, 0)
		if opt != 0 {
			b.PrependByteSlot(3, op.optType, 0)
			b.PrependUOffsetTSlot(4, opt, 0)
		}
		opOffs[i] = b.EndObject()
	}

	tensors := offVec(b, tOffs)
	inputs, outputs := int32Vec(b, g.inputs), int32Vec(b, g.outputs)
	ops := offVec(b, opOffs)
	sgName := b.CreateString("main")
	b.StartObject(5)
	b.PrependUOffsetTSlot(0, tensors, 0)
	b.PrependUOffsetTSlot(1, inputs, 0)
	b.PrependUOffsetTSlot(2, outputs, 0)
	b.PrependUOffsetTSlot(3, ops, 0)
	b.PrependUOffsetTSlot(4, sgName, 0)
	sg := b.EndObject()

	codesV := offVec(b, codeOffs)
	sgV := offVec(b, []flatbuffers.UOffsetT{sg})
	bufV := offVec(b, bufOffs)
	desc := b.CreateString(g.desc)
	b.StartObject(8)
	b.PrependUint32Slot(0, 3, 0)
	b.PrependUOffsetTSlot(1, codesV, 0)
	b.PrependUOffsetTSlot(2, sgV, 0)
	b.PrependUOffsetTSlot(3, desc, 0)
	b.PrependUOffsetTSlot(4, bufV, 0)
	root := b.EndObject()
	b.FinishWithFileIdentifier(root, []byte("TFL3"))
	return b.FinishedBytes()
}

func int32Vec(b *flatbuffers.Builder, v []int32) flatbuffers.UOffsetT {
	b.StartVector(4, len(v), 4)
	for i := len(v) - 1; i >= 0; i-- {
		b.PrependInt32(v[i])
	}
	return b.EndVector(len(v))
}

func offVec(b *flatbuffers.Builder, v []flatbuffers.UOffsetT) flatbuffers.UOffsetT {
	b.StartVector(4, len(v), 4)
	for i := len(v) - 1; i >= 0; i-- {
		b.PrependUOffsetT(v[i])
	}
	return b.EndVector(len(v))
}

// deterministic weights
type rng uint32

func (r *rng) next() uint32 {
	x := uint32(*r)
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	*r = rng(x)
	return x
}

func f32Data(n int, scale float32, r *rng) []byte {
	out := make([]byte, 4*n)
	for i := 0; i < n; i++ {
		v := (float32(r.next()%2001)/1000 - 1) * scale
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(v))
	}
	return out
}

func i8Data(n int, r *rng) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(int8(r.next()%255 - 127))
	}
	return out
}

func i32Data(n int, r *rng, mod uint32) []byte {
	out := make([]byte, 4*n)
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint32(out[4*i:], uint32(int32(r.next()%(2*mod+1))-int32(mod)))
	}
	return out
}

func convOpts(pad int8, stride int32, act int8) func(*flatbuffers.Builder) flatbuffers.UOffsetT {
	return func(b *flatbuffers.Builder) flatbuffers.UOffsetT {
		b.StartObject(7)
		b.PrependInt8Slot(0, pad, 0)
		b.PrependInt32Slot(1, stride, 0)
		b.PrependInt32Slot(2, stride, 0)
		b.PrependInt8Slot(3, act, 0)
		b.PrependInt32Slot(4, 1, 1)
		b.PrependInt32Slot(5, 1, 1)
		return b.EndObject()
	}
}

func dwOpts(pad int8, stride int32, act int8) func(*flatbuffers.Builder) flatbuffers.UOffsetT {
	return func(b *flatbuffers.Builder) flatbuffers.UOffsetT {
		b.StartObject(7)
		b.PrependInt8Slot(0, pad, 0)
		b.PrependInt32Slot(1, stride, 0)
		b.PrependInt32Slot(2, stride, 0)
		b.PrependInt32Slot(3, 1, 0)
		b.PrependInt8Slot(4, act, 0)
		b.PrependInt32Slot(5, 1, 1)
		b.PrependInt32Slot(6, 1, 1)
		return b.EndObject()
	}
}

func poolOpts(size int32) func(*flatbuffers.Builder) flatbuffers.UOffsetT {
	return func(b *flatbuffers.Builder) flatbuffers.UOffsetT {
		b.StartObject(6)
		b.PrependInt8Slot(0, padValid, 0)
		b.PrependInt32Slot(1, 1, 0)
		b.PrependInt32Slot(2, 1, 0)
		b.PrependInt32Slot(3, size, 0)
		b.PrependInt32Slot(4, size, 0)
		b.PrependInt8Slot(5, actNone, 0)
		return b.EndObject()
	}
}

func fcOpts(b *flatbuffers.Builder) flatbuffers.UOffsetT {
	b.StartObject(4)
	b.PrependInt8Slot(0, actNone, 0)
	return b.EndObject()
}

// RefCNN is a MobileNet-v1-style float32 network (about 0.3 GFLOP per invoke, like a small real vision model):
// 224×224×3 → conv3×3/2 (32) → dw → pw 64 → dw/2 → pw 128 → dw → pw 128 → dw/2 → pw 256 → avgpool 28 → FC 10.
func RefCNN() []byte {
	r := rng(12345)
	g := &graph{desc: RefCNNName}
	x := g.tensor(tensorSpec{shape: []int32{1, 224, 224, 3}, typ: ttFloat32, name: "input"})
	g.inputs = []int32{x}
	type layer struct {
		kind      string
		cin, cout int32
		stride    int32
		hw        int32 // output side
	}
	layers := []layer{{"conv", 3, 32, 2, 112}, {"dw", 32, 32, 1, 112}, {"pw", 32, 64, 1, 112}, {"dw", 64, 64, 2, 56}, {"pw", 64, 128, 1, 56},
		{"dw", 128, 128, 1, 56}, {"pw", 128, 128, 1, 56}, {"dw", 128, 128, 2, 28}, {"pw", 128, 256, 1, 28}}
	for i, l := range layers {
		var w int32
		var opts func(*flatbuffers.Builder) flatbuffers.UOffsetT
		code, ot := int32(opConv2D), byte(boConv2D)
		switch l.kind {
		case "conv":
			w = g.tensor(tensorSpec{shape: []int32{l.cout, 3, 3, l.cin}, typ: ttFloat32, data: f32Data(int(l.cout*9*l.cin), 0.3, &r), name: "w" + itoa(i)})
			opts = convOpts(padSame, l.stride, actRelu6)
		case "pw":
			w = g.tensor(tensorSpec{shape: []int32{l.cout, 1, 1, l.cin}, typ: ttFloat32, data: f32Data(int(l.cout*l.cin), 0.3, &r), name: "w" + itoa(i)})
			opts = convOpts(padSame, 1, actRelu6)
		case "dw":
			w = g.tensor(tensorSpec{shape: []int32{1, 3, 3, l.cout}, typ: ttFloat32, data: f32Data(int(9*l.cout), 0.3, &r), name: "w" + itoa(i)})
			opts = dwOpts(padSame, l.stride, actRelu6)
			code, ot = opDepthwiseConv2D, boDepthwise
		}
		bias := g.tensor(tensorSpec{shape: []int32{l.cout}, typ: ttFloat32, data: f32Data(int(l.cout), 0.1, &r), name: "b" + itoa(i)})
		y := g.tensor(tensorSpec{shape: []int32{1, l.hw, l.hw, l.cout}, typ: ttFloat32, name: "act" + itoa(i)})
		g.ops = append(g.ops, opSpec{code: code, version: 1, inputs: []int32{x, w, bias}, outputs: []int32{y}, optType: ot, options: opts})
		x = y
	}
	pooled := g.tensor(tensorSpec{shape: []int32{1, 1, 1, 256}, typ: ttFloat32, name: "pooled"})
	g.ops = append(g.ops, opSpec{code: opAvgPool2D, version: 1, inputs: []int32{x}, outputs: []int32{pooled}, optType: boPool2D, options: poolOpts(28)})
	fw := g.tensor(tensorSpec{shape: []int32{10, 256}, typ: ttFloat32, data: f32Data(2560, 0.1, &r), name: "fc_w"})
	fb := g.tensor(tensorSpec{shape: []int32{10}, typ: ttFloat32, data: f32Data(10, 0.1, &r), name: "fc_b"})
	out := g.tensor(tensorSpec{shape: []int32{1, 10}, typ: ttFloat32, name: "logits"})
	g.ops = append(g.ops, opSpec{code: opFullyConnected, version: 1, inputs: []int32{pooled, fw, fb}, outputs: []int32{out}, optType: boFullyConnect, options: fcOpts})
	g.outputs = []int32{out}
	return g.build()
}

// Matmul shapes for the FULLY_CONNECTED throughput models: [M,K] · [N,K]ᵀ.
const (
	MatM = 64
	MatK = 1024
	MatN = 1024
)

// MatmulOps is the operation count of one invoke of a matmul model (multiply + add).
const MatmulOps = 2.0 * MatM * MatK * MatN

// MatmulFP32 is one FULLY_CONNECTED op, float32.
func MatmulFP32() []byte {
	r := rng(777)
	g := &graph{desc: "aigw-ref-matmul-fp32-v1"}
	x := g.tensor(tensorSpec{shape: []int32{MatM, MatK}, typ: ttFloat32, name: "x"})
	w := g.tensor(tensorSpec{shape: []int32{MatN, MatK}, typ: ttFloat32, data: f32Data(MatN*MatK, 0.05, &r), name: "w"})
	bias := g.tensor(tensorSpec{shape: []int32{MatN}, typ: ttFloat32, data: f32Data(MatN, 0.1, &r), name: "b"})
	y := g.tensor(tensorSpec{shape: []int32{MatM, MatN}, typ: ttFloat32, name: "y"})
	g.inputs, g.outputs = []int32{x}, []int32{y}
	g.ops = []opSpec{{code: opFullyConnected, version: 1, inputs: []int32{x, w, bias}, outputs: []int32{y}, optType: boFullyConnect, options: fcOpts}}
	return g.build()
}

// MatmulInt8 is the same op fully int8-quantised (int8 activations and symmetric int8 weights, int32 bias).
func MatmulInt8() []byte {
	r := rng(778)
	g := &graph{desc: "aigw-ref-matmul-int8-v1"}
	const inScale, wScale, outScale = 0.02, 0.004, 0.5
	x := g.tensor(tensorSpec{shape: []int32{MatM, MatK}, typ: ttInt8, name: "x", scale: []float32{inScale}, zero: []int64{0}})
	w := g.tensor(tensorSpec{shape: []int32{MatN, MatK}, typ: ttInt8, data: i8Data(MatN*MatK, &r), name: "w", scale: []float32{wScale}, zero: []int64{0}})
	bias := g.tensor(tensorSpec{shape: []int32{MatN}, typ: ttInt32, data: i32Data(MatN, &r, 1000), name: "b", scale: []float32{inScale * wScale}, zero: []int64{0}})
	y := g.tensor(tensorSpec{shape: []int32{MatM, MatN}, typ: ttInt8, name: "y", scale: []float32{outScale}, zero: []int64{0}})
	g.inputs, g.outputs = []int32{x}, []int32{y}
	g.ops = []opSpec{{code: opFullyConnected, version: 4, inputs: []int32{x, w, bias}, outputs: []int32{y}, optType: boFullyConnect, options: fcOpts}}
	return g.build()
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return itoa(i/10) + string(rune('0'+i%10))
}
