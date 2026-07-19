// conformance.mjs — proves the browser RSA module (noplin-rsa.js) and the
// share-key e2ee additions (encryptMasterKeyContent, decryptResourceBlob)
// interoperate with the real Joplin client crypto:
//
//   - node-rsa (the library Joplin desktop/CLI use for PPK RsaV1), driven with
//     the client's exact options (encryptionScheme 'pkcs1', environment
//     'browser'), as the encryption/decryption oracle in both directions;
//   - the sealed master-key JSON format ppkEncryptionHandler produces
//     ({ppkId, ciphertext: base64});
//   - @joplin/lib's own crypto.js for KeyV1 (method 8) master-key content and
//     FileV1 (method 9) resource blobs.
//
// Usage: node testdata/rsa/conformance.mjs
// Exits non-zero on any failure. Requires Node >= 18 and the integration
// node_modules (npm ci in integration/) for node-rsa and @joplin/lib.

import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { createRequire } from 'node:module';
import { webcrypto, randomBytes as nodeRandomBytes } from 'node:crypto';

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, '..', '..');
const require = createRequire(import.meta.url);
const requireIntegration = createRequire(join(repoRoot, 'integration', 'package.json'));

const RSA = require(join(repoRoot, 'internal/web/static/vendor/rsa/noplin-rsa.js'));
const E2EE = require(join(repoRoot, 'internal/web/static/vendor/e2ee/noplin-e2ee.js'));

let NodeRSA, joplinCrypto;
try {
	NodeRSA = requireIntegration('node-rsa');
} catch (e) {
	console.log('SKIP: node-rsa not available (run npm ci in integration/):', e.message);
	process.exit(0);
}
try {
	joplinCrypto = requireIntegration('@joplin/lib/services/e2ee/crypto.js').default;
} catch (e) {
	joplinCrypto = null; // method-8/9 oracle degrades to self-round-trip
}

// The client's exact node-rsa options (ppk RsaV1 — see RSA.node.ts).
const CLIENT_RSA_OPTIONS = { encryptionScheme: 'pkcs1', environment: 'browser' };

let failures = 0;
function check(name, cond, detail) {
	if (cond) {
		console.log('  PASS  ' + name);
	} else {
		failures++;
		console.log('  FAIL  ' + name + (detail ? '  -> ' + detail : ''));
	}
}

function randomAscii(n) {
	const chars = 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 .,:;-_/';
	let s = '';
	for (let i = 0; i < n; i++) s += chars[Math.floor(Math.random() * chars.length)];
	return s;
}

function newClientKeyPair() {
	const key = new NodeRSA();
	key.setOptions(CLIENT_RSA_OPTIONS);
	key.generateKeyPair(2048, 65537);
	return key;
}

async function crossRoundTrips() {
	console.log('RSA cross round-trips vs node-rsa (client options):');
	const key = newClientKeyPair();
	const pub = RSA.importPublicPem(key.exportKey('pkcs1-public-pem'));
	const priv = RSA.importPrivatePem(key.exportKey('pkcs1-private-pem'));

	check('imported modulus size is 2048-bit', pub.kBytes === 256 && priv.kBytes === 256);

	// Sizes straddle the 245-byte single-block limit and force multi-block.
	for (const size of [1, 100, 244, 245, 246, 512, 5000]) {
		const msg = randomAscii(size);
		const oursB64 = RSA.encryptUtf8ToB64(pub, msg);
		const theirPlain = key.decrypt(Buffer.from(oursB64, 'base64'), 'utf8');
		check(`ours-encrypt -> node-rsa-decrypt (${size} bytes)`, theirPlain === msg);

		const theirsB64 = key.encrypt(msg, 'buffer', 'utf8').toString('base64');
		const ourPlain = RSA.decryptB64ToUtf8(priv, theirsB64);
		check(`node-rsa-encrypt -> ours-decrypt (${size} bytes)`, ourPlain === msg);
	}

	// Multibyte UTF-8 must survive both directions.
	const uni = 'héllo — 你好 🚀 ' + randomAscii(300);
	check('utf-8 multibyte ours->theirs',
		key.decrypt(Buffer.from(RSA.encryptUtf8ToB64(pub, uni), 'base64'), 'utf8') === uni);
	check('utf-8 multibyte theirs->ours',
		RSA.decryptB64ToUtf8(priv, key.encrypt(uni, 'buffer', 'utf8').toString('base64')) === uni);

	// PKCS#8 / SPKI PEM variants (mobile RSA libs may emit these).
	const pub8 = RSA.importPublicPem(key.exportKey('pkcs8-public-pem'));
	const priv8 = RSA.importPrivatePem(key.exportKey('pkcs8-private-pem'));
	check('SPKI public import matches PKCS#1', pub8.n === pub.n && pub8.e === pub.e);
	check('PKCS#8 private import decrypts',
		RSA.decryptB64ToUtf8(priv8, key.encrypt('pkcs8 check', 'buffer', 'utf8').toString('base64')) === 'pkcs8 check');

	// Wrong key must throw, not return garbage.
	const other = newClientKeyPair();
	const otherPriv = RSA.importPrivatePem(other.exportKey('pkcs1-private-pem'));
	let threw = false;
	try { RSA.decryptB64ToUtf8(otherPriv, RSA.encryptUtf8ToB64(pub, 'secret')); } catch (e) { threw = true; }
	check('wrong-key decrypt rejected', threw);
}

async function sealFormat() {
	console.log('\nSealed master-key format (ppkEncryptionHandler wire shape):');
	const recipient = newClientKeyPair();
	const recipientPub = RSA.importPublicPem(recipient.exportKey('pkcs1-public-pem'));
	const recipientPriv = RSA.importPrivatePem(recipient.exportKey('pkcs1-private-pem'));
	const ppkId = nodeRandomBytes(16).toString('hex');

	// A Joplin master key plaintext is a hex string (what decryptMasterKey
	// yields); 256 hex chars is the realistic size, 512 exercises multi-block.
	for (const hexLen of [256, 512]) {
		const plainHex = nodeRandomBytes(hexLen / 2).toString('hex');

		// Owner (us) seals -> recipient's client (node-rsa) unseals, exactly as
		// ppkEncryptionHandler.decrypt does.
		const sealed = JSON.stringify({ ppkId, ciphertext: RSA.encryptUtf8ToB64(recipientPub, plainHex) });
		const parsed = JSON.parse(sealed);
		const clientPlain = recipient.decrypt(Buffer.from(parsed.ciphertext, 'base64'), 'utf8');
		check(`our seal unseals via node-rsa (${hexLen}-hex key)`, clientPlain === plainHex);

		// Owner's client (node-rsa) seals -> recipient (us) unseals.
		const clientSealed = JSON.stringify({
			ppkId,
			ciphertext: recipient.encrypt(plainHex, 'buffer', 'utf8').toString('base64'),
		});
		const p2 = JSON.parse(clientSealed);
		check(`client seal unseals via ours (${hexLen}-hex key)`,
			RSA.decryptB64ToUtf8(recipientPriv, p2.ciphertext) === plainHex);
	}
}

async function masterKeyContentMethod8() {
	console.log('\nMethod-8 (KeyV1) master-key content:');
	const password = 'correct horse battery staple';
	const plainHex = nodeRandomBytes(128).toString('hex');

	const entity = await E2EE.encryptMasterKeyContent(password, plainHex);
	check('entity shape', entity.encryption_method === 8 && entity.checksum === '' && typeof entity.content === 'string');

	// Our own decrypt path (what the browser and any KeyV1-capable client do).
	const back = await E2EE.decryptMasterKey(password, { encryption_method: 8, content: entity.content });
	check('self round-trip returns identical hex', back === plainHex);

	// Wrong password rejected.
	let threw = false;
	try { await E2EE.decryptMasterKey(password + 'x', { encryption_method: 8, content: entity.content }); } catch (e) { threw = true; }
	check('wrong password rejected', threw);

	if (!joplinCrypto) {
		console.log('  SKIP  @joplin/lib crypto.js oracle unavailable');
		return;
	}
	// The real client's KeyV1 decrypt parameters (EncryptionService.decrypt).
	const keyV1Params = {
		cipherAlgorithm: 'aes-256-gcm',
		authTagLength: 16,
		digestAlgorithm: 'SHA-512',
		keyLength: 32,
		associatedData: new Uint8Array(0),
		iterationCount: 220000,
	};
	const clientPlain = await joplinCrypto.decrypt(password, JSON.parse(entity.content), keyV1Params);
	check('@joplin/lib crypto.js decrypts our method-8 content',
		Buffer.from(clientPlain).toString('hex') === plainHex);

	// And the reverse: client-encrypted KeyV1 content decrypts via our JS.
	const salt = Buffer.from(await webcrypto.getRandomValues(new Uint8Array(32)));
	const clientBlock = await joplinCrypto.encryptString(password, salt, plainHex, 'hex', keyV1Params);
	const ourPlain = await E2EE.decryptMasterKey(password, { encryption_method: 8, content: JSON.stringify(clientBlock) });
	check('our JS decrypts @joplin/lib KeyV1 content', ourPlain === plainHex);
}

async function resourceBlobMethod9() {
	console.log('\nMethod-9 (FileV1) resource blobs:');
	if (!joplinCrypto) {
		console.log('  SKIP  @joplin/lib crypto.js oracle unavailable');
		return;
	}
	const password = 'resource-test-password';
	const mkId = nodeRandomBytes(16).toString('hex');
	const mkPlainHex = nodeRandomBytes(128).toString('hex');
	const mkEntity = { id: mkId, ...(await E2EE.encryptMasterKeyContent(password, mkPlainHex)) };

	const fileV1Params = {
		cipherAlgorithm: 'aes-256-gcm',
		authTagLength: 16,
		digestAlgorithm: 'SHA-512',
		keyLength: 32,
		associatedData: new Uint8Array(0),
		iterationCount: 3,
	};

	// Build a JED method-9 blob exactly as the client does: each block is
	// crypto.encryptString(masterKeyPlain, salt, <base64 of chunk>, 'base64').
	const fileBytes = nodeRandomBytes(3000);
	const chunks = [fileBytes.subarray(0, 2000), fileBytes.subarray(2000)]; // force multi-block
	let blob = E2EE.encodeHeader(9, mkId);
	for (const chunk of chunks) {
		const salt = Buffer.from(webcrypto.getRandomValues(new Uint8Array(32)));
		const block = JSON.stringify(await joplinCrypto.encryptString(mkPlainHex, salt, Buffer.from(chunk).toString('base64'), 'base64', fileV1Params));
		blob += block.length.toString(16).padStart(6, '0') + block;
	}

	const out = await E2EE.decryptResourceBlob(password, [mkEntity], blob);
	check('decryptResourceBlob recovers exact file bytes',
		Buffer.from(out).equals(Buffer.from(fileBytes)));

	let threw = false;
	try { await E2EE.decryptResourceBlob(password + 'x', [mkEntity], blob); } catch (e) { threw = true; }
	check('wrong password rejected', threw);
}

async function sjcl4PrivateKeyPath() {
	console.log('\nSJCL4 private-key decryption path (ppk.privateKey unlock):');
	// The recipient's ppk private key is stored SJCL4-encrypted (iter 10000,
	// ks 256, ccm — EncryptionService.encrypt). Round-trip with the vendored
	// sjcl to prove the accept-flow unlock works; real-client SJCL vectors are
	// covered by testdata/e2ee.
	const sjcl = require(join(repoRoot, 'internal/web/static/vendor/sjcl/sjcl.js'));
	const password = 'ppk-password';
	const pem = newClientKeyPair().exportKey('pkcs1-private-pem');
	const ct = sjcl.json.encrypt(password, pem, { v: 1, iter: 10000, ks: 256, ts: 64, mode: 'ccm', cipher: 'aes' });
	const back = await E2EE.decryptBlock(4, password, typeof ct === 'string' ? ct : JSON.stringify(ct));
	check('SJCL4-encrypted PEM decrypts and re-imports', back === pem && !!RSA.importPrivatePem(back));
}

async function main() {
	await crossRoundTrips();
	await sealFormat();
	await masterKeyContentMethod8();
	await resourceBlobMethod9();
	await sjcl4PrivateKeyPath();
	console.log('\n' + (failures === 0 ? 'ALL PASSED' : failures + ' FAILURE(S)'));
	process.exit(failures === 0 ? 0 : 1);
}

main().catch(e => { console.error('HARNESS ERROR:', e); process.exit(2); });
