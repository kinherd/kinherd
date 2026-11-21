# SPDX-License-Identifier: Apache-2.0
"""Generate the sealing test vectors (docs/E2E.md §9) shared by every implementation.

    python3 gen_sealing_vectors.py [--go-rfc9180 $(go env GOROOT)/src/crypto/hpke/testdata/rfc9180.json] > vectors.json

Everything is deterministic except the es256 signature (ECDSA with random k): rerunning changes only that value.
With --go-rfc9180 the HPKE core is first checked against Go's accumulated RFC 9180 vector for this suite (1000
seal/open pairs), then the first three RFC A.2.1 encryptions are written out explicitly for implementations that
cannot reproduce the accumulated form.
"""

import argparse
import base64
import hashlib
import json
import sys

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec

import aigw_sealing as s

RFC_INFO = bytes.fromhex("4f6465206f6e2061204772656369616e2055726e")
RFC_IKME = bytes.fromhex("909a9b35d3dc4713a5e72a4da274b55d3d3821a37e5d099e74a647db583a904b")
RFC_IKMR = bytes.fromhex("1ac01f181fdf9f352797655161c58b75c656a6cc2716dcb66372da835542e1df")


def check_go_accumulated(path):
    vs = json.load(open(path))
    v = [x for x in vs if (x["mode"], x["kem_id"], x["kdf_id"], x["aead_id"]) == (0, 0x20, 1, 3)][0]
    sk_e, _ = s.derive_key_pair(bytes.fromhex(v["ikmE"]))
    sk_r, pk_r = s.derive_key_pair(bytes.fromhex(v["ikmR"]))
    assert pk_r.hex() == v["pkRm"], "pkRm"
    info = bytes.fromhex(v["info"])
    enc, snd = s.setup_base_s(pk_r, info, sk_e)
    assert enc.hex() == v["enc"], "enc"
    rcv = s.setup_base_r(enc, sk_r, info)
    stream = hashlib.shake_128(b"").digest(1000 * 2 * 257)
    pos, sink = 0, hashlib.shake_128()

    def draw():
        nonlocal pos
        n = stream[pos]
        b = stream[pos + 1:pos + 1 + n]
        pos += 1 + n
        return b

    for _ in range(1000):
        aad, pt = draw(), draw()
        ct = snd.seal(aad, pt)
        sink.update(ct)
        assert rcv.open(aad, ct) == pt
    assert sink.digest(16).hex() == v["encryptions_accumulated"], "encryptions_accumulated"
    print("RFC 9180 accumulated vector OK", file=sys.stderr)


def b64(b):
    return base64.b64encode(b).decode()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--go-rfc9180")
    a = ap.parse_args()
    if a.go_rfc9180:
        check_go_accumulated(a.go_rfc9180)

    out = {"suite": {"kem": "0x0020", "kdf": "0x0001", "aead": "0x0003"}}

    # RFC 9180 A.2.1 (base mode), first three encryptions written out.
    sk_e, pk_e = s.derive_key_pair(RFC_IKME)
    sk_r, pk_r = s.derive_key_pair(RFC_IKMR)
    enc, snd = s.setup_base_s(pk_r, RFC_INFO, sk_e)
    encs = []
    pt = b"Beauty is truth, truth beauty"
    for i in range(3):
        aad = f"Count-{i}".encode()
        encs.append({"seq": i, "aad": aad.hex(), "pt": pt.hex(), "ct": snd.seal(aad, pt).hex()})
    out["rfc9180"] = {"info": RFC_INFO.hex(), "ikmE": RFC_IKME.hex(), "ikmR": RFC_IKMR.hex(), "skEm": sk_e.hex(),
                      "pkEm": pk_e.hex(), "skRm": sk_r.hex(), "pkRm": pk_r.hex(), "enc": enc.hex(),
                      "key": snd.key.hex(), "baseNonce": snd.base_nonce.hex(), "encryptions": encs}

    # Job key bundle signed by an Ed25519 device key.
    job_sk = bytes(range(0x40, 0x60))
    job_pub = s.x25519_public(job_sk)
    dev_seed = bytes(range(0x60, 0x80))
    iat, exp = 1798761600, 1798761600 + 7 * 86400
    bundle = s.sign_jobkey_ed25519(job_pub, dev_seed, iat, exp)
    jk = s.JobKey.from_json(bundle)
    jk.validate(now=iat + 60)
    out["jobKey"] = {"jobSk": job_sk.hex(), "jobPub": job_pub.hex(), "kid": jk.kid, "deviceSeed": dev_seed.hex(),
                     "bundle": bundle, "message": s.jobkey_message(jk.kid, bundle["pub"], iat, exp).decode(),
                     "fingerprint": jk.fingerprint, "short": s.short_fingerprint(jk.fingerprint), "now": iat + 60}

    # The same job key signed by a P-256 device key (es256, the Android Keystore form). Verify only.
    ek = ec.derive_private_key(int.from_bytes(bytes(range(0x80, 0xa0)), "big"), ec.SECP256R1())
    spki = ek.public_key().public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
    msg = s.jobkey_message(jk.kid, bundle["pub"], iat, exp)
    eb = {"v": 1, "kid": jk.kid, "pub": bundle["pub"], "iat": iat, "exp": exp, "device": {"alg": "es256", "pub": b64(spki)},
          "sig": b64(ek.sign(msg, ec.ECDSA(hashes.SHA256())))}
    s.JobKey.from_json(eb).validate(now=iat + 60)
    out["jobKeyES256"] = {"bundle": eb, "fingerprint": s.fingerprint(spki), "now": iat + 60}

    # A sealed request (relay: empty jti) and its sealed response.
    binding = s.Binding("pixel-7-pro", "clip-l14-336", "")
    req_ske, rk_sk, resp_ske = bytes(range(0xa0, 0xc0)), bytes(range(0xc0, 0xe0)), bytes(range(0xe0, 0x100))
    body = b"\xff\xd8\xff\xe0 not really a jpeg"
    env, pending = s.seal_request(job_pub, binding, "image/jpeg", body, now=iat + 30, _sk_e=req_ske, _rk_sk=rk_sk)
    opened = s.open_request(job_sk, binding, env)
    assert opened.body == body and opened.iat == iat + 30
    resp_body = b'{"model":{"id":"clip-l14-336","version":"1"},"output":{"embedding":[0.5,-0.25]},"ms":41}'
    renv = opened.seal_response("application/json", resp_body, _sk_e=resp_ske)
    assert pending.open_response(renv) == ("application/json", resp_body)
    out["request"] = {"node": binding.node, "model": binding.model, "jti": "", "iat": iat + 30, "contentType": "image/jpeg",
                      "body": body.hex(), "ephemeralSk": req_ske.hex(), "responseSk": rk_sk.hex(),
                      "responsePub": s.x25519_public(rk_sk).hex(), "envelope": env.hex()}
    out["response"] = {"contentType": "application/json", "body": resp_body.hex(), "ephemeralSk": resp_ske.hex(),
                       "envelope": renv.hex()}

    # A direct request: the ticket's jti is bound too (DIRECT.md vector 1's jti).
    db = s.Binding("pixel-7-pro", "clip-l14-336", "00112233445566778899aabbccddeeff")
    denv, _ = s.seal_request(job_pub, db, "text/plain; charset=utf-8", b"hello", now=iat + 30,
                             _sk_e=bytes(range(0x10, 0x30)), _rk_sk=bytes(range(0x30, 0x50)))
    out["directRequest"] = {"node": db.node, "model": db.model, "jti": db.jti, "iat": iat + 30,
                            "contentType": "text/plain; charset=utf-8", "body": b"hello".hex(),
                            "ephemeralSk": bytes(range(0x10, 0x30)).hex(), "responseSk": bytes(range(0x30, 0x50)).hex(),
                            "envelope": denv.hex()}
    json.dump(out, sys.stdout, indent=1)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
