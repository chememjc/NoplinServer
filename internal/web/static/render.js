// NoplinRender: the shared client-side markdown pipeline.
//
// Used wherever notes are rendered in the browser instead of by the server:
// E2EE notes after in-browser decryption (app-e2ee.js) and the live-preview
// editor's table widgets. Ordering is the load-bearing design decision:
//
//   markdown --marked--> HTML with INERT math placeholders --sanitize--> DOM,
//   then enhance() upgrades placeholders via Temml and code blocks via hljs.
//
// Math is tokenized into placeholders BEFORE sanitizing so the sanitizer never
// has to reason about generated MathML, and marked never mangles TeX as
// emphasis. Temml/hljs then run on the live DOM, on text content only.
//
// The server renders the same constructs via internal/mathext + chroma; the
// two pipelines aim for the same delimiter rules ($...$ inline with no
// space-padded body, $$...$$ display, \begin{env}...\end{env} blocks).
(function () {
	'use strict';

	// --- sanitizer -------------------------------------------------------------
	// Blocklist tags + attribute scrub. This is the ONLY sanitizer on E2EE note
	// bodies (decrypted client-side, authored by one user, rendered in a
	// share-collaborator's browser — the server never sees the plaintext), so
	// it is deliberately broader than the constructs marked can currently emit.
	// Spans/tables and the inert math placeholders survive; Temml's MathML is
	// injected by enhance() AFTER this runs, so it is never sanitized away.
	// The authenticated CSP (no script-src override) is the backstop behind it.
	var BLOCK_TAGS = {
		SCRIPT: 1, STYLE: 1, IFRAME: 1, OBJECT: 1, EMBED: 1, LINK: 1, META: 1,
		BASE: 1, FORM: 1, INPUT: 1, BUTTON: 1, TEMPLATE: 1, NOSCRIPT: 1,
		NOEMBED: 1, NOFRAMES: 1, XMP: 1, PLAINTEXT: 1, TEXTAREA: 1, TITLE: 1,
		APPLET: 1, FRAME: 1, FRAMESET: 1, MARQUEE: 1, VIDEO: 1, AUDIO: 1,
		SOURCE: 1, TRACK: 1, SVG: 1, MATH: 1
	};
	// Attributes stripped from any surviving element. on* handlers plus a set
	// of attributes that can load a resource, submit a form, or reintroduce
	// inline CSS (style-src 'unsafe-inline' is allowed for the editor).
	var BAD_ATTRS = {
		style: 1, srcset: 1, poster: 1, background: 1, formaction: 1,
		srcdoc: 1, action: 1, 'attributename': 1, dynsrc: 1, lowsrc: 1
	};
	// A Joplin resource link/image destination: exactly ":/" + 32 lowercase hex.
	var RESOURCE_URL_RE = /^:\/([0-9a-f]{32})$/;
	// safeURL returns false to strip the attribute, true to keep it as-is, or a
	// replacement string (a Joplin `:/<id>` resource URL rewritten to the authed
	// streaming route — same rewrite for href and src).
	function safeURL(u) {
		if (!u) return false;
		var m = RESOURCE_URL_RE.exec(u.trim());
		if (m) return '/resources/' + m[1];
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
					if (name.indexOf('on') === 0 || BAD_ATTRS[name]) { node.removeAttribute(attr.name); continue; }
					if (name === 'href' || name === 'src' || name === 'xlink:href') {
						var safe = safeURL(attr.value);
						if (safe === false) {
							node.removeAttribute(attr.name);
						} else if (typeof safe === 'string') {
							node.setAttribute(attr.name, safe);
						}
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

	// --- math tokenizing --------------------------------------------------------

	function escapeHTML(s) {
		return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
	}

	function mathPlaceholder(tex, display) {
		var tag = display ? 'div' : 'span';
		return '<' + tag + ' class="noplin-math" data-display="' + (display ? '1' : '0') + '">' + escapeHTML(tex) + '</' + tag + '>';
	}

	// Block: a line starting $$ through the next $$, or \begin{env}...\end{env}.
	var blockMathExt = {
		name: 'noplinBlockMath',
		level: 'block',
		start: function (src) {
			var a = src.indexOf('$$');
			var b = src.indexOf('\\begin{');
			if (a < 0) return b < 0 ? undefined : b;
			return b < 0 ? a : Math.min(a, b);
		},
		tokenizer: function (src) {
			var m = /^\$\$([\s\S]+?)\$\$(?:\n+|$)/.exec(src);
			if (m) {
				return { type: 'noplinBlockMath', raw: m[0], text: m[1].trim(), env: false };
			}
			m = /^\\begin\{([a-zA-Z*]+)\}[\s\S]*?\\end\{\1\}(?:\n+|$)/.exec(src);
			if (m) {
				return { type: 'noplinBlockMath', raw: m[0], text: m[0].trim(), env: true };
			}
		},
		renderer: function (token) {
			return mathPlaceholder(token.text, true) + '\n';
		}
	};

	// Inline: $...$ with no space-padded body, no newline, no backtick (so a
	// code span containing '$' never gets eaten), and no $$ (display math in
	// running text is handled here too, before the single-$ rule).
	var inlineMathExt = {
		name: 'noplinInlineMath',
		level: 'inline',
		start: function (src) {
			var i = src.indexOf('$');
			return i < 0 ? undefined : i;
		},
		tokenizer: function (src) {
			var m = /^\$\$([^$]+?)\$\$/.exec(src);
			if (m) {
				return { type: 'noplinInlineMath', raw: m[0], text: m[1].trim(), display: true };
			}
			m = /^\$([^$\n`]+?)\$(?!\$)/.exec(src);
			if (m && !/^\s|\s$/.test(m[1])) {
				return { type: 'noplinInlineMath', raw: m[0], text: m[1], display: false };
			}
		},
		renderer: function (token) {
			return mathPlaceholder(token.text, token.display);
		}
	};

	var configured = false;
	function ensureMarked() {
		if (configured || !window.marked) return;
		window.marked.use({
			gfm: true,
			breaks: false,
			// raw HTML in notes is dropped at the renderer level; the sanitizer
			// behind it is defence in depth
			renderer: { html: function () { return ''; } },
			extensions: [blockMathExt, inlineMathExt]
		});
		configured = true;
	}

	// --- public API ---------------------------------------------------------------

	// renderMarkdown returns sanitized HTML with inert math placeholders. Safe
	// to assign to innerHTML; call enhance() on the container afterwards.
	function renderMarkdown(md) {
		if (!window.marked) return '<pre></pre>';
		ensureMarked();
		return sanitize(window.marked.parse(md || ''));
	}

	// enhance upgrades a live container: math placeholders become MathML via
	// Temml, code blocks get highlight.js classes. Failures leave the readable
	// fallback (escaped TeX / plain code) in place.
	function enhance(el) {
		if (!el) return;
		if (window.temml) {
			var spans = el.querySelectorAll('.noplin-math');
			for (var i = 0; i < spans.length; i++) {
				var node = spans[i];
				var tex = node.textContent;
				var display = node.getAttribute('data-display') === '1';
				try {
					window.temml.render(tex, node, { displayMode: display });
				} catch (e) {
					node.textContent = display ? '$$' + tex + '$$' : '$' + tex + '$';
					node.className = 'noplin-math noplin-math-error';
				}
			}
		}
		if (window.hljs) {
			var blocks = el.querySelectorAll('pre code');
			for (var j = 0; j < blocks.length; j++) {
				if (!blocks[j].classList.contains('hljs')) {
					try { window.hljs.highlightElement(blocks[j]); } catch (e2) { /* plain is fine */ }
				}
			}
		}
	}

	window.NoplinRender = {
		renderMarkdown: renderMarkdown,
		enhance: enhance,
		sanitize: sanitize
	};
})();
