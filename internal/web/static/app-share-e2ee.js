// app-share-e2ee.js — browser-side E2EE key sealing for folder shares
// (notebooks page). Three flows, all of which keep the server key-blind:
//
//   invite (owner):  decrypt the folder's master key with the owner's master
//                    password, RSA-seal it to the recipient's public key
//                    (Joplin PPK RsaV1 format) and submit it with the invite.
//   re-seal (owner): same sealing, stored onto an existing recipient row that
//                    is missing its key (pre-sealing invites).
//   accept (recipient): decrypt own ppk private key with the master password,
//                    unseal the received folder key, re-encrypt it with the
//                    own master password (method 8/KeyV1) and install it into
//                    info.json BEFORE accepting, so every synced device — and
//                    this web UI — can read the shared notebook.
//
// Depends on vendor/e2ee/noplin-e2ee.js, vendor/rsa/noplin-rsa.js and (for
// legacy-encrypted private keys) vendor/sjcl/sjcl.js. The master password is
// held in page memory and, only if the user opts in, sessionStorage — the
// same 'noplin.e2ee.mp' convention as app-e2ee.js.

(function () {
	'use strict';

	var E = window.NoplinE2EE;
	var RSA = window.NoplinRSA;
	if (!E || !RSA) return;

	var SS_KEY = 'noplin.e2ee.mp';

	var dialog = document.getElementById('e2ee-pw-dialog');
	var pwForm = document.getElementById('e2ee-pw-form');
	var pwInput = document.getElementById('e2ee-pw-input');
	var pwRemember = document.getElementById('e2ee-pw-remember');
	var pwError = document.getElementById('e2ee-pw-error');
	var pwTitle = document.getElementById('e2ee-pw-title');

	// promptPassword opens the password dialog and resolves with the entered
	// password (or null on cancel). An errorMsg from a failed prior attempt is
	// shown above the field.
	function promptPassword(title, errorMsg) {
		return new Promise(function (resolve) {
			pwTitle.textContent = title;
			if (errorMsg) {
				pwError.textContent = errorMsg;
				pwError.hidden = false;
			} else {
				pwError.hidden = true;
			}
			pwInput.value = '';
			var onClose = function () {
				dialog.removeEventListener('close', onClose);
				if (dialog.returnValue !== 'ok' || !pwInput.value) {
					resolve(null);
					return;
				}
				if (pwRemember.checked) {
					try { sessionStorage.setItem(SS_KEY, pwInput.value); } catch (e) { /* ignore */ }
				}
				resolve(pwInput.value);
			};
			dialog.addEventListener('close', onClose);
			dialog.showModal();
			pwInput.focus();
		});
	}

	function savedPassword() {
		try { return sessionStorage.getItem(SS_KEY); } catch (e) { return null; }
	}

	function forgetPassword() {
		try { sessionStorage.removeItem(SS_KEY); } catch (e) { /* ignore */ }
	}

	async function fetchJSON(url) {
		var resp = await fetch(url, { headers: { 'Accept': 'application/json' } });
		if (!resp.ok) throw new Error(await resp.text() || ('request failed: ' + resp.status));
		return resp.json();
	}

	// withPassword runs fn(password), re-prompting (up to 3 attempts) when fn
	// throws a wrong-password style error. Returns fn's result or null if the
	// user gave up.
	async function withPassword(title, fn) {
		var password = savedPassword();
		var error = null;
		for (var attempt = 0; attempt < 3; attempt++) {
			if (!password) {
				password = await promptPassword(title, error);
				if (!password) return null; // cancelled
			}
			try {
				return await fn(password);
			} catch (e) {
				if (e && e.fatal) { alert(e.message); return null; }
				forgetPassword();
				password = null;
				error = 'That password did not work: ' + (e && e.message ? e.message : e);
			}
		}
		alert('Could not decrypt with that master password.');
		return null;
	}

	function fatal(msg) {
		var e = new Error(msg);
		e.fatal = true;
		return e;
	}

	// sealForRecipient produces the sealed master_key JSON string for an
	// encrypted share: the owner-side half of Joplin's
	// mkReencryptFromPasswordToPublicKey.
	async function sealForRecipient(password, masterKeyID, recipientEmail) {
		var recipient = await fetchJSON('/e2ee/recipient_key?email=' + encodeURIComponent(recipientEmail));
		if (!recipient.publicKey) {
			throw fatal(recipientEmail + ' has no encryption keys yet. Ask them to enable end-to-end encryption in a Joplin client once, then try again.');
		}
		if (!/^\s*-----BEGIN/.test(recipient.publicKey)) {
			throw fatal(recipientEmail + "'s encryption key uses a newer algorithm this web UI does not support yet. Invite them from a Joplin desktop client instead.");
		}
		var keys = await fetchJSON('/e2ee/keys');
		var mk = (keys.masterKeys || []).find(function (k) { return k.id === masterKeyID; });
		if (!mk) {
			throw fatal('The notebook’s encryption key (' + masterKeyID + ') is not in your account keys; sync this account with a Joplin client that has it.');
		}
		// Throws on a wrong password — withPassword() turns that into a retry.
		var plainHex = await E.decryptMasterKey(password, mk);
		var pub = RSA.importPublicPem(recipient.publicKey);
		var inner = JSON.stringify({ ppkId: recipient.id, ciphertext: RSA.encryptUtf8ToB64(pub, plainHex) });
		var entity = Object.assign({}, mk, {
			encryption_method: 6, // Custom: sealed to a public key
			checksum: '',
			content: inner,
			updated_time: Date.now(),
		});
		return JSON.stringify(entity);
	}

	// Owner flows: invite + re-seal forms. Fill the hidden master_key field,
	// then submit natively (form.submit() does not re-fire this handler).
	function bindSealForm(form, emailGetter) {
		form.addEventListener('submit', function (ev) {
			if (form.elements.master_key.value) return; // already sealed
			ev.preventDefault();
			var masterKeyID = form.dataset.masterKeyId;
			var recipientEmail = emailGetter();
			if (!recipientEmail) return;
			withPassword('Seal notebook key for ' + recipientEmail, function (password) {
				return sealForRecipient(password, masterKeyID, recipientEmail);
			}).then(function (sealed) {
				if (!sealed) return; // cancelled or fatal (already alerted)
				form.elements.master_key.value = sealed;
				form.submit();
			});
		});
	}

	document.querySelectorAll('form.invite-form[data-master-key-id]').forEach(function (form) {
		bindSealForm(form, function () { return (form.elements.email.value || '').trim(); });
	});
	document.querySelectorAll('form.reseal-form[data-master-key-id]').forEach(function (form) {
		bindSealForm(form, function () { return form.dataset.email; });
	});

	// Recipient flow: unseal + install the folder key before accepting.
	document.querySelectorAll('form.accept-form[data-master-key]').forEach(function (form) {
		form.addEventListener('submit', function (ev) {
			if (form.dataset.installed) return; // key installed; accept for real
			var sealedEntity;
			try {
				sealedEntity = JSON.parse(form.dataset.masterKey);
			} catch (e) {
				return; // not a sealed key — plain accept
			}
			if (!sealedEntity || sealedEntity.encryption_method !== 6) return;
			ev.preventDefault();
			withPassword('Unlock the shared notebook key', async function (password) {
				var keys = await fetchJSON('/e2ee/keys');
				if (!keys.ppk || !keys.ppk.privateKey) {
					throw fatal('This account has no encryption keys yet. Open a Joplin client with end-to-end encryption enabled once, then accept the invitation.');
				}
				var inner = JSON.parse(sealedEntity.content);
				if (inner.ppkId !== keys.ppk.id) {
					throw fatal('This invitation’s key was sealed for a different keypair (' + inner.ppkId + '). Ask the owner to press “Send key” again.');
				}
				// Wrong-password errors from either decryption trigger a retry.
				var privPem = await E.decryptBlock(keys.ppk.privateKey.encryptionMethod, password, keys.ppk.privateKey.ciphertext);
				var plainHex;
				try {
					plainHex = RSA.decryptB64ToUtf8(RSA.importPrivatePem(privPem), inner.ciphertext);
				} catch (e) {
					throw fatal('Could not unseal the notebook key: ' + e.message);
				}
				var reenc = await E.encryptMasterKeyContent(password, plainHex);
				var entity = Object.assign({}, sealedEntity, reenc, { updated_time: Date.now() });
				var body = new URLSearchParams();
				body.set('csrf', form.elements.csrf.value);
				body.set('master_key', JSON.stringify(entity));
				var resp = await fetch('/e2ee/master_keys', { method: 'POST', body: body });
				if (!resp.ok) {
					throw fatal('Could not install the notebook key: ' + (await resp.text()));
				}
				return true;
			}).then(function (ok) {
				if (!ok) return;
				form.dataset.installed = '1';
				form.submit();
			});
		});
	});
}());
