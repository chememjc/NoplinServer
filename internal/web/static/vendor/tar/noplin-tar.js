// noplin-tar.js — a minimal, clean-room USTAR (POSIX tar) *writer*.
//
// Just enough of the tar format to assemble a JEX archive in the browser: flat,
// uncompressed, regular-file entries with short ASCII/UTF-8 names, followed by
// the two 512-byte zero blocks that mark end-of-archive. It writes the classic
// "ustar\0"/"00" magic so the output is read back byte-for-byte by GNU tar,
// bsdtar and Go's archive/tar (the same reader the server-side exporter uses).
//
// Deliberately not implemented: reading, long names (>100 bytes; JEX names are
// 32-hex ids so they never overflow), PAX/GNU extensions, symlinks, sparse
// files. A name that would overflow the 100-byte field is rejected rather than
// silently truncated.
//
// USTAR header (512 bytes), field offsets and the exact byte encodings this
// writer emits (chosen to match what archive/tar accepts and GNU tar lists):
//
//     0   100  name        UTF-8, NUL-padded
//     100   8  mode        "0000644" + NUL
//     108   8  uid         "0000000" + NUL
//     116   8  gid         "0000000" + NUL
//     124  12  size        11 octal digits + space
//     136  12  mtime       11 octal digits + space  (seconds since epoch)
//     148   8  checksum    6 octal digits + NUL + space (8 spaces while summing)
//     156   1  typeflag    '0' (regular file)
//     157 100  linkname    zero
//     257   6  magic       "ustar" + NUL
//     263   2  version     "00"
//     265  32  uname       zero
//     297  32  gname       zero
//     329   8  devmajor    zero
//     337   8  devminor    zero
//     345 155  prefix      zero
//     500  12  (padding)   zero
//
// Loaded by the browser as window.NoplinTar and by Node (the export conformance
// harness) via module.exports. Depends only on Uint8Array and TextEncoder.

(function (root, factory) {
	if (typeof module === 'object' && module.exports) {
		module.exports = factory();
	} else {
		root.NoplinTar = factory();
	}
}(typeof self !== 'undefined' ? self : this, function () {
	'use strict';

	var BLOCK = 512;
	var encoder = (typeof TextEncoder !== 'undefined') ? new TextEncoder() : null;

	function utf8Bytes(str) {
		if (encoder) return encoder.encode(str);
		// Minimal UTF-8 encoder fallback (older engines without TextEncoder).
		var out = [];
		for (var i = 0; i < str.length; i++) {
			var c = str.charCodeAt(i);
			if (c < 0x80) { out.push(c); }
			else if (c < 0x800) { out.push(0xc0 | (c >> 6), 0x80 | (c & 0x3f)); }
			else { out.push(0xe0 | (c >> 12), 0x80 | ((c >> 6) & 0x3f), 0x80 | (c & 0x3f)); }
		}
		return new Uint8Array(out);
	}

	// octal formats a non-negative integer as a zero-padded octal string.
	function octal(value, width) {
		if (value < 0) value = 0;
		var s = Math.floor(value).toString(8);
		while (s.length < width) s = '0' + s;
		return s;
	}

	// writeStr copies the char codes of an ASCII string into buf at offset.
	function writeStr(buf, offset, str) {
		for (var i = 0; i < str.length; i++) buf[offset + i] = str.charCodeAt(i) & 0xff;
	}

	// header builds the 512-byte USTAR header for one regular-file entry.
	function header(name, size, mtimeSec) {
		var nameBytes = utf8Bytes(name);
		if (nameBytes.length > 100) {
			throw new Error('NoplinTar: entry name too long (' + nameBytes.length + ' > 100 bytes): ' + name);
		}
		var h = new Uint8Array(BLOCK);
		h.set(nameBytes, 0);
		writeStr(h, 100, '0000644\0');       // mode
		writeStr(h, 108, '0000000\0');       // uid
		writeStr(h, 116, '0000000\0');       // gid
		writeStr(h, 124, octal(size, 11) + ' ');    // size
		writeStr(h, 136, octal(mtimeSec, 11) + ' '); // mtime
		// Checksum field is filled with spaces while the sum is computed.
		for (var s = 148; s < 156; s++) h[s] = 0x20;
		h[156] = 0x30;                        // typeflag '0'
		writeStr(h, 257, 'ustar\0');          // magic
		h[263] = 0x30; h[264] = 0x30;         // version "00"

		var sum = 0;
		for (var j = 0; j < BLOCK; j++) sum += h[j];
		writeStr(h, 148, octal(sum, 6));      // 6 octal digits
		h[154] = 0x00;                        // NUL
		h[155] = 0x20;                        // space
		return h;
	}

	// createWriter returns a streaming builder. add() appends one file entry;
	// finish() appends the end-of-archive marker and returns the whole archive
	// as a single Uint8Array.
	function createWriter() {
		var chunks = [];
		var done = false;

		function push(bytes) {
			chunks.push(bytes);
			var rem = bytes.length % BLOCK;
			if (rem !== 0) chunks.push(new Uint8Array(BLOCK - rem));
		}

		return {
			// add stores one regular file. data may be a string (UTF-8 encoded) or
			// a Uint8Array/ArrayBuffer of raw bytes. mtimeMs is milliseconds since
			// the epoch (as the manifest reports); 0/undefined => epoch.
			add: function (name, data, mtimeMs) {
				if (done) throw new Error('NoplinTar: writer already finished');
				var bytes;
				if (typeof data === 'string') bytes = utf8Bytes(data);
				else if (data instanceof Uint8Array) bytes = data;
				else bytes = new Uint8Array(data);
				var mtimeSec = Math.floor((mtimeMs || 0) / 1000);
				chunks.push(header(name, bytes.length, mtimeSec));
				push(bytes);
			},
			// finish appends two zero blocks and concatenates everything.
			finish: function () {
				if (!done) {
					chunks.push(new Uint8Array(BLOCK * 2));
					done = true;
				}
				var total = 0;
				for (var i = 0; i < chunks.length; i++) total += chunks[i].length;
				var out = new Uint8Array(total);
				var pos = 0;
				for (var k = 0; k < chunks.length; k++) {
					out.set(chunks[k], pos);
					pos += chunks[k].length;
				}
				return out;
			},
		};
	}

	return {
		createWriter: createWriter,
		// exposed for tests
		_header: header,
	};
}));
