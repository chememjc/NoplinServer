// noplin-rsa.js — browser-side RSA for Joplin PPK (public-private key) interop.
//
// A clean-room implementation of the RSA operations Joplin clients perform on
// share keys (packages/lib/services/e2ee/ppk.ts + RSA.node.ts, observed as a
// wire spec): RSAES-PKCS1-v1_5 ("pkcs1" scheme in node-rsa) over 2048-bit
// keys, with node-rsa's multi-block behaviour — plaintext is split into
// (k - 11)-byte chunks, each padded and encrypted independently, and the
// k-byte ciphertext blocks are concatenated (ECB-style). Keys travel as PEM:
// PKCS#1 ("RSA PUBLIC/PRIVATE KEY", node-rsa's export format) with SPKI/PKCS#8
// ("PUBLIC/PRIVATE KEY") accepted too, since mobile clients' RSA libraries
// may emit those.
//
// WebCrypto cannot be used here: SubtleCrypto has no RSAES-PKCS1-v1_5
// encryption (only OAEP) and no PKCS#1 PEM import, so the arithmetic is done
// with BigInt.
//
// Security note (deliberate trade-off): BigInt arithmetic is not
// constant-time. These operations run only in the account owner's own
// browser, on their own keys, with no remote party able to submit ciphertexts
// and observe timing or padding-failure behaviour — the classic
// Bleichenbacher/timing-oracle setting does not apply. An attacker able to
// run script in this page already has the master password field. Verified
// for interoperability against node-rsa (the library Joplin's desktop/CLI
// clients use) by testdata/rsa/conformance.mjs.
//
// Loaded by the browser as window.NoplinRSA and by Node (conformance
// harness) via module.exports.

(function (root, factory) {
	if (typeof module === 'object' && module.exports) {
		module.exports = factory();
	} else {
		root.NoplinRSA = factory();
	}
}(typeof self !== 'undefined' ? self : this, function () {
	'use strict';

	// --- byte helpers ---------------------------------------------------------

	function b64ToBytes(b64) {
		var bin = atob(b64);
		var out = new Uint8Array(bin.length);
		for (var i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
		return out;
	}

	function bytesToB64(bytes) {
		var bin = '';
		for (var i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
		return btoa(bin);
	}

	function bytesToBig(bytes) {
		var v = 0n;
		for (var i = 0; i < bytes.length; i++) v = (v << 8n) | BigInt(bytes[i]);
		return v;
	}

	// bigToBytes writes v big-endian into exactly len bytes (I2OSP).
	function bigToBytes(v, len) {
		var out = new Uint8Array(len);
		for (var i = len - 1; i >= 0; i--) {
			out[i] = Number(v & 0xffn);
			v >>= 8n;
		}
		if (v !== 0n) throw new Error('RSA: integer too large for ' + len + ' bytes');
		return out;
	}

	function randomBytes(n) {
		var b = new Uint8Array(n);
		globalThis.crypto.getRandomValues(b);
		return b;
	}

	// --- PEM / ASN.1 DER ------------------------------------------------------

	function pemToDer(pem, wantLabels) {
		var m = /-----BEGIN ([A-Z0-9 ]+)-----([\s\S]+?)-----END \1-----/.exec(pem);
		if (!m) throw new Error('RSA: not a PEM key');
		if (wantLabels.indexOf(m[1]) < 0) {
			throw new Error('RSA: unsupported PEM type "' + m[1] + '" (expected ' + wantLabels.join(' or ') + ')');
		}
		return { label: m[1], der: b64ToBytes(m[2].replace(/[^A-Za-z0-9+/=]/g, '')) };
	}

	// derReader walks DER TLVs. Only what RSA key structures need: SEQUENCE
	// (0x30), INTEGER (0x02), BIT STRING (0x03), OCTET STRING (0x04),
	// NULL (0x05), OID (0x06).
	function derReader(bytes, start, end) {
		var pos = start;
		return {
			atEnd: function () { return pos >= end; },
			next: function () {
				if (pos + 2 > end) throw new Error('RSA: truncated DER');
				var tag = bytes[pos++];
				var len = bytes[pos++];
				if (len & 0x80) {
					var n = len & 0x7f;
					if (n < 1 || n > 4 || pos + n > end) throw new Error('RSA: bad DER length');
					len = 0;
					for (var i = 0; i < n; i++) len = (len << 8) | bytes[pos++];
				}
				if (pos + len > end) throw new Error('RSA: DER value overruns buffer');
				var tlv = { tag: tag, start: pos, end: pos + len };
				pos = tlv.end;
				return tlv;
			},
		};
	}

	function readInt(bytes, tlv) {
		if (tlv.tag !== 0x02) throw new Error('RSA: expected DER INTEGER, got tag ' + tlv.tag);
		var s = tlv.start;
		while (s < tlv.end - 1 && bytes[s] === 0) s++; // strip leading zero pad
		return bytesToBig(bytes.subarray(s, tlv.end));
	}

	// unwrapSequence returns a reader over the contents of the outer SEQUENCE.
	function unwrapSequence(bytes) {
		var outer = derReader(bytes, 0, bytes.length).next();
		if (outer.tag !== 0x30) throw new Error('RSA: expected DER SEQUENCE');
		return derReader(bytes, outer.start, outer.end);
	}

	// parseRsaPublicDer parses a PKCS#1 RSAPublicKey ::= SEQUENCE { n, e }.
	function parseRsaPublicDer(bytes) {
		var r = unwrapSequence(bytes);
		var n = readInt(bytes, r.next());
		var e = readInt(bytes, r.next());
		return makePublic(n, e);
	}

	// parseRsaPrivateDer parses a PKCS#1 RSAPrivateKey ::= SEQUENCE
	// { version, n, e, d, p, q, dP, dQ, qInv }.
	function parseRsaPrivateDer(bytes) {
		var r = unwrapSequence(bytes);
		var version = readInt(bytes, r.next());
		if (version !== 0n) throw new Error('RSA: multi-prime private keys are not supported');
		var k = {
			n: readInt(bytes, r.next()),
			e: readInt(bytes, r.next()),
			d: readInt(bytes, r.next()),
			p: readInt(bytes, r.next()),
			q: readInt(bytes, r.next()),
			dp: readInt(bytes, r.next()),
			dq: readInt(bytes, r.next()),
			qinv: readInt(bytes, r.next()),
		};
		k.kBytes = byteLen(k.n);
		return k;
	}

	// spkiUnwrap extracts the inner RSAPublicKey DER from a SubjectPublicKeyInfo:
	// SEQUENCE { SEQUENCE { OID, NULL }, BIT STRING { RSAPublicKey } }.
	function spkiUnwrap(bytes) {
		var r = unwrapSequence(bytes);
		r.next(); // AlgorithmIdentifier — trust the caller passed an RSA key
		var bits = r.next();
		if (bits.tag !== 0x03) throw new Error('RSA: expected BIT STRING in SPKI');
		if (bytes[bits.start] !== 0) throw new Error('RSA: unsupported BIT STRING padding');
		return bytes.subarray(bits.start + 1, bits.end);
	}

	// pkcs8Unwrap extracts the inner RSAPrivateKey DER from a PKCS#8
	// PrivateKeyInfo: SEQUENCE { version, AlgorithmIdentifier, OCTET STRING }.
	function pkcs8Unwrap(bytes) {
		var r = unwrapSequence(bytes);
		r.next(); // version
		r.next(); // AlgorithmIdentifier
		var oct = r.next();
		if (oct.tag !== 0x04) throw new Error('RSA: expected OCTET STRING in PKCS#8');
		return bytes.subarray(oct.start, oct.end);
	}

	function byteLen(n) {
		var bits = n.toString(16).length * 4; // close enough: hex digits * 4
		return Math.ceil(bits / 8);
	}

	function makePublic(n, e) {
		return { n: n, e: e, kBytes: byteLen(n) };
	}

	function importPublicPem(pem) {
		var p = pemToDer(pem, ['RSA PUBLIC KEY', 'PUBLIC KEY']);
		var der = p.label === 'PUBLIC KEY' ? spkiUnwrap(p.der) : p.der;
		return parseRsaPublicDer(der);
	}

	function importPrivatePem(pem) {
		var p = pemToDer(pem, ['RSA PRIVATE KEY', 'PRIVATE KEY']);
		var der = p.label === 'PRIVATE KEY' ? pkcs8Unwrap(p.der) : p.der;
		return parseRsaPrivateDer(der);
	}

	// --- modular arithmetic ---------------------------------------------------

	function modPow(base, exp, mod) {
		base %= mod;
		var result = 1n;
		while (exp > 0n) {
			if (exp & 1n) result = (result * base) % mod;
			base = (base * base) % mod;
			exp >>= 1n;
		}
		return result;
	}

	// privateOp computes c^d mod n via CRT when the factors are available.
	function privateOp(key, c) {
		if (!key.p || !key.q) return modPow(c, key.d, key.n);
		var m1 = modPow(c % key.p, key.dp, key.p);
		var m2 = modPow(c % key.q, key.dq, key.q);
		var h = (key.qinv * (((m1 - m2) % key.p) + key.p)) % key.p;
		return m2 + key.q * h;
	}

	// --- EME-PKCS1-v1_5 -------------------------------------------------------

	function padEncrypt(msg, k) {
		if (msg.length > k - 11) throw new Error('RSA: message too long for key');
		var em = new Uint8Array(k);
		em[0] = 0x00;
		em[1] = 0x02;
		var psLen = k - msg.length - 3;
		// PS must be nonzero random bytes; draw batches and drop zeros.
		var filled = 0;
		while (filled < psLen) {
			var batch = randomBytes(psLen - filled + 8);
			for (var i = 0; i < batch.length && filled < psLen; i++) {
				if (batch[i] !== 0) em[2 + filled++] = batch[i];
			}
		}
		em[2 + psLen] = 0x00;
		em.set(msg, 3 + psLen);
		return em;
	}

	function unpadDecrypt(em) {
		// Local decryption of the user's own data: throwing detailed errors is
		// fine here (no remote padding oracle — see file header).
		if (em.length < 11 || em[0] !== 0x00 || em[1] !== 0x02) {
			throw new Error('RSA: decryption failed (bad padding)');
		}
		var sep = -1;
		for (var i = 2; i < em.length; i++) {
			if (em[i] === 0x00) { sep = i; break; }
		}
		if (sep < 10) throw new Error('RSA: decryption failed (bad padding)');
		return em.subarray(sep + 1);
	}

	// --- multi-block encrypt / decrypt (node-rsa compatible) ------------------

	function encryptBytes(pubKey, data) {
		var k = pubKey.kBytes;
		var step = k - 11;
		var blocks = [];
		var off = 0;
		// Always at least one block, so empty input yields one padded block —
		// matching node-rsa.
		do {
			var chunk = data.subarray(off, off + step);
			off += step;
			var em = padEncrypt(chunk, k);
			var c = modPow(bytesToBig(em), pubKey.e, pubKey.n);
			blocks.push(bigToBytes(c, k));
		} while (off < data.length);
		var out = new Uint8Array(blocks.length * k);
		for (var i = 0; i < blocks.length; i++) out.set(blocks[i], i * k);
		return out;
	}

	function decryptBytes(privKey, data) {
		var k = privKey.kBytes;
		if (data.length === 0 || data.length % k !== 0) {
			throw new Error('RSA: ciphertext length is not a multiple of the key size');
		}
		var parts = [];
		var total = 0;
		for (var off = 0; off < data.length; off += k) {
			var c = bytesToBig(data.subarray(off, off + k));
			if (c >= privKey.n) throw new Error('RSA: ciphertext block out of range');
			var em = bigToBytes(privateOp(privKey, c), k);
			var m = unpadDecrypt(em);
			parts.push(m);
			total += m.length;
		}
		var out = new Uint8Array(total);
		var pos = 0;
		for (var i = 0; i < parts.length; i++) { out.set(parts[i], pos); pos += parts[i].length; }
		return out;
	}

	// --- string-level API (what the seal/unseal flows use) --------------------

	// encryptUtf8ToB64 mirrors node-rsa's key.encrypt(str, 'buffer', 'utf8')
	// followed by .toString('base64') — the exact transform Joplin applies to
	// the plaintext master key when sealing it to a recipient's public key.
	function encryptUtf8ToB64(pubKey, str) {
		return bytesToB64(encryptBytes(pubKey, new TextEncoder().encode(str)));
	}

	// decryptB64ToUtf8 mirrors key.decrypt(buffer, 'utf8').
	function decryptB64ToUtf8(privKey, b64) {
		return new TextDecoder().decode(decryptBytes(privKey, b64ToBytes(b64)));
	}

	return {
		importPublicPem: importPublicPem,
		importPrivatePem: importPrivatePem,
		encryptUtf8ToB64: encryptUtf8ToB64,
		decryptB64ToUtf8: decryptB64ToUtf8,
		// exposed for tests
		_encryptBytes: encryptBytes,
		_decryptBytes: decryptBytes,
		_modPow: modPow,
	};
}));
