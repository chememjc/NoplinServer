// conformance.mjs — runs the browser E2EE crypto (noplin-e2ee.js) under Node
// against REAL Joplin ciphertext and asserts exact plaintext recovery, then a
// full encrypt->decrypt round-trip. This is the acceptance harness: it proves
// the same JavaScript the browser runs decrypts genuine Joplin data.
//
// Usage:  node testdata/e2ee/conformance.mjs
// Exits non-zero on any failure. Requires Node >= 18 (global WebCrypto).

import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);
const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, '..', '..');
const E2EE = require(join(repoRoot, 'internal/web/static/vendor/e2ee/noplin-e2ee.js'));

let failures = 0;
function check(name, cond, detail) {
	if (cond) {
		console.log('  PASS  ' + name);
	} else {
		failures++;
		console.log('  FAIL  ' + name + (detail ? '  -> ' + detail : ''));
	}
}

function bytesToHex(b) { return E2EE._bytesToHex(b); }

async function primitiveVectors() {
	console.log('Primitive vectors (Joplin cryptoTestUtils.ts — real node:crypto output):');
	const data = JSON.parse(readFileSync(join(here, 'joplin_primitive_vectors.json'), 'utf8'));
	for (const c of data.cases) {
		const out = await E2EE.decryptBlock(c.method, c.password, c.ciphertext);
		if (c.plaintext_utf16le_hex !== undefined) {
			const gotHex = bytesToHex(E2EE._strToUtf16le(out));
			check(`method ${c.method} ${c.label}`, gotHex === c.plaintext_utf16le_hex, `got ${gotHex}`);
		} else {
			check(`method ${c.method} ${c.label}`, out === c.plaintext, `got ${out.slice(0, 40)}...`);
		}
		// Wrong password must throw, not return garbage.
		let threw = false;
		try { await E2EE.decryptBlock(c.method, c.password + '-bad', c.ciphertext); } catch (e) { threw = true; }
		check(`method ${c.method} ${c.label} wrong-password rejected`, threw);
	}
}

async function joplinCliVectors() {
	console.log('\nFull JED items (real `joplin` CLI v3.6.2 output):');
	let data;
	try {
		data = JSON.parse(readFileSync(join(here, 'joplin_cli_vectors.json'), 'utf8'));
	} catch (e) {
		console.log('  SKIP  joplin_cli_vectors.json not present');
		return;
	}
	const pw = data.master_password;
	const mks = data.master_keys;

	// Master key unwrap (method 8, KeyV1).
	const mkPlain = await E2EE.decryptMasterKey(pw, mks[0]);
	check('master key unwraps to 512-hex-char string', /^[0-9a-f]{512}$/.test(mkPlain), `len ${mkPlain.length}`);

	for (const item of data.items) {
		const serialized = await E2EE.decryptItem(pw, mks, item.cipher_text);
		if (item.type_ === 2) {
			check('folder item title', serialized.split('\n')[0] === data.expected.folder.title, serialized.slice(0, 40));
		} else if (item.type_ === 1) {
			check('note item title', serialized.split('\n')[0] === data.expected.note.title, serialized.slice(0, 40));
			for (const frag of data.expected.note.body_contains) {
				check(`note body contains ${JSON.stringify(frag)}`, serialized.includes(frag));
			}
		}
	}

	// Wrong master password must fail on the note.
	const note = data.items.find(i => i.type_ === 1);
	let threw = false;
	try { await E2EE.decryptItem(pw + 'x', mks, note.cipher_text); } catch (e) { threw = true; }
	check('note decrypt rejects wrong master password', threw);

	// Round-trip: re-encrypt the decrypted note and decrypt again in-browser.
	const serialized = await E2EE.decryptItem(pw, mks, note.cipher_text);
	const rt = await E2EE.roundTripOk(pw, mks, serialized, data.active_master_key_id);
	check('encrypt->decrypt round-trip reproduces plaintext', rt.ok);
	check('re-encrypted blob has valid JED header', E2EE.isValidHeaderIdentifier(rt.blob.substr(0, 5)));
	const hdr = E2EE.decodeHeader(rt.blob);
	check('re-encrypted blob uses method 10 (StringV1)', hdr.method === 10);
	check('re-encrypted blob targets the same master key', hdr.masterKeyId === data.active_master_key_id);
}

async function main() {
	await primitiveVectors();
	await joplinCliVectors();
	console.log('\n' + (failures === 0 ? 'ALL PASSED' : failures + ' FAILURE(S)'));
	process.exit(failures === 0 ? 0 : 1);
}

main().catch(e => { console.error('HARNESS ERROR:', e); process.exit(2); });
