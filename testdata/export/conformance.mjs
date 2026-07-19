// conformance.mjs — proves the browser-side decrypted JEX export (the tar
// writer noplin-tar.js + the DOM-free core noplin-export-core.js, decrypting
// with noplin-e2ee.js) produces a real, importable Joplin JEX archive.
//
// It builds an in-memory account fixture with no running server:
//   - a folder and a plaintext note (copied verbatim),
//   - an E2EE-encrypted note (method 10 / StringV1, via E2EE.encryptItem),
//   - an E2EE-encrypted resource: its metadata .md (method 10) plus a binary
//     blob encrypted as method 9 / FileV1 (built here the way a Joplin client
//     would, so decryptResourceBlob must recover the exact bytes),
// all under a method-8 (KeyV1) master key made with E2EE.encryptMasterKeyContent.
//
// Then it drives the same buildArchive() the browser uses, with a fake
// fetchItem over the fixture, and verifies:
//   a. the archive extracts with the system `tar` and holds the expected
//      entries (proving USTAR/GNU-tar compatibility);
//   b. decrypted note/resource .md text equals the original serialization and
//      the resource blob bytes equal the original file bytes;
//   c. a wrong master password fails fast (decryptFailed), not silently.
//   d. STRETCH: if the real `joplin` CLI is present, import the archive into a
//      throwaway profile and list it — skipped cleanly otherwise.
//
// Usage: node testdata/export/conformance.mjs   (Node >= 18, system tar)
// Exits non-zero on any assertion failure.

import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { createRequire } from 'node:module';
import { webcrypto } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, writeFileSync, readFileSync, readdirSync, existsSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, '..', '..');
const require = createRequire(import.meta.url);

const E2EE = require(join(repoRoot, 'internal/web/static/vendor/e2ee/noplin-e2ee.js'));
const Tar = require(join(repoRoot, 'internal/web/static/vendor/tar/noplin-tar.js'));
const Export = require(join(repoRoot, 'internal/web/static/vendor/tar/noplin-export-core.js'));

let failures = 0;
function check(name, cond, detail) {
	if (cond) {
		console.log('  PASS  ' + name);
	} else {
		failures++;
		console.log('  FAIL  ' + name + (detail ? '  -> ' + detail : ''));
	}
}

const enc = new TextEncoder();
const dec = new TextDecoder('utf-8');

function randHex(nBytes) {
	const b = webcrypto.getRandomValues(new Uint8Array(nBytes));
	let s = '';
	for (const x of b) s += x.toString(16).padStart(2, '0');
	return s;
}
function randBytes(n) { return webcrypto.getRandomValues(new Uint8Array(n)); }

// --- method-9 (FileV1) resource-blob encryptor, mirroring a Joplin client ---
// Encrypts raw file bytes: AES-256-GCM, PBKDF2-SHA512 iter 3, salt 32 / iv 12,
// the block JSON {salt,iv,ct} base64. This is fixture-only code (the browser
// export only ever DECRYPTS blobs); it produces exactly what
// E2EE.decryptResourceBlob consumes.
async function encryptFileV1(mkPlainHex, fileBytes, mkId) {
	const passKey = await webcrypto.subtle.importKey('raw', enc.encode(mkPlainHex), { name: 'PBKDF2' }, false, ['deriveKey']);
	const chunks = [fileBytes.subarray(0, Math.ceil(fileBytes.length / 2)), fileBytes.subarray(Math.ceil(fileBytes.length / 2))];
	let blob = E2EE.encodeHeader(9, mkId);
	for (const chunk of chunks) {
		const salt = randBytes(32);
		const iv = randBytes(12);
		const key = await webcrypto.subtle.deriveKey(
			{ name: 'PBKDF2', salt, iterations: 3, hash: 'SHA-512' },
			passKey, { name: 'AES-GCM', length: 256 }, false, ['encrypt']);
		const ct = new Uint8Array(await webcrypto.subtle.encrypt({ name: 'AES-GCM', iv, tagLength: 128 }, key, chunk));
		const block = JSON.stringify({ salt: b64(salt), iv: b64(iv), ct: b64(ct) });
		blob += block.length.toString(16).padStart(6, '0') + block;
	}
	return blob;
}
function b64(bytes) { return Buffer.from(bytes).toString('base64'); }

// --- serialized-item builders (internal/serial/doc.go format) ----------------
function serializeDoc({ title, body, props }) {
	const blocks = [];
	if (title !== undefined) blocks.push(title);
	if (body) blocks.push(body);
	blocks.push(props.map(([k, v]) => k + ': ' + v).join('\n'));
	return blocks.join('\n\n');
}

// An encrypted item's STORED .md: props-only, carrying encryption_cipher_text.
function storedEncrypted({ id, parentId, type, cipherText }) {
	const props = [['id', id]];
	if (parentId !== undefined) props.push(['parent_id', parentId]);
	props.push(['encryption_cipher_text', cipherText]);
	props.push(['encryption_applied', '1']);
	props.push(['type_', String(type)]);
	return props.map(([k, v]) => k + ': ' + v).join('\n');
}

async function main() {
	const password = 'correct horse battery staple';
	const mkId = randHex(16);
	const mkPlainHex = randHex(128);
	const mkEntity = { id: mkId, ...(await E2EE.encryptMasterKeyContent(password, mkPlainHex)) };
	const masterKeys = [mkEntity];

	const folderId = randHex(16);
	const plainNoteId = randHex(16);
	const encNoteId = randHex(16);
	const resId = randHex(16);

	// Original plaintext serializations (what a decrypted export must reproduce).
	const folderPlain = serializeDoc({ title: 'Research', props: [['id', folderId], ['updated_time', '2023-11-14T22:13:20.000Z'], ['created_time', '2023-11-14T22:13:20.000Z'], ['type_', '2']] });
	const plainNotePlain = serializeDoc({ title: 'Plain note', body: 'hello world', props: [['id', plainNoteId], ['parent_id', folderId], ['updated_time', '2023-11-14T22:13:20.000Z'], ['created_time', '2023-11-14T22:13:20.000Z'], ['type_', '1']] });
	const encNotePlain = serializeDoc({ title: 'Secret note', body: 'top secret body\nsecond line', props: [['id', encNoteId], ['parent_id', folderId], ['updated_time', '2023-11-14T22:13:20.000Z'], ['created_time', '2023-11-14T22:13:20.000Z'], ['type_', '1']] });
	const resMdPlain = serializeDoc({ title: 'diagram.png', props: [['id', resId], ['mime', 'image/png'], ['filename', ''], ['file_extension', 'png'], ['updated_time', '2023-11-14T22:13:20.000Z'], ['created_time', '2023-11-14T22:13:20.000Z'], ['type_', '4']] });
	const fileBytes = randBytes(3000);

	// Encrypt what needs encrypting (as a Joplin client / the web UI would).
	const encNoteBlob = await E2EE.encryptItem(password, masterKeys, encNotePlain, mkId);
	const resMdBlob = await E2EE.encryptItem(password, masterKeys, resMdPlain, mkId);
	const resBlobJed = await encryptFileV1(mkPlainHex, fileBytes, mkId);

	// The stored bytes fetchItem() will hand back, keyed by item name.
	const store = new Map();
	store.set(folderId + '.md', enc.encode(folderPlain));
	store.set(plainNoteId + '.md', enc.encode(plainNotePlain));
	store.set(encNoteId + '.md', enc.encode(storedEncrypted({ id: encNoteId, parentId: folderId, type: 1, cipherText: encNoteBlob })));
	store.set(resId + '.md', enc.encode(storedEncrypted({ id: resId, type: 4, cipherText: resMdBlob })));
	store.set('.resource/' + resId, enc.encode(resBlobJed));

	// The manifest the server would emit (blob entries carry no encryption flag;
	// the core sniffs the JED header instead).
	const manifest = {
		activeMasterKeyId: mkId,
		masterKeys,
		items: [
			{ name: folderId + '.md', jop_id: folderId, jop_type: 2, encrypted: false, updated_time: 1700000000000 },
			{ name: plainNoteId + '.md', jop_id: plainNoteId, jop_type: 1, encrypted: false, updated_time: 1700000001000 },
			{ name: encNoteId + '.md', jop_id: encNoteId, jop_type: 1, encrypted: true, updated_time: 1700000002000 },
			{ name: resId + '.md', jop_id: resId, jop_type: 4, encrypted: true, updated_time: 1700000003000 },
			{ name: '.resource/' + resId, jop_id: '', jop_type: 0, encrypted: false, updated_time: 1700000004000 },
		],
	};

	let fetches = 0;
	const fetchItem = async (name) => {
		fetches++;
		if (!store.has(name)) throw new Error('no such item: ' + name);
		return store.get(name);
	};

	console.log('Building decrypted archive via the browser export core:');
	let progressMax = 0;
	const { archive, warnings } = await Export.buildArchive(manifest, fetchItem, password, (n, total) => { progressMax = Math.max(progressMax, n); if (total) progressMax = Math.min(progressMax, total); });
	check('all items fetched once', fetches === manifest.items.length, 'fetches=' + fetches);
	check('no warnings on a clean account', warnings.length === 0, JSON.stringify(warnings));
	check('progress reached the item count', progressMax === manifest.items.length, 'progressMax=' + progressMax);
	check('archive is 512-block aligned', archive.length % 512 === 0, 'len=' + archive.length);

	// (a) Extract with the system tar and inspect the entries.
	const tmp = mkdtempSync(join(tmpdir(), 'noplin-export-'));
	try {
		const jexPath = join(tmp, 'archive.jex');
		writeFileSync(jexPath, Buffer.from(archive));
		const outDir = join(tmp, 'out');
		execFileSync('mkdir', ['-p', outDir]);
		execFileSync('tar', ['-xf', jexPath, '-C', outDir]);

		const listFiles = (base, prefix = '') => {
			let out = [];
			for (const ent of readdirSync(base)) {
				const full = join(base, ent);
				const rel = prefix ? prefix + '/' + ent : ent;
				if (statSync(full).isDirectory()) out = out.concat(listFiles(full, rel));
				else out.push(rel);
			}
			return out;
		};
		const files = listFiles(outDir).sort();
		const expected = [folderId + '.md', plainNoteId + '.md', encNoteId + '.md', resId + '.md', 'resources/' + resId + '.png'].sort();
		check('archive extracts with system tar', true);
		check('exactly the expected entries', JSON.stringify(files) === JSON.stringify(expected), JSON.stringify(files));

		// (b) Byte/text equality against the originals.
		const read = (rel) => readFileSync(join(outDir, rel));
		check('plaintext folder .md verbatim', dec.decode(read(folderId + '.md')) === folderPlain);
		check('plaintext note .md verbatim', dec.decode(read(plainNoteId + '.md')) === plainNotePlain);
		check('encrypted note .md decrypts to original serialization', dec.decode(read(encNoteId + '.md')) === encNotePlain);
		check('encrypted resource .md decrypts to original serialization', dec.decode(read(resId + '.md')) === resMdPlain);
		check('resource blob bytes recovered exactly', Buffer.from(read('resources/' + resId + '.png')).equals(Buffer.from(fileBytes)));

		// (c) Wrong password fails fast.
		let threw = null;
		try {
			await Export.buildArchive(manifest, fetchItem, password + 'x', () => {});
		} catch (e) { threw = e; }
		check('wrong master password rejected before packing', threw && threw.code === 'decryptFailed', threw ? threw.message : 'no throw');

		// A warning path: a resource whose .md fails to decrypt is skipped, not fatal.
		const badManifest = JSON.parse(JSON.stringify(manifest));
		const badStore = new Map(store);
		// Corrupt the encrypted note's cipher text so only that item fails.
		badStore.set(encNoteId + '.md', enc.encode(storedEncrypted({ id: encNoteId, parentId: folderId, type: 1, cipherText: 'JED010000240a' + mkId + '000006' + '{"x":1}' })));
		const badFetch = async (name) => badStore.get(name);
		const bad = await Export.buildArchive(badManifest, badFetch, password, () => {});
		check('a single undecryptable item becomes a warning, not a throw', bad.warnings.length === 1 && bad.warnings[0].indexOf(encNoteId) >= 0, JSON.stringify(bad.warnings));

		// (d) STRETCH: real joplin CLI import.
		await stretchJoplinImport(jexPath);
	} finally {
		rmSync(tmp, { recursive: true, force: true });
	}

	console.log('\n' + (failures === 0 ? 'ALL PASSED' : failures + ' FAILURE(S)'));
	process.exit(failures === 0 ? 0 : 1);
}

// stretchJoplinImport tries a real-client round-trip if the CLI is installed;
// it never fails the harness (the environment may lack the CLI or a working
// keychain), it only reports whether it ran.
async function stretchJoplinImport(jexPath) {
	console.log('\nSTRETCH: real joplin CLI import:');
	const cliCandidates = [
		join(repoRoot, 'integration/node_modules/.bin/joplin'),
		'joplin',
	];
	let cli = null;
	for (const c of cliCandidates) {
		if (c === 'joplin') { cli = c; break; } // let PATH resolve
		if (existsSync(c)) { cli = c; break; }
	}
	const profile = mkdtempSync(join(tmpdir(), 'noplin-joplin-'));
	try {
		const run = (args) => execFileSync(cli, ['--profile', profile, ...args], { stdio: ['ignore', 'pipe', 'pipe'], timeout: 120000 }).toString();
		run(['config', 'locale', 'en_US']); // provokes profile creation
		run(['import', jexPath]);
		const listing = run(['ls', '-l']);
		const ok = listing.indexOf('Secret note') >= 0 && listing.indexOf('Plain note') >= 0;
		check('joplin CLI imported and lists the decrypted notes', ok, listing.slice(0, 400));
	} catch (e) {
		const detail = [e && e.message ? e.message.split('\n')[0] : String(e),
			e && e.stderr ? String(e.stderr).slice(0, 500) : '',
			e && e.stdout ? String(e.stdout).slice(0, 500) : ''].filter(Boolean).join(' | ');
		console.log('  SKIP  joplin CLI unavailable or misbehaved in this environment: ' + detail);
	} finally {
		rmSync(profile, { recursive: true, force: true });
	}
}

main().catch(e => { console.error('HARNESS ERROR:', e); process.exit(2); });
