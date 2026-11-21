# SPDX-License-Identifier: Apache-2.0
"""Compute metadata of a .tflite model for the manifest's / catalogue's `compute` object (docs/MODEL_PACKAGE.md).

  python3 tools/tflite_compute.py model.tflite [--invokes 2] [--json]

Standard library only: the TFLite flatbuffer (schema.fbs) is parsed by hand, nothing is executed. It reports

  gflopsPerInvoke   2 × multiply-accumulates of CONV_2D, DEPTHWISE_CONV_2D, TRANSPOSE_CONV, FULLY_CONNECTED and
                    BATCH_MATMUL (one multiply-add = 2 operations, as in DEVICE_PROBE.md), plus 1 operation per output
                    element of every other op (element-wise, softmax, norms, ...), from the static tensor shapes
  weightDtype       dtype of the constant weights of those ops, by bytes (float32 | float16 | int8 | uint8)
  quant             none | fp16-weights | dynamic-int8 (int8 weights, float activations) | int8 (full integer)
  peakActivationMB  peak of the live non-constant tensors walking the ops in order (a lower bound of the TFLite arena)
  weightsMB         bytes of the constant tensors
  ops               the ops that carry >= 1 % of the operations, largest first, with their share

Numbers are per invoke; `invokesPerRequest` (e.g. 2 for `clip-two-view`) is the manifest's to set (--invokes only
copies it into the JSON). Dynamic dimensions (-1) count as 1, so models with them are under-estimated.
"""
import json, struct, sys

# BuiltinOperator values (tensorflow/lite/schema/schema.fbs). Only names used for reporting; FLOPs use the codes.
OPS = {0: "ADD", 1: "AVERAGE_POOL_2D", 2: "CONCATENATION", 3: "CONV_2D", 4: "DEPTHWISE_CONV_2D", 6: "DEQUANTIZE",
       9: "FULLY_CONNECTED", 11: "L2_NORMALIZATION", 14: "LOGISTIC", 17: "MAX_POOL_2D", 18: "MUL", 19: "RELU",
       21: "RELU6", 22: "RESHAPE", 23: "RESIZE_BILINEAR", 25: "SOFTMAX", 28: "TANH", 34: "PAD", 36: "GATHER",
       39: "TRANSPOSE", 40: "MEAN", 41: "SUB", 42: "DIV", 43: "SQUEEZE", 45: "STRIDED_SLICE", 47: "EXP", 49: "SPLIT",
       53: "CAST", 65: "SLICE", 67: "TRANSPOSE_CONV", 74: "SUM", 75: "SQRT", 76: "RSQRT", 78: "POW", 114: "QUANTIZE",
       117: "HARD_SWISH", 126: "BATCH_MATMUL", 150: "GELU"}
CONV, DW, FC, TCONV, BMM, DEQUANT = 3, 4, 9, 67, 126, 6
# TensorType → (name, bytes per element)
TYPES = {0: ("float32", 4), 1: ("float16", 2), 2: ("int32", 4), 3: ("uint8", 1), 4: ("int64", 8), 5: ("string", 1),
         6: ("bool", 1), 7: ("int16", 2), 9: ("int8", 1), 10: ("float64", 8)}


class Table:
    """A flatbuffer table at absolute offset pos of buf."""

    def __init__(self, buf, pos):
        self.buf, self.pos = buf, pos
        vt = pos - struct.unpack_from("<i", buf, pos)[0]
        self.vt, self.vtlen = vt, struct.unpack_from("<H", buf, vt)[0]

    def _off(self, field):
        o = 4 + 2 * field
        if o >= self.vtlen:
            return 0
        return struct.unpack_from("<H", self.buf, self.vt + o)[0]

    def scalar(self, field, fmt, default=0):
        o = self._off(field)
        return struct.unpack_from("<" + fmt, self.buf, self.pos + o)[0] if o else default

    def _indirect(self, field):
        o = self._off(field)
        if not o:
            return None
        p = self.pos + o
        return p + struct.unpack_from("<I", self.buf, p)[0]

    def table(self, field):
        p = self._indirect(field)
        return Table(self.buf, p) if p is not None else None

    def vector(self, field):
        """(start, length) of a vector field, or (0, 0)."""
        p = self._indirect(field)
        if p is None:
            return 0, 0
        return p + 4, struct.unpack_from("<I", self.buf, p)[0]

    def ints(self, field, fmt="i"):
        start, n = self.vector(field)
        return list(struct.unpack_from("<%d%s" % (n, fmt), self.buf, start)) if n else []

    def tables(self, field):
        start, n = self.vector(field)
        out = []
        for i in range(n):
            p = start + 4 * i
            out.append(Table(self.buf, p + struct.unpack_from("<I", self.buf, p)[0]))
        return out


def prod(xs):
    n = 1
    for x in xs:
        n *= max(int(x), 1)
    return n


def analyse(path):
    buf = open(path, "rb").read()
    model = Table(buf, struct.unpack_from("<I", buf, 0)[0])
    codes = []
    for oc in model.tables(1):
        dep, code = oc.scalar(0, "b"), oc.scalar(3, "i")
        codes.append(max(dep, code))  # builtin_code supersedes deprecated_builtin_code (127 = placeholder)
    buffers = model.tables(4)

    def buffer_bytes(i):
        if i <= 0 or i >= len(buffers):
            return 0
        b = buffers[i]
        n = b.vector(0)[1]
        return n or b.scalar(2, "Q")  # inline data, or offset/size for models > 2 GB

    sg = model.tables(2)[0]
    tensors = []
    for t in sg.tables(0):
        typ = t.scalar(1, "b")
        q = t.table(4)
        quantised = bool(q and q.vector(2)[1])
        shape = t.ints(0)
        tensors.append({"shape": shape, "type": typ, "const": buffer_bytes(t.scalar(2, "I")) > 0,
                        "bytes": prod(shape) * TYPES.get(typ, ("?", 4))[1], "quant": quantised})
    ops = [(codes[o.scalar(0, "I")], o.ints(1), o.ints(2)) for o in sg.tables(3)]

    # Tensors produced by DEQUANTIZE of a constant count as constants of the source dtype (fp16-weight models).
    deq_src = {}
    for code, ins, outs in ops:
        if code == DEQUANT and ins and ins[0] >= 0 and tensors[ins[0]]["const"]:
            deq_src[outs[0]] = ins[0]

    flops_by_op, weight_bytes_by_type = {}, {}
    act_types = set()
    for code, ins, outs in ops:
        out = tensors[outs[0]] if outs else None
        oe = prod(out["shape"]) if out else 0
        f = 0
        w = None
        if code in (CONV, DW, TCONV, FC) and len(ins) >= 2:
            w = ins[1] if code != TCONV else ins[1]
            ws = tensors[w]["shape"]
            if code == CONV:
                f = 2 * oe * prod(ws[1:])  # filter [cout, kh, kw, cin]
            elif code == DW:
                f = 2 * oe * prod(ws[1:3])  # filter [1, kh, kw, cout]
            elif code == TCONV:
                f = 2 * prod(tensors[ins[2]]["shape"]) * prod(ws[1:]) if len(ins) > 2 else 0
            else:  # FC: weights [out, in]
                f = 2 * (oe // max(ws[0], 1)) * prod(ws)
            if ins[0] >= 0:
                act_types.add(tensors[ins[0]]["type"])
            if len(ins) > 2 and code == TCONV:
                act_types.add(tensors[ins[2]]["type"])
        elif code == BMM and len(ins) >= 2:
            a = tensors[ins[0]]["shape"]
            f = 2 * oe * (a[-1] if a else 1)  # assumes adj_x = false
            act_types.add(tensors[ins[0]]["type"])
            if tensors[ins[1]]["const"] or ins[1] in deq_src:
                w = ins[1]
        else:
            f = oe
        if w is not None and w >= 0:
            src = deq_src.get(w, w)
            if tensors[src]["const"]:
                typ = TYPES.get(tensors[src]["type"], ("?", 0))[0]
                weight_bytes_by_type[typ] = weight_bytes_by_type.get(typ, 0) + tensors[src]["bytes"]
        name = OPS.get(code, "op%d" % code)
        flops_by_op[name] = flops_by_op.get(name, 0) + f

    # Peak live activations: a tensor lives from its producer (or the start, for graph inputs) to its last reader.
    last_use = {}
    for i, (_, ins, outs) in enumerate(ops):
        for t in ins + outs:
            if t >= 0:
                last_use[t] = i
    live = {t for t in sg.ints(1) if t >= 0}
    cur = sum(tensors[t]["bytes"] for t in live)
    peak = cur
    for i, (_, ins, outs) in enumerate(ops):
        for t in outs:
            if t >= 0 and not tensors[t]["const"] and t not in live:
                live.add(t)
                cur += tensors[t]["bytes"]
        peak = max(peak, cur)
        for t in list(live):
            if last_use.get(t, -1) <= i and t not in sg.ints(2):
                live.discard(t)
                cur -= tensors[t]["bytes"]

    total = sum(flops_by_op.values())
    wdtype = max(weight_bytes_by_type, key=weight_bytes_by_type.get) if weight_bytes_by_type else ""
    float_acts = bool(act_types & {0, 1})
    if wdtype == "float16":
        quant = "fp16-weights"
    elif wdtype in ("int8", "uint8"):
        quant = "dynamic-int8" if float_acts else "int8"
    else:
        quant = "none"
    shares = {k: round(v / total, 3) for k, v in sorted(flops_by_op.items(), key=lambda kv: -kv[1]) if total and v / total >= 0.01}
    const_bytes = sum(t["bytes"] for t in tensors if t["const"])
    # The first keys are the manifest's compute object; opShares, opCount and inputShape are for the reader.
    return {"gflopsPerInvoke": round(total / 1e9, 4), "weightDtype": wdtype, "quant": quant,
            "peakActivationMB": round(peak / (1 << 20), 1), "weightsMB": round(const_bytes / (1 << 20), 1),
            "ops": list(shares), "opShares": shares, "opCount": len(ops),
            "inputShape": tensors[sg.ints(1)[0]]["shape"] if sg.ints(1) else []}


def main(argv):
    if not argv or argv[0] in ("-h", "--help"):
        print(__doc__)
        return 2
    path, invokes, as_json = argv[0], 1, "--json" in argv
    if "--invokes" in argv:
        invokes = int(argv[argv.index("--invokes") + 1])
    r = analyse(path)
    r["invokesPerRequest"] = invokes
    if as_json:
        print(json.dumps(r, indent=2))
        return 0
    for k, v in r.items():
        print("%-18s %s" % (k, v))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
