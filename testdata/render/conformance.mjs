// conformance.mjs — runs the real client render pipeline (render.js) under
// Node against the vendored marked.min.js, asserting on the HTML it produces.
//
// render.js is a browser IIFE (window.NoplinRender = {renderMarkdown, enhance,
// sanitize}) with no module system, so it is loaded into a vm context rather
// than require()'d. The context supplies:
//   - window.marked: the actual vendored marked.min.js module (the same
//     object reference render.js's internal ensureMarked() calls .use() on,
//     so the extensions under test — noplinBlockMath / noplinInlineMath —
//     are the real, unmodified ones registered by render.js itself, not a
//     reimplementation in this test);
//   - a minimal `document`/`NodeFilter` stub that makes sanitize() an
//     identity pass-through (createElement('template') returns a plain
//     {innerHTML, content} object; createTreeWalker's nextNode() always
//     returns null, so the tag/attribute-scrubbing walk finds nothing to
//     remove and sanitize just hands back what was set).
//
// A faithful DOM (real tag parsing + tree walking) is out of scope for a
// hand-rolled shim (that's what jsdom is for, and it isn't vendored here) —
// see the note above main(). The tradeoff: these assertions cover the
// marked+extensions tokenizer/renderer pipeline (math placeholders, escaping,
// fences, code-span interaction) faithfully, via the exported
// NoplinRender.renderMarkdown() entry point, but do NOT exercise the DOM
// tree-walking tag/attribute scrub in sanitize() (identity here). That scrub
// is policy-identical to the server-side sanitizer covered by internal/web's
// Go tests (TestHostileMathIsInert et al.) and is otherwise only verifiable
// in a real browser DOM.
//
// Usage: node testdata/render/conformance.mjs
// Exits non-zero on any assertion failure.

import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { createRequire } from 'node:module';
import vm from 'node:vm';

const require = createRequire(import.meta.url);
const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, '..', '..');

const marked = require(join(repoRoot, 'internal/web/static/vendor/marked/marked.min.js'));
const renderSrc = readFileSync(join(repoRoot, 'internal/web/static/render.js'), 'utf8');

let failures = 0;
function check(name, cond, detail) {
	if (cond) {
		console.log('  PASS  ' + name);
	} else {
		failures++;
		console.log('  FAIL  ' + name + (detail ? '  -> ' + detail : ''));
	}
}

// --- minimal DOM shim: makes sanitize() an identity function ----------------
// See file header: no real tag parsing, so the tag/attribute scrub never
// finds anything to remove. Good enough to exercise everything upstream of
// sanitize (marked + the math extensions + escaping) through the real,
// exported renderMarkdown().
function fakeDocument() {
	return {
		createElement(tag) {
			if (tag !== 'template') throw new Error('fake document only implements <template>, got ' + tag);
			return { innerHTML: '', content: {} };
		},
		createTreeWalker() {
			return { nextNode: () => null };
		},
	};
}

function loadNoplinRender() {
	const sandbox = {
		window: { marked },
		document: fakeDocument(),
		NodeFilter: { SHOW_ELEMENT: 1 },
		console,
	};
	vm.createContext(sandbox);
	vm.runInContext(renderSrc, sandbox, { filename: 'render.js' });
	if (!sandbox.window.NoplinRender) throw new Error('render.js did not set window.NoplinRender');
	return sandbox.window.NoplinRender;
}

function main() {
	const NoplinRender = loadNoplinRender();
	const render = (md) => NoplinRender.renderMarkdown(md);

	console.log('Math placeholders (inline):');
	{
		const html = render('Inline $x^2$ here.');
		check('inline math produces a noplin-math span', html.includes('class="noplin-math"'));
		check('renders as a span with data-display="0" and the escaped body',
			/<span class="noplin-math" data-display="0">x\^2<\/span>/.test(html), html);
	}

	console.log('\nMath placeholders (display, block $$...$$):');
	{
		const html = render('$$\\int_0^1\\,dx$$');
		check('block $$...$$ produces data-display="1"', html.includes('data-display="1"'));
		check('block $$...$$ renders as a div', /<div class="noplin-math" data-display="1">/.test(html), html);
	}

	console.log('\nMath placeholders (display, \\begin{env}):');
	{
		const html = render('\\begin{aligned}a&=b\\end{aligned}');
		check('\\begin{...}\\end{...} produces data-display="1"', html.includes('data-display="1"'));
		check('\\begin{...}\\end{...} renders as a div', /<div class="noplin-math" data-display="1">/.test(html), html);
	}

	console.log('\nCode spans must not be eaten by the inline math rule:');
	{
		const html = render('`code $x$ span`');
		check('the $ stays inside a <code>', /<code>code \$x\$ span<\/code>/.test(html), html);
		check('no noplin-math span is produced', !html.includes('noplin-math'), html);
	}

	console.log('\nNon-math dollar signs must not become placeholders:');
	{
		const html1 = render('$5 or $6');
		check('"$5 or $6" (space-padded capture) produces no math span', !html1.includes('noplin-math'), html1);
		const html2 = render('a $ b');
		check('"a $ b" (single, unpaired $) produces no math span', !html2.includes('noplin-math'), html2);
	}

	console.log('\nHostile TeX body is escaped, never raw markup:');
	{
		const html = render('$<script>alert(1)</script>$');
		check('output contains the escaped tag', html.includes('&lt;script'), html);
		check('output never contains a raw <script> tag', !html.includes('<script>'), html);
	}

	console.log('\nFenced code blocks keep their language class:');
	{
		const html = render('```js\nconsole.log(1);\n```');
		check('js fence gets class="language-js"', /<pre><code class="language-js">/.test(html), html);
	}

	console.log('\n' + (failures === 0 ? 'ALL PASSED' : failures + ' FAILURE(S)'));
	process.exit(failures === 0 ? 0 : 1);
}

main();
