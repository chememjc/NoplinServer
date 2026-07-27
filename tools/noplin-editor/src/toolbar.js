import { EditorSelection } from "@codemirror/state";
import { icons } from "./icons.js";

// --- editing commands --------------------------------------------------------

// Wrap (or unwrap) every selection range with the given delimiters. With an
// empty selection, insert the pair and park the cursor between them.
function wrapWith(view, before, after) {
  const changes = view.state.changeByRange((range) => {
    const from = range.from, to = range.to;
    const text = view.state.sliceDoc(from, to);
    const beforeText = view.state.sliceDoc(Math.max(0, from - before.length), from);
    const afterText = view.state.sliceDoc(to, Math.min(view.state.doc.length, to + after.length));
    if (beforeText === before && afterText === after) {
      // already wrapped: unwrap
      return {
        changes: [
          { from: from - before.length, to: from, insert: "" },
          { from: to, to: to + after.length, insert: "" }
        ],
        range: EditorSelection.range(from - before.length, to - before.length)
      };
    }
    return {
      changes: { from, to, insert: before + text + after },
      range: text
        ? EditorSelection.range(from + before.length, to + before.length)
        : EditorSelection.cursor(from + before.length)
    };
  });
  view.dispatch(changes, { scrollIntoView: true, userEvent: "input" });
  view.focus();
  return true;
}

// Rewrite the start of every selected line through `fn(currentPrefix, lineNo)`.
function mapLinePrefix(view, fn) {
  const { state } = view;
  const changes = [];
  const seen = new Set();
  for (const range of state.selection.ranges) {
    const fromLine = state.doc.lineAt(range.from).number;
    const toLine = state.doc.lineAt(range.to).number;
    let ordinal = 1;
    for (let n = fromLine; n <= toLine; n++) {
      if (seen.has(n)) continue;
      seen.add(n);
      const line = state.doc.line(n);
      const m = line.text.match(/^(\s*)((?:[-*+]|\d+[.)])\s(?:\[[ xX]\]\s)?|#{1,6}\s|>\s?)?/);
      const indent = m[1] || "";
      const prefix = m[2] || "";
      const replacement = fn(prefix, ordinal++);
      if (replacement !== null && replacement !== prefix) {
        changes.push({ from: line.from + indent.length, to: line.from + indent.length + prefix.length, insert: replacement });
      }
    }
  }
  if (changes.length) view.dispatch({ changes, scrollIntoView: true, userEvent: "input" });
  view.focus();
  return true;
}

export const commands = {
  bold: (view) => wrapWith(view, "**", "**"),
  italic: (view) => wrapWith(view, "*", "*"),
  code: (view) => wrapWith(view, "`", "`"),
  // Cycle heading level: none -> # -> ## -> ... -> ###### -> none.
  heading: (view) =>
    mapLinePrefix(view, (prefix) => {
      const m = prefix.match(/^(#{1,6})\s$/);
      if (!m) return "# ";
      return m[1].length >= 6 ? "" : "#".repeat(m[1].length + 1) + " ";
    }),
  ul: (view) => mapLinePrefix(view, (p) => (/^[-*+]\s$/.test(p) ? "" : "- ")),
  ol: (view) => mapLinePrefix(view, (p, i) => (/^\d+[.)]\s$/.test(p) ? "" : `${i}. `)),
  checkbox: (view) => mapLinePrefix(view, (p) => (/\[[ xX]\]\s$/.test(p) ? "" : "- [ ] ")),
  quote: (view) => mapLinePrefix(view, (p) => (/^>\s?$/.test(p) ? "" : "> ")),
  link: (view) => {
    const { from, to } = view.state.selection.main;
    const text = view.state.sliceDoc(from, to) || "link text";
    view.dispatch({
      changes: { from, to, insert: `[${text}](url)` },
      selection: EditorSelection.range(from + text.length + 3, from + text.length + 6)
    });
    view.focus();
    return true;
  },
  image: (view) => {
    const { from, to } = view.state.selection.main;
    const alt = view.state.sliceDoc(from, to) || "alt text";
    view.dispatch({
      changes: { from, to, insert: `![${alt}](url)` },
      selection: EditorSelection.range(from + alt.length + 4, from + alt.length + 7)
    });
    view.focus();
    return true;
  },
  codeblock: (view) => {
    const { state } = view;
    const range = state.selection.main;
    const startLine = state.doc.lineAt(range.from);
    const endLine = state.doc.lineAt(range.to);
    const inner = state.sliceDoc(startLine.from, endLine.to);
    const insert = "```\n" + (inner ? inner + "\n" : "") + "```";
    view.dispatch({
      changes: { from: startLine.from, to: endLine.to, insert },
      selection: EditorSelection.cursor(startLine.from + 3)
    });
    view.focus();
    return true;
  },
  table: (view) => {
    const pos = view.state.doc.lineAt(view.state.selection.main.head).to;
    const skeleton = "\n\n| Column 1 | Column 2 |\n| -------- | -------- |\n| Cell     | Cell     |\n";
    view.dispatch({
      changes: { from: pos, insert: skeleton },
      selection: EditorSelection.range(pos + 4, pos + 12)
    });
    view.focus();
    return true;
  },
  hr: (view) => {
    const pos = view.state.doc.lineAt(view.state.selection.main.head).to;
    view.dispatch({ changes: { from: pos, insert: "\n\n---\n" } });
    view.focus();
    return true;
  }
};

export const toolbarKeymap = [
  { key: "Mod-b", run: commands.bold },
  { key: "Mod-i", run: commands.italic },
  { key: "Mod-k", run: commands.link },
  { key: "Mod-`", run: commands.code }
];

// --- toolbar DOM --------------------------------------------------------------

const SVG_NS = "http://www.w3.org/2000/svg";

function iconSVG(name) {
  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("width", "18");
  svg.setAttribute("height", "18");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "2");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  for (const d of icons[name]) {
    const path = document.createElementNS(SVG_NS, "path");
    path.setAttribute("d", d);
    svg.appendChild(path);
  }
  return svg;
}

const buttons = [
  ["bold", "Bold (Ctrl+B)"],
  ["italic", "Italic (Ctrl+I)"],
  ["heading", "Cycle heading level"],
  null,
  ["code", "Inline code (Ctrl+`)"],
  ["codeblock", "Code block"],
  ["quote", "Quote"],
  null,
  ["ul", "Bulleted list"],
  ["ol", "Numbered list"],
  ["checkbox", "Task list"],
  null,
  ["link", "Link (Ctrl+K)"],
  ["image", "Image"],
  ["table", "Table"],
  ["hr", "Horizontal rule"]
];

export function buildToolbar(getView) {
  const bar = document.createElement("div");
  bar.className = "np-toolbar";
  bar.setAttribute("role", "toolbar");
  bar.setAttribute("aria-label", "Formatting");
  for (const entry of buttons) {
    if (entry === null) {
      const sep = document.createElement("span");
      sep.className = "np-toolbar-sep";
      bar.appendChild(sep);
      continue;
    }
    const [name, label] = entry;
    const btn = document.createElement("button");
    btn.type = "button"; // never submit the surrounding form
    btn.className = "np-toolbar-btn";
    btn.title = label;
    btn.setAttribute("aria-label", label);
    btn.appendChild(iconSVG(name));
    // mousedown+preventDefault keeps focus in the editor while clicking
    btn.addEventListener("mousedown", (e) => e.preventDefault());
    btn.addEventListener("click", () => commands[name](getView()));
    bar.appendChild(btn);
  }
  return bar;
}
