#!/usr/bin/env python3
"""Record the Python wire layer's behavior as fixtures for the Go port.

    python tools/record_go_fixtures.py          # rewrite the fixture file
    python tools/record_go_fixtures.py --check  # Python still matches the committed fixtures

The Go tests in internal/protocol/gs replay these vectors byte for byte. The RSA
key in the fixtures is generated here for tests only and protects nothing.
Payload-size limits are tested in Go directly to keep this file small.
Values are hex; GS data items are {"s": hex}, {"b": hex} or {"l": [...]}.
"""
from __future__ import annotations

import argparse
import json
from pathlib import Path
import random
import subprocess
import sys

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "src"))

from cryptography.hazmat.primitives import serialization  # noqa: E402
from cryptography.hazmat.primitives.asymmetric import padding, rsa  # noqa: E402

from ubisoft import crypto, data, gsxor  # noqa: E402
from ubisoft.frame import GSHeader  # noqa: E402
from ubisoft.router import make_frame  # noqa: E402

OUTPUT = ROOT / "internal" / "protocol" / "gs" / "testdata" / "vectors.json"
SEED = 20261208


def to_json(value):
    if isinstance(value, str):
        return {"s": value.encode("utf-8", errors="surrogateescape").hex()}
    if isinstance(value, bytes):
        return {"b": value.hex()}
    return {"l": [to_json(item) for item in value]}


def from_json(value):
    if "s" in value:
        return bytes.fromhex(value["s"]).decode("utf-8", errors="surrogateescape")
    if "b" in value:
        return bytes.fromhex(value["b"])
    return [from_json(item) for item in value["l"]]


def nested(depth):
    value = []
    for _ in range(depth):
        value = [value]
    return value


def random_text(rng):
    choice = rng.randrange(4)
    if choice == 0:
        return ""
    if choice == 1:
        return str(rng.randrange(-100000, 1000000))
    raw = bytes(rng.randrange(1, 256) for _ in range(rng.randrange(1, 24)))
    return raw.decode("utf-8", errors="surrogateescape")


def random_values(rng, depth=0):
    values = []
    for _ in range(rng.randrange(0, 6)):
        kind = rng.randrange(5 if depth < 4 else 3)
        if kind <= 1:
            values.append(random_text(rng))
        elif kind == 2:
            values.append(rng.randbytes(rng.randrange(0, 40)))
        else:
            values.append(random_values(rng, depth + 1))
    return values


def build():
    rng = random.Random(SEED)
    vectors = {"comment": __doc__.strip().splitlines()[0]}

    headers = [bytes.fromhex(h) for h in ("000006000000", "00000cdb0110", "0000ffc2ff4f", "2dc6c0ffffff")]
    headers += [GSHeader(rng.randrange(6, 3_000_001), rng.randrange(4), rng.randrange(64), rng.randrange(256),
                         rng.randrange(16), rng.randrange(16)).encode() for _ in range(20)]
    vectors["headers"] = [{"wire": h.hex(), **{k: getattr(GSHeader.decode(h), k) for k in (
        "size", "property", "priority", "message_type", "sender", "receiver")}} for h in headers]
    vectors["bad_headers"] = ["000005000000", "2dc6c1000000", "ffffff000000", "0000060000"]

    samples = [[], ["1", ["1", "260", bytes(range(16))]], ["", [], b""], [nested(15)],
               ["café", "\udcff\udcfe"], ["-12", "0"]]
    samples += [random_values(rng) for _ in range(60)]
    samples.append(["x"] * 1024)
    vectors["data"] = [{"wire": data.encode(v).hex(), "values": [to_json(i) for i in v]} for v in samples]
    vectors["data_errors"] = [h.hex() for h in (
        b"sabc", b"b\x00\x00", b"b\x00\x00\x00\x05abc", b"]", b"[s1\x00", b"x", b"s1\x00]",
        b"[" * 17 + b"]" * 17, b"s\x00" * 1025)]
    vectors["encode_errors"] = [[to_json(i) for i in v] for v in (
        ["a\x00b"], [nested(16)], ["x"] * 1025)]

    lengths = list(range(0, 130)) + [255, 256, 257, 1000, 1024]
    xor = []
    for length in lengths:
        plain = rng.randbytes(length)
        xor.append({"plain": plain.hex(), "wire": gsxor.encrypt(plain).hex()})
    vectors["xor"] = xor

    blowfish = []
    for length in (0, 1, 7, 8, 9, 15, 16, 17, 31, 64, 300):
        for key_size in (4, 16, 56):
            key, plain = rng.randbytes(key_size), rng.randbytes(length)
            blowfish.append({"key": key.hex(), "plain": plain.hex(),
                             "wire": crypto.encrypt_payload(key, plain).hex()})
    vectors["blowfish"] = blowfish
    key = bytes(range(16))
    good = bytes.fromhex(blowfish[3]["wire"])
    vectors["blowfish_errors"] = [{"key": key.hex(), "wire": w.hex()} for w in (
        b"", b"\x00", good[:-3] + good[-2:], good[:-2] + b"\x09\x00", good[:-2] + b"\x00\x00" + b"")]

    frames = []
    for request, fields in ((bytes.fromhex("00000cdb0110"), ["1", ["1", "4", b"abcd"]]),
                            (bytes.fromhex("000020013f21"), ["0", "name", ["a", ["b"]]]),
                            (bytes.fromhex("000006d1c0ff"), [])):
        frames.append({"request": request.hex(), "fields": [to_json(i) for i in fields],
                       "frame": make_frame(GSHeader.decode(request), fields).hex()})
    vectors["make_frame"] = frames

    # Generate the router key the way the service does (cryptography refuses
    # sub-1024-bit generation but loads such keys).
    pem = subprocess.run(["openssl", "genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:512"],
                         capture_output=True, check=True).stdout
    key = serialization.load_pem_private_key(pem, password=None)
    numbers = key.private_numbers()
    public = numbers.public_numbers
    gs_public = crypto.GSPublicKey(512, public.n, public.e).encode()
    ciphertexts = []
    for size in (0, 1, 16, 53):
        plain = rng.randbytes(size)
        ciphertexts.append({"plain": plain.hex(), "ciphertext": key.public_key().encrypt(plain, padding.PKCS1v15()).hex()})
    vectors["rsa"] = {
        "pkcs8": key.private_bytes(serialization.Encoding.DER, serialization.PrivateFormat.PKCS8,
                                   serialization.NoEncryption()).hex(),
        "n": format(public.n, "x"), "e": format(public.e, "x"), "d": format(numbers.d, "x"),
        "p": format(numbers.p, "x"), "q": format(numbers.q, "x"),
        "gs_public": gs_public.hex(), "ciphertexts": ciphertexts}
    other = rsa.generate_private_key(public_exponent=3, key_size=1024).public_key().public_numbers()
    vectors["public_keys"] = [gs_public.hex(), crypto.GSPublicKey(1024, other.n, other.e).encode().hex(),
                              crypto.GSPublicKey(600, public.n, public.e).encode().hex()]
    vectors["public_key_errors"] = [h.hex() for h in (
        gs_public[:-1],
        (507).to_bytes(4, "little") + gs_public[4:],
        (1025).to_bytes(4, "little") + gs_public[4:],
        (511).to_bytes(4, "little") + gs_public[4:],
        gs_public[:132] + (4).to_bytes(128, "big"),
        gs_public[:132] + (1).to_bytes(128, "big"),
        gs_public[:4] + bytes(128) + (65537).to_bytes(128, "big"))]
    return vectors


def raises(function, *arguments):
    try:
        function(*arguments)
    except (ValueError, TypeError):
        return True
    return False


def check(vectors):
    """Verify the Python implementation against committed vectors."""
    problems = []
    def expect(condition, label):
        if not condition:
            problems.append(label)
    for item in vectors["headers"]:
        header = GSHeader.decode(bytes.fromhex(item["wire"]))
        expect(header.encode().hex() == item["wire"] and header.size == item["size"]
               and header.message_type == item["message_type"], f"header {item['wire']}")
    for wire in vectors["bad_headers"]:
        expect(raises(GSHeader.decode, bytes.fromhex(wire)), f"bad header {wire}")
    for item in vectors["data"]:
        values = [from_json(i) for i in item["values"]]
        expect(data.encode(values).hex() == item["wire"], "data encode")
        expect(data.decode(bytes.fromhex(item["wire"])) == values, "data decode")
    for wire in vectors["data_errors"]:
        expect(raises(data.decode, bytes.fromhex(wire)), "data error")
    for values in vectors["encode_errors"]:
        expect(raises(data.encode, [from_json(i) for i in values]), "encode error")
    for item in vectors["xor"]:
        expect(gsxor.encrypt(bytes.fromhex(item["plain"])).hex() == item["wire"], "xor encrypt")
        expect(gsxor.decrypt(bytes.fromhex(item["wire"])).hex() == item["plain"], "xor decrypt")
    for item in vectors["blowfish"]:
        key = bytes.fromhex(item["key"])
        expect(crypto.encrypt_payload(key, bytes.fromhex(item["plain"])).hex() == item["wire"], "blowfish encrypt")
        expect(crypto.decrypt_payload(key, bytes.fromhex(item["wire"])).hex() == item["plain"], "blowfish decrypt")
    for item in vectors["blowfish_errors"]:
        expect(raises(crypto.decrypt_payload, bytes.fromhex(item["key"]), bytes.fromhex(item["wire"])), "blowfish error")
    for item in vectors["make_frame"]:
        frame = make_frame(GSHeader.decode(bytes.fromhex(item["request"])), [from_json(i) for i in item["fields"]])
        expect(frame.hex() == item["frame"], "make_frame")
    secret = vectors["rsa"]
    key = serialization.load_der_private_key(bytes.fromhex(secret["pkcs8"]), password=None)
    expect(format(key.private_numbers().d, "x") == secret["d"], "rsa numbers")
    public = key.public_key().public_numbers()
    expect(crypto.GSPublicKey(512, public.n, public.e).encode().hex() == secret["gs_public"], "gs public")
    for item in secret["ciphertexts"]:
        plain = key.decrypt(bytes.fromhex(item["ciphertext"]), padding.PKCS1v15())
        expect(plain.hex() == item["plain"], "rsa decrypt")
    for wire in vectors["public_keys"]:
        expect(crypto.GSPublicKey.decode(bytes.fromhex(wire)).encode().hex() == wire, "public key")
    for wire in vectors["public_key_errors"]:
        expect(raises(crypto.GSPublicKey.decode, bytes.fromhex(wire)), "public key error")
    return problems


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--check", action="store_true", help="verify instead of rewriting the fixtures")
    args = parser.parse_args()
    if args.check:
        problems = check(json.loads(OUTPUT.read_text()))
        for problem in problems:
            print(f"mismatch: {problem}")
        print(f"Python wire layer {'differs from' if problems else 'matches'} {OUTPUT.relative_to(ROOT)}")
        return int(bool(problems))
    vectors = build()
    problems = check(vectors)
    if problems:
        raise SystemExit(f"generated vectors failed self-check: {problems}")
    OUTPUT.write_text(json.dumps(vectors, indent=1) + "\n")
    print(f"Wrote {OUTPUT.relative_to(ROOT)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
