import { Decoration, WidgetType, EditorView } from "@codemirror/view";
import { StateField } from "@codemirror/state";
import { syntaxTree } from "@codemirror/language";

// Live preview: constructs render fully while the selection is elsewhere and
// reveal their markdown source when the selection touches them.
//
// Decorations are supplied by a StateField, not a ViewPlugin: CodeMirror
// forbids a plugin from producing *block* decorations (the full-width code,
// table and display-math widgets), and a field is also where atomic ranges
// belong. The tradeoff is that a field has no viewport, so we recompute over
// the whole document on any doc/selection change rather than just the visible
// lines. Notes are small enough that this is not worth optimizing; if it ever
// mattered, the recompute could be gated on large docs.

// --- reveal rules -------------------------------------------------------------

// Boundary-inclusive: a cursor sitting immediately before/after a construct
// reveals it, which is what makes keyboard-only editing workable.
function touchesRange(state, from, to) {
  for (const r of state.selection.ranges) {
    if (r.from <= to && r.to >= from) return true;
  }
  return false;
}

// Block constructs reveal when the selection touches any of their lines, so a
// cursor anywhere on a heading line shows the whole line's source.
function touchesLines(state, from, to) {
  const a = state.doc.lineAt(from).from;
  const b = state.doc.lineAt(to).to;
  return touchesRange(state, a, b);
}

// --- URL policy ---------------------------------------------------------------

// Mirrors the server-side cleanURL policy (markdown.go): relative, http(s),
// and raster data: images only. Joplin resource references (:/32hexid) map to
// the authenticated same-origin /resources route. Anything else renders as no
// image.
function safeImageURL(url) {
  const u = url.trim();
  const res = /^:\/([0-9a-f]{32})$/.exec(u);
  if (res) return "/resources/" + res[1];
  if (/^data:image\/(png|jpeg|gif|webp);/i.test(u)) return u;
  if (/^(https?:)?\/\//i.test(u) || /^[^:]*$/.test(u)) return u;
  return null;
}

// --- widgets --------------------------------------------------------------------

class CodeBlockWidget extends WidgetType {
  constructor(code, lang) {
    super();
    this.code = code;
    this.lang = lang;
  }
  eq(other) {
    return other.code === this.code && other.lang === this.lang;
  }
  toDOM(view) {
    const pre = document.createElement("pre");
    pre.className = "np-widget np-codeblock";
    const code = document.createElement("code");
    if (this.lang) code.className = "language-" + this.lang;
    code.textContent = this.code;
    pre.appendChild(code);
    if (window.hljs) {
      try {
        window.hljs.highlightElement(code);
      } catch (e) {
        /* plain code block is fine */
      }
    }
    pre.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const pos = view.posAtDOM(pre);
      view.dispatch({ selection: { anchor: pos } });
      view.focus();
    });
    return pre;
  }
  // The widget's own mousedown handler places the caret at the widget's start
  // (inside the replaced range, so the reveal sticks). Returning true here
  // stops CodeMirror from also running its own mouse selection against the
  // DOM the dispatch just mutated, which could land the caret outside the
  // range and instantly re-collapse the reveal.
  ignoreEvent(e) {
    return e.type === "mousedown" || e.type === "click";
  }
}

class MathWidget extends WidgetType {
  constructor(tex, display) {
    super();
    this.tex = tex;
    this.display = display;
  }
  eq(other) {
    return other.tex === this.tex && other.display === this.display;
  }
  toDOM(view) {
    const el = document.createElement(this.display ? "div" : "span");
    el.className = this.display ? "np-widget np-math-display" : "np-widget np-math-inline";
    if (window.temml) {
      try {
        window.temml.render(this.tex, el, { displayMode: this.display });
      } catch (e) {
        el.textContent = this.display ? "$$" + this.tex + "$$" : "$" + this.tex + "$";
        el.classList.add("np-math-error");
      }
    } else {
      el.textContent = this.display ? "$$" + this.tex + "$$" : "$" + this.tex + "$";
    }
    el.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const pos = view.posAtDOM(el);
      view.dispatch({ selection: { anchor: pos } });
      view.focus();
    });
    return el;
  }
  // The widget's own mousedown handler places the caret at the widget's start
  // (inside the replaced range, so the reveal sticks). Returning true here
  // stops CodeMirror from also running its own mouse selection against the
  // DOM the dispatch just mutated, which could land the caret outside the
  // range and instantly re-collapse the reveal.
  ignoreEvent(e) {
    return e.type === "mousedown" || e.type === "click";
  }
}

class TableWidget extends WidgetType {
  constructor(source, render) {
    super();
    this.source = source;
    this.render = render;
  }
  eq(other) {
    return other.source === this.source;
  }
  toDOM(view) {
    const el = document.createElement("div");
    el.className = "np-widget np-table";
    // render.renderMarkdown sanitizes; enhance applies math/highlighting.
    el.innerHTML = this.render.renderMarkdown(this.source);
    if (this.render.enhance) this.render.enhance(el);
    el.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const pos = view.posAtDOM(el);
      view.dispatch({ selection: { anchor: pos } });
      view.focus();
    });
    return el;
  }
  // The widget's own mousedown handler places the caret at the widget's start
  // (inside the replaced range, so the reveal sticks). Returning true here
  // stops CodeMirror from also running its own mouse selection against the
  // DOM the dispatch just mutated, which could land the caret outside the
  // range and instantly re-collapse the reveal.
  ignoreEvent(e) {
    return e.type === "mousedown" || e.type === "click";
  }
}

class ImageWidget extends WidgetType {
  constructor(url, alt) {
    super();
    this.url = url;
    this.alt = alt;
  }
  eq(other) {
    return other.url === this.url && other.alt === this.alt;
  }
  toDOM(view) {
    const wrap = document.createElement("span");
    wrap.className = "np-widget np-image";
    const src = safeImageURL(this.url);
    if (src) {
      const img = document.createElement("img");
      img.src = src;
      img.alt = this.alt;
      wrap.appendChild(img);
    } else {
      wrap.textContent = "[blocked image: " + this.alt + "]";
      wrap.classList.add("np-image-blocked");
    }
    wrap.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const pos = view.posAtDOM(wrap);
      view.dispatch({ selection: { anchor: pos } });
      view.focus();
    });
    return wrap;
  }
  // The widget's own mousedown handler places the caret at the widget's start
  // (inside the replaced range, so the reveal sticks). Returning true here
  // stops CodeMirror from also running its own mouse selection against the
  // DOM the dispatch just mutated, which could land the caret outside the
  // range and instantly re-collapse the reveal.
  ignoreEvent(e) {
    return e.type === "mousedown" || e.type === "click";
  }
}

class CheckboxWidget extends WidgetType {
  constructor(checked) {
    super();
    this.checked = checked;
  }
  eq(other) {
    return other.checked === this.checked;
  }
  toDOM(view) {
    const box = document.createElement("input");
    box.type = "checkbox";
    box.className = "np-task";
    box.checked = this.checked;
    box.addEventListener("mousedown", (e) => e.preventDefault());
    box.addEventListener("click", (e) => {
      e.preventDefault();
      const pos = view.posAtDOM(box);
      // the widget replaces exactly the "[ ]"/"[x]" marker
      view.dispatch({
        changes: { from: pos, to: pos + 3, insert: this.checked ? "[ ]" : "[x]" }
      });
    });
    return box;
  }
  ignoreEvent(e) {
    return e.type === "click" || e.type === "mousedown";
  }
}

class HRWidget extends WidgetType {
  eq() {
    return true;
  }
  toDOM() {
    const hr = document.createElement("hr");
    hr.className = "np-widget np-hr";
    return hr;
  }
}

// --- math scanning --------------------------------------------------------------

// lezer-markdown has no math grammar; scan visible text for math spans,
// skipping anything the syntax tree says is code.
const DISPLAY_RE = /\$\$([^]+?)\$\$|\\begin\{([a-zA-Z*]+)\}[^]*?\\end\{\2\}/g;
const INLINE_RE = /\$([^$\n`]+?)\$/g;

function inCode(tree, pos) {
  for (let node = tree.resolveInner(pos, 1); node; node = node.parent) {
    const n = node.name;
    if (n === "FencedCode" || n === "CodeBlock" || n === "InlineCode" || n === "CodeText" || n === "HTMLBlock" || n === "Comment") return true;
  }
  return false;
}

function scanMath(state, tree, from, to, out) {
  const text = state.sliceDoc(from, to);
  const consumed = [];
  let m;
  DISPLAY_RE.lastIndex = 0;
  while ((m = DISPLAY_RE.exec(text))) {
    const start = from + m.index;
    const end = start + m[0].length;
    if (inCode(tree, start)) continue;
    const tex = m[1] !== undefined ? m[1] : m[0]; // env: pass whole \begin..\end
    consumed.push([start, end]);
    out.push({ from: start, to: end, tex: tex.trim(), display: true });
  }
  INLINE_RE.lastIndex = 0;
  while ((m = INLINE_RE.exec(text))) {
    const start = from + m.index;
    const end = start + m[0].length;
    if (consumed.some(([a, b]) => start < b && end > a)) continue;
    const body = m[1];
    if (/^\s|\s$/.test(body)) continue; // "$ 5 or 10 $" is prose, not math
    if (text[m.index - 1] === "$" || text[m.index + m[0].length] === "$") continue;
    if (inCode(tree, start)) continue;
    out.push({ from: start, to: end, tex: body, display: false });
  }
}

// --- decoration computation -------------------------------------------------------

// computeSets walks the whole document once and returns the decoration set to
// render plus the matching atomic-range set (so the cursor skips over a
// rendered widget in one arrow press instead of landing in hidden source).
function computeSets(state, render) {
  const tree = syntaxTree(state);
  const decos = [];
  const atomics = [];

  const hide = (from, to) => {
    if (to > from) {
      const d = Decoration.replace({});
      decos.push(d.range(from, to));
      atomics.push(d.range(from, to));
    }
  };
  const widget = (from, to, w, block = false) => {
    const d = Decoration.replace({ widget: w, block });
    decos.push(d.range(from, to));
    atomics.push(d.range(from, to));
  };

  // math first: independent of the tree walk below
  const mathSpans = [];
  scanMath(state, tree, 0, state.doc.length, mathSpans);
  for (const s of mathSpans) {
    if (touchesRange(state, s.from, s.to)) continue;
    const isBlockDisplay =
      s.display &&
      state.doc.lineAt(s.from).from === s.from &&
      state.doc.lineAt(s.to).to === s.to;
    widget(s.from, s.to, new MathWidget(s.tex, s.display), isBlockDisplay);
  }

  tree.iterate({
    enter: (node) => {
      const name = node.name;

      // headings: size/weight always on (highlight style); hide the
      // leading #-marks when the selection is off the line
      if (/^ATXHeading[1-6]$/.test(name)) {
        const level = +name.slice(-1);
        const line = state.doc.lineAt(node.from);
        decos.push(Decoration.line({ class: "np-line-h np-line-h" + level }).range(line.from));
        if (!touchesLines(state, node.from, node.to)) {
          const mark = node.node.getChild("HeaderMark");
          if (mark) hide(mark.from, Math.min(mark.to + 1, node.to)); // mark + space
        }
        return;
      }

      if (name === "Blockquote") {
        for (let n = state.doc.lineAt(node.from).number; n <= state.doc.lineAt(node.to).number; n++) {
          decos.push(Decoration.line({ class: "np-line-quote" }).range(state.doc.line(n).from));
        }
        if (!touchesLines(state, node.from, node.to)) {
          const cur = node.node.cursor();
          if (cur.firstChild()) {
            do {
              if (cur.name === "QuoteMark") hide(cur.from, Math.min(cur.to + 1, state.doc.lineAt(cur.from).to));
            } while (cur.next() && cur.from < node.to);
          }
        }
        return;
      }

      if (name === "FencedCode") {
        if (!touchesLines(state, node.from, node.to)) {
          const info = node.node.getChild("CodeInfo");
          const body = node.node.getChild("CodeText");
          const lang = info ? state.sliceDoc(info.from, info.to) : "";
          const code = body ? state.sliceDoc(body.from, body.to) : "";
          widget(node.from, node.to, new CodeBlockWidget(code, lang), true);
          return false;
        }
        return;
      }

      if (name === "Table" && render) {
        if (!touchesLines(state, node.from, node.to)) {
          widget(node.from, node.to, new TableWidget(state.sliceDoc(node.from, node.to), render), true);
          return false;
        }
        return;
      }

      if (name === "HorizontalRule") {
        if (!touchesLines(state, node.from, node.to)) {
          widget(node.from, node.to, new HRWidget(), true);
        }
        return;
      }

      if (name === "Image") {
        if (!touchesRange(state, node.from, node.to)) {
          const urlNode = node.node.getChild("URL");
          const url = urlNode ? state.sliceDoc(urlNode.from, urlNode.to) : "";
          const alt = state
            .sliceDoc(node.from, node.to)
            .replace(/^!\[/, "")
            .replace(/\].*$/, "");
          widget(node.from, node.to, new ImageWidget(url, alt));
          return false;
        }
        return;
      }

      if (name === "TaskMarker") {
        if (!touchesRange(state, node.from, node.to)) {
          const checked = /x/i.test(state.sliceDoc(node.from, node.to));
          widget(node.from, node.to, new CheckboxWidget(checked));
        }
        return;
      }

      if (name === "Emphasis" || name === "StrongEmphasis" || name === "InlineCode" || name === "Strikethrough") {
        if (!touchesRange(state, node.from, node.to)) {
          const cur = node.node.cursor();
          if (cur.firstChild()) {
            do {
              if (cur.name === "EmphasisMark" || cur.name === "CodeMark" || cur.name === "StrikethroughMark") {
                hide(cur.from, cur.to);
              }
            } while (cur.nextSibling());
          }
        }
        return;
      }

      if (name === "Link") {
        if (!touchesRange(state, node.from, node.to)) {
          // hide everything except the link text: [text](url "title")
          const cur = node.node.cursor();
          if (cur.firstChild()) {
            let sawText = false;
            do {
              if (cur.name === "LinkMark") {
                if (!sawText) {
                  hide(cur.from, cur.to); // opening [
                  sawText = true;
                } else {
                  hide(cur.from, node.to); // ]( … ) through the end
                  break;
                }
              }
            } while (cur.nextSibling());
          }
        }
        return;
      }
    }
  });

  return {
    decorations: Decoration.set(decos, true),
    atomics: Decoration.set(atomics, true)
  };
}

// livePreview returns the StateField plus the facet providers that feed its
// decorations to the view and register its atomic ranges.
export function livePreview(opts = {}) {
  const render = opts.render || null;

  const field = StateField.define({
    create: (state) => computeSets(state, render),
    update: (value, tr) => {
      // selection changes carry no docChanged flag; recompute on either so the
      // reveal-on-cursor behaviour tracks the caret.
      if (tr.docChanged || tr.selection) return computeSets(tr.state, render);
      return value;
    },
    provide: (f) => [
      EditorView.decorations.from(f, (v) => v.decorations),
      EditorView.atomicRanges.of((view) => view.state.field(f).atomics)
    ]
  });

  return field;
}
