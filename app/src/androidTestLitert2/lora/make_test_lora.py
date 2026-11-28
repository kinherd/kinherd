# SPDX-License-Identifier: Apache-2.0
"""Writes the tiny LoRA adapters the litert2 JNI smoke test loads on top of stories260K.gguf.

  python3 -I make_test_lora.py BASE.gguf OUT_DIR

Standard library only, deterministic (the same base gives the same bytes). For every attn_q / attn_v weight of the
base it writes a rank-4 F32 pair (lora_a ne = [n_in, 4], lora_b ne = [4, n_out]) with fixed pseudo-random values,
large enough to change greedy output. Outputs:
  stories260K-lora.gguf        a valid adapter (general.architecture = the base's)
  stories260K-lora-arch.gguf   the same tensors, architecture "gemma3": llama.cpp refuses it
  stories260K-alora.gguf       a valid adapter with adapter.alora.invocation_tokens: the engine refuses aLoRA
  stories260K-lora-shape.gguf  the base's architecture, but lora_b one row too long: llama.cpp refuses its shape
"""
import os
import struct
import sys

RANK = 4
ALIGN = 32
T_U32, T_I32, T_F32, T_STR, T_ARR, T_U64 = 4, 5, 6, 8, 9, 10
GGML_F32 = 0


def read_base(path):
    """Architecture name and (name, ne) of each tensor, from a GGUF v2/v3 header."""
    with open(path, "rb") as f:
        b = f.read()
    if b[:4] != b"GGUF":
        raise SystemExit("not a GGUF file")
    pos = 4
    (version,) = struct.unpack_from("<I", b, pos); pos += 4
    if version not in (2, 3):
        raise SystemExit("GGUF version %d" % version)
    n_t, n_kv = struct.unpack_from("<QQ", b, pos); pos += 16

    def s(p):
        (n,) = struct.unpack_from("<Q", b, p)
        return b[p + 8:p + 8 + n].decode(), p + 8 + n

    sizes = {0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

    def skip(t, p):
        if t == T_STR:
            return s(p)[1]
        if t == T_ARR:
            et, n = struct.unpack_from("<IQ", b, p); p += 12
            for _ in range(n):
                p = skip(et, p)
            return p
        return p + sizes[t]

    arch = None
    for _ in range(n_kv):
        k, pos = s(pos)
        (t,) = struct.unpack_from("<I", b, pos); pos += 4
        if k == "general.architecture":
            arch, pos = s(pos)
        else:
            pos = skip(t, pos)
    tensors = []
    for _ in range(n_t):
        name, pos = s(pos)
        (nd,) = struct.unpack_from("<I", b, pos); pos += 4
        ne = list(struct.unpack_from("<%dQ" % nd, b, pos)); pos += 8 * nd
        pos += 4 + 8  # type, offset
        tensors.append((name, ne))
    return arch, tensors


def values(n, seed):
    """n floats in [-0.5, 0.5) from a 32-bit LCG (deterministic, no random module state)."""
    out, x = [], seed & 0xFFFFFFFF
    for _ in range(n):
        x = (1664525 * x + 1013904223) & 0xFFFFFFFF
        out.append(x / 4294967296.0 - 0.5)
    return out


def gstr(v):
    e = v.encode()
    return struct.pack("<Q", len(e)) + e


def write(path, kvs, tensors):
    head = b"GGUF" + struct.pack("<IQQ", 3, len(tensors), len(kvs))
    for k, t, v in kvs:
        head += gstr(k) + struct.pack("<I", t)
        if t == T_STR:
            head += gstr(v)
        elif t == T_F32:
            head += struct.pack("<f", v)
        elif t == T_U32:
            head += struct.pack("<I", v)
        elif t == T_ARR:  # array of u32
            head += struct.pack("<IQ", T_U32, len(v)) + struct.pack("<%dI" % len(v), *v)
    data, off = b"", 0
    for name, ne, vals in tensors:
        head += gstr(name) + struct.pack("<I", len(ne)) + struct.pack("<%dQ" % len(ne), *ne)
        head += struct.pack("<IQ", GGML_F32, off)
        blob = struct.pack("<%df" % len(vals), *vals)
        blob += b"\0" * ((-len(blob)) % ALIGN)
        data += blob
        off += len(blob)
    head += b"\0" * ((-len(head)) % ALIGN)
    with open(path, "wb") as f:
        f.write(head + data)


def main():
    if len(sys.argv) != 3:
        raise SystemExit(__doc__)
    arch, base = read_base(sys.argv[1])
    out = sys.argv[2]
    pairs = []
    for i, (name, ne) in enumerate(base):
        if len(ne) != 2 or not (name.endswith(".attn_q.weight") or name.endswith(".attn_v.weight")):
            continue
        stem = name[: -len(".weight")]
        n_in, n_out = ne
        pairs.append((stem + ".weight.lora_a", [n_in, RANK], values(n_in * RANK, 2 * i + 1)))
        pairs.append((stem + ".weight.lora_b", [RANK, n_out], values(RANK * n_out, 2 * i + 2)))
    if not pairs:
        raise SystemExit("no attn_q / attn_v weights in the base")
    common = [("general.type", T_STR, "adapter"), ("adapter.type", T_STR, "lora"), ("adapter.lora.alpha", T_F32, float(RANK))]
    write(os.path.join(out, "stories260K-lora.gguf"), [("general.architecture", T_STR, arch)] + common, pairs)
    write(os.path.join(out, "stories260K-lora-arch.gguf"), [("general.architecture", T_STR, "gemma3")] + common, pairs)
    write(os.path.join(out, "stories260K-alora.gguf"),
          [("general.architecture", T_STR, arch)] + common + [("adapter.alora.invocation_tokens", T_ARR, [1, 2])], pairs)
    shape = [(n, [ne[0], ne[1] + 1], v + [0.0] * ne[0]) if n.endswith(".lora_b") else (n, ne, v) for n, ne, v in pairs]
    write(os.path.join(out, "stories260K-lora-shape.gguf"), [("general.architecture", T_STR, arch)] + common, shape)
    print("%s: %d tensors, architecture %s" % (out, len(pairs), arch))


if __name__ == "__main__":
    main()
