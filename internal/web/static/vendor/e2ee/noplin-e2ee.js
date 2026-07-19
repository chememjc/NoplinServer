// noplin-e2ee.js — browser-side Joplin end-to-end-encryption (E2EE) crypto.
//
// A clean-room reimplementation of the parts of Joplin's EncryptionService
// (packages/lib/services/e2ee/EncryptionService.ts + crypto.ts) needed to
// DECRYPT and RE-ENCRYPT Joplin items entirely in the browser. The server
// never sees the master password, the derived keys, or the plaintext.
//
// Verified byte-for-byte against real ciphertext produced by the official
// `joplin` CLI (v3.6.2) and against Joplin's own in-tree test vectors
// (cryptoTestUtils.ts). See testdata/e2ee/ and the conformance harness.
//
// JED blob layout (from EncryptionService.encodeHeader_/decodeHeaderBytes_):
//
//     "JED01"                     identifier (JED + 2-hex header-template version)
//     6-hex metadata length       = length of the metadata that follows, in hex
//     2-hex encryptionMethod      e.g. "0a" = 10 (StringV1)
//     32-char masterKeyId         hex-ish item id of the master key
//     then, repeated per block:
//       6-hex block length        length of the JSON that follows, in hex
//       JSON  {"salt","iv","ct"}  one AES-GCM (or SJCL) encrypted chunk
//
// Encryption methods (EncryptionService.EncryptionMethod):
//   1..7  SJCL (AES-CCM/OCB2) — legacy; decrypt-only via the vendored sjcl.js
//   8     KeyV1    AES-256-GCM, PBKDF2-SHA512 iter 220000, output hex   (master keys)
//   9     FileV1   AES-256-GCM, PBKDF2-SHA512 iter 3,      output base64 (resources)
//   10    StringV1 AES-256-GCM, PBKDF2-SHA512 iter 3,      output utf16le (notes) <-- default
//
// The same file is loaded by the browser (window.NoplinE2EE) and by Node for
// the conformance harness (module.exports). It depends only on WebCrypto
// (globalThis.crypto.subtle) plus, for legacy methods 1..7, a global `sjcl`.

(function (root, factory) {
	if (typeof module === 'object' && module.exports) {
		module.exports = factory(function () {
			// eslint-disable-next-line global-require
			try { return require('../sjcl/sjcl.js'); } catch (e) { return (typeof sjcl !== 'undefined' ? sjcl : null); }
		});
	} else {
		root.NoplinE2EE = factory(function () { return (typeof root.sjcl !== 'undefined' ? root.sjcl : null); });
	}
}(typeof self !== 'undefined' ? self : this, function (getSjcl) {
	'use strict';

	var subtle = (globalThis.crypto && globalThis.crypto.subtle) || null;
	var getRandom = function (n) {
		var b = new Uint8Array(n);
		globalThis.crypto.getRandomValues(b);
		return b;
	};

	// --- byte / string helpers ------------------------------------------------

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

	function bytesToHex(bytes) {
		var s = '';
		for (var i = 0; i < bytes.length; i++) {
			var h = bytes[i].toString(16);
			s += h.length === 1 ? '0' + h : h;
		}
		return s;
	}

	function hexToBytes(hex) {
		if (hex.length % 2 !== 0) throw new Error('Invalid hex string length');
		var out = new Uint8Array(hex.length / 2);
		for (var i = 0; i < out.length; i++) {
			var b = parseInt(hex.substr(i * 2, 2), 16);
			if (isNaN(b)) throw new Error('Invalid hex string');
			out[i] = b;
		}
		return out;
	}

	// Node's Buffer.toString('utf16le') and .from(str,'utf16le') operate on raw
	// UTF-16 code units and preserve lone surrogates. TextDecoder('utf-16le')
	// would replace unpaired surrogates with U+FFFD, so we do it manually to
	// stay byte-exact with Joplin's output.
	function utf16leToStr(bytes) {
		var s = '';
		var n = bytes.length - (bytes.length % 2);
		for (var i = 0; i < n; i += 2) {
			s += String.fromCharCode(bytes[i] | (bytes[i + 1] << 8));
		}
		return s;
	}

	function strToUtf16le(str) {
		var out = new Uint8Array(str.length * 2);
		for (var i = 0; i < str.length; i++) {
			var c = str.charCodeAt(i);
			out[i * 2] = c & 0xff;
			out[i * 2 + 1] = (c >> 8) & 0xff;
		}
		return out;
	}

	function padLeft(str, len, ch) {
		str = String(str);
		while (str.length < len) str = ch + str;
		return str;
	}

	// --- JED header -----------------------------------------------------------

	function isValidHeaderIdentifier(id) {
		return !!id && /^JED\d\d/.test(id);
	}

	// decodeHeader parses the JED header and returns the method, masterKeyId and
	// the offset at which the first encrypted block begins.
	function decodeHeader(cipherText) {
		var identifier = cipherText.substr(0, 5);
		if (!isValidHeaderIdentifier(identifier)) {
			throw new Error('Not an encrypted item (bad JED identifier: ' + JSON.stringify(identifier) + ')');
		}
		var version = parseInt(cipherText.substr(3, 2), 16);
		if (version !== 1) throw new Error('Unsupported JED header version: ' + version);
		var mdSize = parseInt(cipherText.substr(5, 6), 16);
		if (!mdSize || isNaN(mdSize)) throw new Error('Invalid JED metadata size');
		var md = cipherText.substr(11, mdSize);
		var method = parseInt(md.substr(0, 2), 16);
		var masterKeyId = md.substr(2, 32);
		return { method: method, masterKeyId: masterKeyId, bodyOffset: 11 + mdSize, version: version };
	}

	function encodeHeader(method, masterKeyId) {
		if (masterKeyId.length !== 32) throw new Error('Invalid master key ID size: ' + masterKeyId);
		var md = padLeft(method.toString(16), 2, '0') + masterKeyId;
		md = padLeft(md.length.toString(16), 6, '0') + md;
		return 'JED01' + md;
	}

	// --- AES-256-GCM primitives (WebCrypto) -----------------------------------

	function requireSubtle() {
		if (!subtle) {
			throw new Error('WebCrypto (crypto.subtle) is unavailable. E2EE requires a secure context (HTTPS or localhost).');
		}
	}

	async function deriveAesGcmKey(passwordStr, saltBytes, iterations) {
		requireSubtle();
		var enc = new TextEncoder();
		var baseKey = await subtle.importKey('raw', enc.encode(passwordStr), { name: 'PBKDF2' }, false, ['deriveKey']);
		return subtle.deriveKey(
			{ name: 'PBKDF2', salt: saltBytes, iterations: iterations, hash: 'SHA-512' },
			baseKey,
			{ name: 'AES-GCM', length: 256 },
			false,
			['encrypt', 'decrypt']);
	}

	// AES-256-GCM decrypt of a Joplin block. The stored `ct` is ciphertext with
	// the 16-byte auth tag appended (node:crypto convention), which is exactly
	// what WebCrypto expects as input with tagLength 128.
	async function gcmDecryptBlock(passwordStr, block, iterations, outputEncoding) {
		requireSubtle();
		var salt = b64ToBytes(block.salt);
		var iv = b64ToBytes(block.iv);
		var ct = b64ToBytes(block.ct);
		var key = await deriveAesGcmKey(passwordStr, salt, iterations);
		var plain;
		try {
			plain = new Uint8Array(await subtle.decrypt({ name: 'AES-GCM', iv: iv, tagLength: 128 }, key, ct));
		} catch (e) {
			var err = new Error('Decryption failed (wrong master password or corrupted data)');
			err.code = 'decryptFailed';
			throw err;
		}
		if (outputEncoding === 'hex') return bytesToHex(plain);
		if (outputEncoding === 'base64') return bytesToB64(plain);
		return utf16leToStr(plain); // utf16le
	}

	async function gcmEncryptBlockBytes(passwordStr, dataBytes, iterations) {
		requireSubtle();
		var salt = getRandom(32);
		var iv = getRandom(12);
		var key = await deriveAesGcmKey(passwordStr, salt, iterations);
		var ct = new Uint8Array(await subtle.encrypt({ name: 'AES-GCM', iv: iv, tagLength: 128 }, key, dataBytes));
		return { salt: bytesToB64(salt), iv: bytesToB64(iv), ct: bytesToB64(ct) };
	}

	async function gcmEncryptBlock(passwordStr, plaintextStr, iterations) {
		return gcmEncryptBlockBytes(passwordStr, strToUtf16le(plaintextStr), iterations);
	}

	// --- SJCL (legacy methods 1..7), decrypt-only -----------------------------

	function sjclDecrypt(method, keyStr, cipherTextJson) {
		var sjcl = getSjcl && getSjcl();
		if (!sjcl) throw new Error('Legacy SJCL encryption method ' + method + ' is not supported (sjcl.js not loaded)');
		var out = sjcl.decrypt(keyStr, cipherTextJson);
		// SJCL1a (5) and SJCL1b (7) escape()-encode before encrypting.
		if (method === 5 || method === 7) return unescape(out);
		return out;
	}

	// --- block-level decrypt (dispatch on method) -----------------------------

	// Iteration counts and output encodings per method, mirroring
	// EncryptionService.decrypt.
	function gcmParams(method) {
		if (method === 8) return { iter: 220000, enc: 'hex' };
		if (method === 9) return { iter: 3, enc: 'base64' };
		if (method === 10) return { iter: 3, enc: 'utf16le' };
		return null;
	}

	async function decryptBlock(method, keyStr, blockJson) {
		var p = gcmParams(method);
		if (p) return gcmDecryptBlock(keyStr, JSON.parse(blockJson), p.iter, p.enc);
		if (method >= 1 && method <= 7) return sjclDecrypt(method, keyStr, blockJson);
		throw new Error('Unknown encryption method: ' + method);
	}

	// --- master key unwrap ----------------------------------------------------

	// decryptMasterKey turns an info.json masterKeys[] entry into the plaintext
	// master key string (hex) used as the password for item blocks.
	async function decryptMasterKey(masterPassword, mkEntity) {
		if (!mkEntity) throw new Error('Master key not found');
		return decryptBlock(mkEntity.encryption_method, masterPassword, mkEntity.content);
	}

	function findMasterKey(masterKeys, id) {
		for (var i = 0; i < masterKeys.length; i++) {
			if (masterKeys[i].id === id) return masterKeys[i];
		}
		return null;
	}

	// --- item decrypt / encrypt ----------------------------------------------

	// encryptMasterKeyContent encrypts a plaintext master key (as hex, the form
	// decryptMasterKey returns) with a password using method 8 (KeyV1): one
	// AES-256-GCM block over the hex-DECODED key bytes, PBKDF2-SHA512 iter
	// 220000 — the format EncryptionService.encryptMasterKeyContent produces,
	// so any Joplin client can decrypt the result with the same password.
	// Returns the entity fields to store in info.json masterKeys[].
	async function encryptMasterKeyContent(password, plainHex) {
		var block = await gcmEncryptBlockBytes(password, hexToBytes(plainHex), 220000);
		return {
			encryption_method: 8,
			checksum: '',
			content: JSON.stringify(block),
		};
	}

	// decryptItem decrypts a full JED cipherText into the serialized Joplin item
	// (title/body/props text) using the master key referenced in the header.
	async function decryptItem(masterPassword, masterKeys, cipherText) {
		var header = decodeHeader(cipherText);
		var mk = findMasterKey(masterKeys, header.masterKeyId);
		if (!mk) throw new Error('Master key ' + header.masterKeyId + ' not available for this item');
		var mkPlain = await decryptMasterKey(masterPassword, mk);

		var out = '';
		var i = header.bodyOffset;
		while (i < cipherText.length) {
			var lenHex = cipherText.substr(i, 6);
			i += 6;
			if (lenHex.length !== 6) throw new Error('Invalid block length header');
			var len = parseInt(lenHex, 16);
			if (isNaN(len)) throw new Error('Invalid block length: ' + lenHex);
			if (!len) continue;
			var block = cipherText.substr(i, len);
			i += len;
			out += await decryptBlock(header.method, mkPlain, block);
		}
		return out;
	}

	// decryptResourceBlob decrypts an encrypted resource blob (a JED text file
	// stored as the ".resource/<id>" item) into the raw file bytes. Method 9
	// (FileV1) blocks decrypt to raw bytes directly; legacy SJCL methods 1..7
	// encrypted the base64 TEXT of the file, so their plaintext is base64 to
	// decode. Methods 8/10 never appear on resource blobs.
	async function decryptResourceBlob(masterPassword, masterKeys, cipherText) {
		var header = decodeHeader(cipherText);
		if (header.method === 8 || header.method === 10) {
			throw new Error('Not a resource blob (encryption method ' + header.method + ')');
		}
		var mk = findMasterKey(masterKeys, header.masterKeyId);
		if (!mk) throw new Error('Master key ' + header.masterKeyId + ' not available for this item');
		var mkPlain = await decryptMasterKey(masterPassword, mk);

		var parts = [];
		var total = 0;
		var i = header.bodyOffset;
		while (i < cipherText.length) {
			var lenHex = cipherText.substr(i, 6);
			i += 6;
			if (lenHex.length !== 6) throw new Error('Invalid block length header');
			var len = parseInt(lenHex, 16);
			if (isNaN(len)) throw new Error('Invalid block length: ' + lenHex);
			if (!len) continue;
			var block = cipherText.substr(i, len);
			i += len;
			// decryptBlock returns base64 for method 9; legacy methods yield the
			// original base64 text — either way, decode to bytes.
			var chunk = b64ToBytes(await decryptBlock(header.method, mkPlain, block));
			parts.push(chunk);
			total += chunk.length;
		}
		var out = new Uint8Array(total);
		var pos = 0;
		for (var j = 0; j < parts.length; j++) { out.set(parts[j], pos); pos += parts[j].length; }
		return out;
	}

	// StringV1 chunk size (EncryptionService.chunkSize). Chunks are measured in
	// UTF-16 code units (String#substr), matching Joplin's stringReader_.
	var STRINGV1_CHUNK = 65536;

	// encryptItem re-encrypts a plaintext serialized item into a JED blob using
	// method 10 (StringV1) under the given master key. The output is format-
	// identical to Joplin's and decryptable by any Joplin client that has the
	// master key (only the random salt/iv differ, as they must).
	async function encryptItem(masterPassword, masterKeys, plaintext, masterKeyId) {
		var mk = findMasterKey(masterKeys, masterKeyId);
		if (!mk) throw new Error('Master key ' + masterKeyId + ' not available');
		var mkPlain = await decryptMasterKey(masterPassword, mk);

		var out = encodeHeader(10, masterKeyId);
		var offset = 0;
		// Always run at least once so an empty plaintext still produces a block,
		// matching Joplin (its reader yields the empty string once? No — Joplin
		// stops on empty read; but items are never empty in practice). We mirror
		// Joplin: stop when there is nothing left to read.
		if (plaintext.length === 0) {
			// Encrypt a single empty block to keep a well-formed body.
			var emptyBlock = JSON.stringify(await gcmEncryptBlock(mkPlain, '', 3));
			return out + padLeft(emptyBlock.length.toString(16), 6, '0') + emptyBlock;
		}
		while (offset < plaintext.length) {
			var chunk = plaintext.substr(offset, STRINGV1_CHUNK);
			offset += STRINGV1_CHUNK;
			var json = JSON.stringify(await gcmEncryptBlock(mkPlain, chunk, 3));
			out += padLeft(json.length.toString(16), 6, '0') + json;
		}
		return out;
	}

	// roundTripOk verifies decrypt(encrypt(plaintext)) === plaintext in-browser.
	// Used as a save guard so we never write a note that a Joplin client could
	// not read back (which would corrupt it across every synced device).
	async function roundTripOk(masterPassword, masterKeys, plaintext, masterKeyId) {
		var blob = await encryptItem(masterPassword, masterKeys, plaintext, masterKeyId);
		var back = await decryptItem(masterPassword, masterKeys, blob);
		return { ok: back === plaintext, blob: blob };
	}

	return {
		decodeHeader: decodeHeader,
		encodeHeader: encodeHeader,
		decryptItem: decryptItem,
		encryptItem: encryptItem,
		decryptMasterKey: decryptMasterKey,
		encryptMasterKeyContent: encryptMasterKeyContent,
		decryptResourceBlob: decryptResourceBlob,
		decryptBlock: decryptBlock,
		roundTripOk: roundTripOk,
		isValidHeaderIdentifier: isValidHeaderIdentifier,
		// exposed for tests
		_utf16leToStr: utf16leToStr,
		_strToUtf16le: strToUtf16le,
		_bytesToHex: bytesToHex,
	};
}));
