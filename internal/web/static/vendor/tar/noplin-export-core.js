// noplin-export-core.js — DOM-free core of the browser-side decrypted JEX
// export. Given a manifest (from GET /export/manifest), a fetch function that
// returns an item's stored bytes, and the E2EE master password, it decrypts
// everything locally and assembles a JEX tar archive — the same archive the
// server-side exporter would produce if it could read the plaintext, except it
// never can: the password, derived keys and plaintext stay in the browser.
//
// The DOM glue (app-export-e2ee.js) handles password prompting and the
// download; this module is pure logic so the Node conformance harness can drive
// it (testdata/export/conformance.mjs) with a fake fetchItem and no browser.
//
// What goes into the archive, mirroring internal/jex/export.go byte-for-byte:
//   - "<jop_id>.md" for every manifest item with jop_type > 0. If the stored
//     item is E2EE-encrypted, its encryption_cipher_text is decrypted back to
//     the original serialized item text; otherwise the stored bytes are copied
//     verbatim. info.json and other jop_type <= 0 metas are never manifested.
//   - "resources/<jop_id>[.<ext>]" for each ".resource/<id>" blob entry, where
//     <ext> is the resource's file_extension prop, read from the (decrypted)
//     resource .md — the only place it exists for an encrypted resource, which
//     is why this is parsed client-side rather than served in the manifest.
//     An encrypted blob (detected by its JED header, since a raw blob's meta
//     carries no encryption flag) is decrypted to raw file bytes.
//
// An item that fails to decrypt is skipped and recorded in `warnings`; the
// export continues so one bad item never sinks the whole archive.
//
// Loaded by the browser as window.NoplinExport and by Node via module.exports.

(function (root, factory) {
	if (typeof module === 'object' && module.exports) {
		// eslint-disable-next-line global-require
		module.exports = factory(require('../e2ee/noplin-e2ee.js'), require('./noplin-tar.js'));
	} else {
		root.NoplinExport = factory(root.NoplinE2EE, root.NoplinTar);
	}
}(typeof self !== 'undefined' ? self : this, function (E2EE, Tar) {
	'use strict';

	var JOP_RESOURCE = 4;
	var RESOURCE_PREFIX = '.resource/';
	// Mirrors internal/jex.extRe: a safe resource extension is letters/digits.
	var EXT_RE = /^[0-9a-zA-Z]+$/;
	var decoder = (typeof TextDecoder !== 'undefined') ? new TextDecoder('utf-8') : null;

	function decodeText(bytes) {
		if (decoder) return decoder.decode(bytes);
		var s = '';
		for (var i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]);
		return decodeURIComponent(escape(s)); // best-effort UTF-8 fallback
	}

	// fatal marks an error that a password retry cannot fix (so the DOM layer
	// stops re-prompting and surfaces it directly).
	function fatal(msg) {
		var e = new Error(msg);
		e.fatal = true;
		return e;
	}

	// getSerializedProp reads one prop value out of a serialized Joplin item.
	// Props are the block after the item's last blank line, one "key: value"
	// per line (see internal/serial/doc.go). Values here (file_extension) need
	// no unescaping.
	function getSerializedProp(text, key) {
		var lines = text.split('\n');
		var boundary = -1;
		for (var i = lines.length - 1; i >= 0; i--) {
			if (lines[i].trim() === '') { boundary = i; break; }
		}
		var propLines = boundary === -1 ? lines : lines.slice(boundary + 1);
		for (var j = 0; j < propLines.length; j++) {
			var idx = propLines[j].indexOf(':');
			if (idx === -1) continue;
			if (propLines[j].slice(0, idx).trim() === key) return propLines[j].slice(idx + 1).trim();
		}
		return '';
	}

	// looksEncryptedBlob reports whether a raw resource blob is a JED envelope
	// (i.e. an encrypted resource) rather than plaintext file bytes.
	function looksEncryptedBlob(bytes) {
		if (!bytes || bytes.length < 5) return false;
		var id = '';
		for (var i = 0; i < 5; i++) id += String.fromCharCode(bytes[i]);
		return E2EE.isValidHeaderIdentifier(id);
	}

	function resourceIdFromBlobName(name) {
		return name.slice(RESOURCE_PREFIX.length);
	}

	// verifyPassword fails fast (before any fetching) on a wrong master
	// password: it unwraps the active (or first) master key, which throws a
	// decryptFailed error the DOM layer turns into a friendly retry.
	async function verifyPassword(password, masterKeys, activeId) {
		var mk = null;
		for (var i = 0; i < masterKeys.length; i++) {
			if (masterKeys[i].id === activeId) { mk = masterKeys[i]; break; }
		}
		if (!mk && masterKeys.length) mk = masterKeys[0];
		if (!mk) throw fatal('This account has no encryption keys, so its encrypted items cannot be decrypted here.');
		await E2EE.decryptMasterKey(password, mk); // throws {code:'decryptFailed'} on wrong password
	}

	// runPool runs worker(item, index) over items with bounded concurrency,
	// resolving once every item has been processed.
	async function runPool(items, concurrency, worker) {
		var next = 0;
		var n = items.length;
		var width = Math.max(1, Math.min(concurrency || 1, n));
		var lanes = [];
		for (var w = 0; w < width; w++) {
			lanes.push((async function () {
				while (true) {
					var i = next++;
					if (i >= n) return;
					await worker(items[i], i);
				}
			})());
		}
		await Promise.all(lanes);
	}

	// buildArchive fetches, decrypts and packs the whole export. progressCb, if
	// given, is called as (done, total) after each item is processed. Returns
	// { archive: Uint8Array, warnings: string[] }.
	async function buildArchive(manifest, fetchItem, password, progressCb) {
		var items = (manifest && manifest.items) || [];
		var masterKeys = (manifest && manifest.masterKeys) || [];
		var activeId = manifest && manifest.activeMasterKeyId;
		var warnings = [];
		var results = new Array(items.length); // per-index {tarName, data, mtime}
		var extByResourceId = Object.create(null);
		var total = items.length;
		var done = 0;

		function tick() { done++; if (progressCb) progressCb(done, total); }

		var needsCrypto = items.some(function (it) { return it.encrypted && it.jop_type > 0; });
		if (needsCrypto) await verifyPassword(password, masterKeys, activeId);

		// Split manifest entries into the .md items and the resource blobs. The
		// .md items are processed first so a resource's file_extension is known
		// before its blob is named.
		var mdTasks = [];
		var blobTasks = [];
		for (var i = 0; i < items.length; i++) {
			var it = items[i];
			if (it.jop_type > 0 && /\.md$/.test(it.name)) {
				mdTasks.push({ item: it, index: i });
			} else if (it.name.indexOf(RESOURCE_PREFIX) === 0) {
				blobTasks.push({ item: it, index: i });
			} else {
				tick(); // info.json etc. — never happens in a manifest, counted defensively
			}
		}

		await runPool(mdTasks, 3, async function (task) {
			var it = task.item;
			try {
				var bytes = await fetchItem(it.name);
				var writeData;   // string (decrypted) or Uint8Array (verbatim)
				var plaintext;   // serialized text, for file_extension parsing
				if (it.encrypted) {
					var stored = decodeText(bytes);
					var cipherText = getSerializedProp(stored, 'encryption_cipher_text');
					if (!cipherText) throw new Error('no encryption_cipher_text in stored item');
					plaintext = await E2EE.decryptItem(password, masterKeys, cipherText);
					writeData = plaintext;
				} else {
					writeData = bytes; // byte-exact copy of the stored item
					plaintext = decodeText(bytes);
				}
				if (it.jop_type === JOP_RESOURCE) {
					extByResourceId[it.jop_id] = getSerializedProp(plaintext, 'file_extension');
				}
				results[task.index] = { tarName: it.jop_id + '.md', data: writeData, mtime: it.updated_time };
			} catch (e) {
				if (e && e.fatal) throw e;
				warnings.push('Skipped ' + it.jop_id + '.md: ' + (e && e.message ? e.message : e));
			} finally {
				tick();
			}
		});

		await runPool(blobTasks, 3, async function (task) {
			var it = task.item;
			var resId = resourceIdFromBlobName(it.name);
			try {
				var raw = await fetchItem(it.name);
				var data;
				if (looksEncryptedBlob(raw)) {
					data = await E2EE.decryptResourceBlob(password, masterKeys, decodeText(raw));
				} else {
					data = raw; // byte-exact copy of the stored blob
				}
				var ext = extByResourceId[resId] || '';
				var tarName = 'resources/' + resId + (ext && EXT_RE.test(ext) ? '.' + ext : '');
				results[task.index] = { tarName: tarName, data: data, mtime: it.updated_time };
			} catch (e) {
				if (e && e.fatal) throw e;
				warnings.push('Skipped resource blob ' + resId + ': ' + (e && e.message ? e.message : e));
			} finally {
				tick();
			}
		});

		// Assemble in manifest order (each resource .md immediately before its
		// blob), matching the server-side exporter's entry ordering.
		var writer = Tar.createWriter();
		for (var k = 0; k < results.length; k++) {
			var r = results[k];
			if (r) writer.add(r.tarName, r.data, r.mtime);
		}
		return { archive: writer.finish(), warnings: warnings };
	}

	return {
		buildArchive: buildArchive,
		// exposed for tests
		_getSerializedProp: getSerializedProp,
		_looksEncryptedBlob: looksEncryptedBlob,
	};
}));
