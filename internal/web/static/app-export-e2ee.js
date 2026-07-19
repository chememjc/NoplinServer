// app-export-e2ee.js — browser UI glue for the decrypted JEX export (export
// page). It reads the export scope from the form, pulls the manifest, obtains
// the E2EE master password (only if the scope actually contains encrypted
// items), drives NoplinExport.buildArchive to decrypt-and-pack everything
// locally, then hands the finished .jex to the browser as a download.
//
// Trust model, identical to app-e2ee.js / app-share-e2ee.js: the master
// password lives only in page memory and (opt-in) sessionStorage under
// 'noplin.e2ee.mp'. The server only ever serves ciphertext (GET /export/item)
// and the encrypted master-key blobs (in the manifest); decryption happens
// entirely here.
(function () {
	'use strict';

	var panel = document.getElementById('e2ee-export');
	if (!panel || !window.NoplinExport) return;

	var Export = window.NoplinExport;
	var SS_KEY = 'noplin.e2ee.mp';

	var btn = document.getElementById('e2ee-export-btn');
	var progress = panel.querySelector('.e2ee-export-progress');
	var warnList = panel.querySelector('.e2ee-export-warnings');
	var form = document.querySelector('form[action="/export.jex"]');

	// Password dialog (mirrors app-share-e2ee.js).
	var dialog = document.getElementById('e2ee-pw-dialog');
	var pwInput = document.getElementById('e2ee-pw-input');
	var pwRemember = document.getElementById('e2ee-pw-remember');
	var pwError = document.getElementById('e2ee-pw-error');
	var pwTitle = document.getElementById('e2ee-pw-title');

	function showProgress(msg) { progress.textContent = msg; progress.hidden = false; }
	function hideProgress() { progress.hidden = true; progress.textContent = ''; }

	function showWarnings(warnings) {
		warnList.innerHTML = '';
		if (!warnings || !warnings.length) { warnList.hidden = true; return; }
		var head = document.createElement('li');
		head.textContent = warnings.length + ' item(s) could not be decrypted and were left out:';
		warnList.appendChild(head);
		for (var i = 0; i < warnings.length; i++) {
			var li = document.createElement('li');
			li.textContent = warnings[i];
			warnList.appendChild(li);
		}
		warnList.hidden = false;
	}

	function promptPassword(title, errorMsg) {
		return new Promise(function (resolve) {
			pwTitle.textContent = title;
			if (errorMsg) { pwError.textContent = errorMsg; pwError.hidden = false; }
			else { pwError.hidden = true; }
			pwInput.value = '';
			var onClose = function () {
				dialog.removeEventListener('close', onClose);
				if (dialog.returnValue !== 'ok' || !pwInput.value) { resolve(null); return; }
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

	// withPassword runs fn(password), re-prompting (up to 3 attempts) when fn
	// throws a wrong-password error. A fatal error is alerted and stops the loop.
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
				error = 'That master password did not work. Try again.';
			}
		}
		alert('Could not decrypt with that master password.');
		return null;
	}

	function chosenScope() {
		var checked = form && form.querySelector('input[name="scope"]:checked');
		var scope = checked ? checked.value : 'mine';
		var folder = '';
		if (scope === 'notebook') {
			var sel = form.querySelector('select[name="folder"]');
			folder = sel ? sel.value : '';
		}
		return { scope: scope, folder: folder };
	}

	async function fetchJSON(url) {
		var res = await fetch(url, { headers: { Accept: 'application/json' }, credentials: 'same-origin' });
		if (!res.ok) throw new Error('Could not load the export manifest (' + res.status + ')');
		return res.json();
	}

	async function fetchItem(name) {
		var res = await fetch('/export/item?name=' + encodeURIComponent(name), { credentials: 'same-origin' });
		if (!res.ok) throw new Error('fetch failed (' + res.status + ')');
		return new Uint8Array(await res.arrayBuffer());
	}

	function pad2(n) { return n < 10 ? '0' + n : '' + n; }
	function today() {
		var d = new Date();
		return '' + d.getFullYear() + pad2(d.getMonth() + 1) + pad2(d.getDate());
	}

	function triggerDownload(bytes, filename) {
		var blob = new Blob([bytes], { type: 'application/octet-stream' });
		var url = URL.createObjectURL(blob);
		var a = document.createElement('a');
		a.href = url;
		a.download = filename;
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
		setTimeout(function () { URL.revokeObjectURL(url); }, 0);
	}

	async function run() {
		btn.disabled = true;
		showWarnings(null);
		showProgress('Preparing the manifest…');
		try {
			var pick = chosenScope();
			var url = '/export/manifest?scope=' + encodeURIComponent(pick.scope);
			if (pick.scope === 'notebook') url += '&folder=' + encodeURIComponent(pick.folder);
			var manifest = await fetchJSON(url);

			var count = (manifest.items || []).length;
			if (!count) { showProgress('Nothing to export for this selection.'); return; }

			var progressCb = function (n, total) { showProgress('Decrypting and packing… ' + n + ' / ' + total); };
			var needsPw = (manifest.items || []).some(function (it) { return it.encrypted && it.jop_type > 0; });

			var result;
			if (!needsPw) {
				result = await Export.buildArchive(manifest, fetchItem, null, progressCb);
			} else {
				result = await withPassword('Decrypt your export', function (password) {
					return Export.buildArchive(manifest, fetchItem, password, progressCb);
				});
				if (!result) { hideProgress(); return; } // cancelled or fatal
			}

			triggerDownload(result.archive, 'noplin-' + pick.scope + '-decrypted-' + today() + '.jex');
			showProgress('Done. Your decrypted .jex has been downloaded.');
			showWarnings(result.warnings);
		} catch (e) {
			showProgress('Export failed: ' + (e && e.message ? e.message : e));
		} finally {
			btn.disabled = false;
		}
	}

	if (!(window.crypto && window.crypto.subtle)) {
		showProgress('This browser context cannot use WebCrypto. Open this site over HTTPS (or localhost) to build a decrypted export.');
		if (btn) btn.disabled = true;
		return;
	}
	if (btn) btn.addEventListener('click', run);
})();
