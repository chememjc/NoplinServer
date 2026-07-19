// app-e2ee.js — browser UI for viewing and editing Joplin end-to-end-encrypted
// notes. Loaded only on the note page of an encrypted note (see note.html).
//
// Trust model: the E2EE master password lives ONLY in this page's memory (and,
// if the user opts in, sessionStorage). It is never sent to the server. The
// only server round-trips are: GET /notes/{id}/raw (ciphertext + encrypted
// master keys) and POST /notes/{id}/raw (new ciphertext). Decryption, markdown
// rendering and re-encryption all happen here.
(function () {
	'use strict';

	var root = document.getElementById('e2ee');
	if (!root || !window.NoplinE2EE) return;

	var E = window.NoplinE2EE;
	var jopID = root.getAttribute('data-jopid');
	var csrf = root.getAttribute('data-csrf');
	var SS_KEY = 'noplin.e2ee.mp'; // sessionStorage key for the (opt-in) password

	var el = {
		locked: root.querySelector('.e2ee-locked'),
		unlockForm: root.querySelector('#e2ee-unlock'),
		password: root.querySelector('#e2ee-password'),
		remember: root.querySelector('#e2ee-remember'),
		unlockError: root.querySelector('.e2ee-error'),
		view: root.querySelector('.e2ee-view'),
		rendered: root.querySelector('#e2ee-rendered'),
		editBtn: root.querySelector('#e2ee-edit'),
		lockBtn: root.querySelector('#e2ee-lock'),
		edit: root.querySelector('.e2ee-edit'),
		title: root.querySelector('#e2ee-title'),
		body: root.querySelector('#e2ee-body'),
		saveBtn: root.querySelector('#e2ee-save'),
		cancelBtn: root.querySelector('#e2ee-cancel'),
		status: root.querySelector('.e2ee-status'),
		h1: document.getElementById('notetitle'),
	};

	// Session state (memory only).
	var masterPassword = null;
	var masterKeys = null;
	var activeMasterKeyId = null;
	var currentDoc = null; // parsed decrypted item

	// --- Joplin item serialize/parse (ports internal/serial/doc.go) ----------

	function escapeProp(v) {
		return v.replace(/\\n/g, '\\\\n').replace(/\\r/g, '\\\\r')
			.replace(/\n/g, '\\n').replace(/\r/g, '\\r');
	}
	function unescapeProp(v) {
		var out = '';
		for (var i = 0; i < v.length; i++) {
			if (v[i] !== '\\' || i + 1 >= v.length) { out += v[i]; continue; }
			var n = v[i + 1];
			if (n === 'n') { out += '\n'; i++; }
			else if (n === 'r') { out += '\r'; i++; }
			else if (n === '\\' && i + 2 < v.length && (v[i + 2] === 'n' || v[i + 2] === 'r')) { out += '\\' + v[i + 2]; i += 2; }
			else { out += v[i]; }
		}
		return out;
	}

	function parseDoc(content) {
		var lines = content.split('\n');
		var boundary = -1;
		for (var i = lines.length - 1; i >= 0; i--) {
			if (lines[i].trim() === '') { boundary = i; break; }
		}
		var before = [], propLines;
		if (boundary === -1) { propLines = lines; }
		else { before = lines.slice(0, boundary); propLines = lines.slice(boundary + 1); }

		var props = [];
		for (var j = 0; j < propLines.length; j++) {
			var line = propLines[j];
			var idx = line.indexOf(':');
			var key = (idx === -1 ? line : line.slice(0, idx)).trim();
			var value = idx === -1 ? '' : line.slice(idx + 1).trim();
			if (idx === -1 || key === '') throw new Error('Malformed decrypted item (bad prop line)');
			props.push({ key: key, value: value });
		}
		if (!props.length || props[props.length - 1].key !== 'type_') {
			throw new Error('Malformed decrypted item (missing type_)');
		}
		var doc = { props: props, hasTitle: false, title: '', body: '' };
		if (before.length > 0) { doc.hasTitle = true; doc.title = unescapeProp(before[0]); }
		if (before.length > 2) { doc.body = before.slice(2).join('\n'); }
		return doc;
	}

	function docToBytes(doc) {
		var blocks = [];
		if (doc.hasTitle) blocks.push(escapeProp(doc.title));
		if (doc.body !== '') blocks.push(doc.body);
		var propBlock = doc.props.map(function (p) { return p.key + ': ' + p.value; }).join('\n');
		blocks.push(propBlock);
		return blocks.join('\n\n');
	}

	function setProp(doc, key, value) {
		var escaped = escapeProp(value);
		for (var i = 0; i < doc.props.length; i++) {
			if (doc.props[i].key === key) { doc.props[i].value = escaped; return; }
		}
		doc.props.splice(doc.props.length - 1, 0, { key: key, value: escaped });
	}

	// --- client-side markdown render (sanitized) ------------------------------

	// sanitize removes raw scripting/embedding and dangerous attributes/URLs
	// from marked's output. Raw HTML rendering is also disabled at the marked
	// level; this is defence in depth.
	var BLOCK_TAGS = { SCRIPT: 1, STYLE: 1, IFRAME: 1, OBJECT: 1, EMBED: 1, LINK: 1, META: 1, BASE: 1, FORM: 1, INPUT: 1, BUTTON: 1 };
	function safeURL(u) {
		if (!u) return false;
		var s = u.trim().toLowerCase();
		if (s.indexOf('javascript:') === 0 || s.indexOf('vbscript:') === 0) return false;
		if (s.indexOf('data:') === 0 && s.indexOf('data:image/') !== 0) return false;
		return true;
	}
	function sanitize(html) {
		var tpl = document.createElement('template');
		tpl.innerHTML = html;
		var walker = document.createTreeWalker(tpl.content, NodeFilter.SHOW_ELEMENT, null);
		var toRemove = [];
		var node = walker.nextNode();
		while (node) {
			if (BLOCK_TAGS[node.tagName]) {
				toRemove.push(node);
			} else {
				for (var a = node.attributes.length - 1; a >= 0; a--) {
					var attr = node.attributes[a];
					var name = attr.name.toLowerCase();
					if (name.indexOf('on') === 0) { node.removeAttribute(attr.name); continue; }
					if ((name === 'href' || name === 'src' || name === 'xlink:href') && !safeURL(attr.value)) {
						node.removeAttribute(attr.name);
					}
				}
				if (node.tagName === 'A') { node.setAttribute('rel', 'noopener noreferrer nofollow'); }
			}
			node = walker.nextNode();
		}
		for (var r = 0; r < toRemove.length; r++) {
			if (toRemove[r].parentNode) toRemove[r].parentNode.removeChild(toRemove[r]);
		}
		return tpl.innerHTML;
	}

	var markedReady = false;
	function ensureMarked() {
		if (markedReady || !window.marked) return;
		window.marked.use({ gfm: true, breaks: false, renderer: { html: function () { return ''; } } });
		markedReady = true;
	}
	function renderMarkdown(md) {
		if (!window.marked) return '<pre></pre>';
		ensureMarked();
		return sanitize(window.marked.parse(md));
	}

	// --- UI flow --------------------------------------------------------------

	function showError(node, msg) { node.textContent = msg; node.hidden = false; }
	function clearError(node) { node.textContent = ''; node.hidden = true; }

	function showLocked() {
		el.locked.hidden = false; el.view.hidden = true; el.edit.hidden = true;
	}
	function showView() {
		el.locked.hidden = true; el.view.hidden = false; el.edit.hidden = true;
	}
	function showEdit() {
		el.locked.hidden = true; el.view.hidden = true; el.edit.hidden = false;
	}

	function applyDecrypted(doc) {
		currentDoc = doc;
		if (el.h1 && doc.hasTitle) el.h1.textContent = doc.title || '(untitled)';
		el.rendered.innerHTML = renderMarkdown(doc.body || '');
		showView();
	}

	async function fetchRaw() {
		var res = await fetch('/notes/' + jopID + '/raw', { headers: { Accept: 'application/json' }, credentials: 'same-origin' });
		if (!res.ok) throw new Error('Could not load encrypted note (' + res.status + ')');
		return res.json();
	}

	async function unlock(password) {
		clearError(el.unlockError);
		if (!password) { showError(el.unlockError, 'Enter your master password.'); return; }
		var data;
		try { data = await fetchRaw(); }
		catch (e) { showError(el.unlockError, e.message); return; }
		if (!data.encrypted) { showError(el.unlockError, 'This note is not encrypted.'); return; }
		masterKeys = data.master_keys || [];
		activeMasterKeyId = data.active_master_key_id;
		try {
			var serialized = await E.decryptItem(password, masterKeys, data.cipher_text);
			var doc = parseDoc(serialized);
			masterPassword = password;
			if (el.remember && el.remember.checked) {
				try { sessionStorage.setItem(SS_KEY, password); } catch (e) { /* ignore */ }
			}
			applyDecrypted(doc);
		} catch (e) {
			masterPassword = null;
			showError(el.unlockError, e && e.code === 'decryptFailed'
				? 'Wrong master password (could not decrypt).'
				: (e.message || 'Decryption failed.'));
		}
	}

	function lock() {
		masterPassword = null; currentDoc = null;
		el.password.value = '';
		try { sessionStorage.removeItem(SS_KEY); } catch (e) { /* ignore */ }
		el.rendered.innerHTML = '';
		showLocked();
	}

	function beginEdit() {
		if (!currentDoc) return;
		el.title.value = currentDoc.title || '';
		el.body.value = currentDoc.body || '';
		clearError(el.status);
		showEdit();
	}

	async function save() {
		if (!currentDoc || !masterPassword) return;
		el.saveBtn.disabled = true;
		clearError(el.status);
		el.status.hidden = false;
		el.status.classList.remove('danger');
		el.status.textContent = 'Re-encrypting and verifying…';
		try {
			// Build the new plaintext item: edit title/body, bump updated_time.
			var doc = { hasTitle: true, title: el.title.value, body: (el.body.value || '').replace(/\r\n/g, '\n'), props: currentDoc.props.map(function (p) { return { key: p.key, value: p.value }; }) };
			// toISOString() yields e.g. 2026-07-19T01:30:00.000Z — exactly Joplin's
			// serialized timestamp format (ISO 8601 UTC, millisecond precision).
			setProp(doc, 'updated_time', new Date().toISOString());
			var plaintext = docToBytes(doc);

			// SAVE GUARD: decrypt(encrypt(plaintext)) must reproduce plaintext,
			// or we refuse to save (never corrupt a note that syncs everywhere).
			var rt = await E.roundTripOk(masterPassword, masterKeys, plaintext, activeMasterKeyId);
			if (!rt.ok) throw new Error('Safety check failed: re-encryption did not round-trip. Nothing was saved.');

			var form = new URLSearchParams();
			form.set('csrf', csrf);
			form.set('cipher_text', rt.blob);
			var res = await fetch('/notes/' + jopID + '/raw', {
				method: 'POST', credentials: 'same-origin',
				headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
				body: form.toString(),
			});
			if (!res.ok) { throw new Error('Server rejected the save (' + res.status + '): ' + (await res.text())); }

			// Update in-memory view to the saved content.
			currentDoc = parseDoc(plaintext);
			if (el.h1) el.h1.textContent = currentDoc.title || '(untitled)';
			el.rendered.innerHTML = renderMarkdown(currentDoc.body || '');
			el.status.textContent = 'Saved (encrypted).';
			setTimeout(function () { showView(); }, 400);
		} catch (e) {
			el.status.classList.add('danger');
			el.status.textContent = e.message || 'Save failed.';
		} finally {
			el.saveBtn.disabled = false;
		}
	}

	// --- wiring ---------------------------------------------------------------

	el.unlockForm.addEventListener('submit', function (ev) { ev.preventDefault(); unlock(el.password.value); });
	el.editBtn.addEventListener('click', beginEdit);
	el.lockBtn.addEventListener('click', lock);
	el.cancelBtn.addEventListener('click', function () { showView(); });
	el.saveBtn.addEventListener('click', save);

	// If WebCrypto is missing (insecure context), say so up front.
	if (!(window.crypto && window.crypto.subtle)) {
		showError(el.unlockError, 'This browser context cannot use WebCrypto. Open this site over HTTPS (or localhost) to view encrypted notes.');
		el.password.disabled = true;
	} else {
		// Auto-unlock if a password was remembered for this session.
		var saved = null;
		try { saved = sessionStorage.getItem(SS_KEY); } catch (e) { /* ignore */ }
		if (saved) { if (el.remember) el.remember.checked = true; unlock(saved); }
		else { el.password.focus(); }
	}
})();
