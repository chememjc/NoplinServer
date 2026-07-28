import { EditorView } from "@codemirror/view";
import { HighlightStyle } from "@codemirror/language";
import { tags } from "@lezer/highlight";

// Structural chrome lives in noplin-editor.css (classes); this theme only
// carries what must track the editor's own DOM. style-mod injects a <style>
// tag at runtime, which the authed CSP permits (style-src 'unsafe-inline').
export const editorTheme = EditorView.theme({
  "&": {
    fontSize: "1rem",
    backgroundColor: "var(--panel, #fff)"
  },
  ".cm-content": {
    fontFamily: "inherit",
    lineHeight: "1.55",
    padding: "0.75rem 0.9rem",
    caretColor: "var(--ink, #1d2733)"
  },
  ".cm-scroller": { fontFamily: "inherit", minHeight: "20rem" },
  "&.cm-focused": { outline: "none" },
  ".cm-line": { padding: "0 2px" }
});

// Markdown source styling: the "dynamic rendering" layer that is always on,
// even when the cursor is inside a construct (heading sizes, bold bold, etc).
export const markdownHighlightStyle = HighlightStyle.define([
  { tag: tags.heading1, fontSize: "1.65em", fontWeight: "700" },
  { tag: tags.heading2, fontSize: "1.4em", fontWeight: "700" },
  { tag: tags.heading3, fontSize: "1.22em", fontWeight: "700" },
  { tag: tags.heading4, fontSize: "1.1em", fontWeight: "700" },
  { tag: tags.heading5, fontSize: "1em", fontWeight: "700" },
  { tag: tags.heading6, fontSize: "0.9em", fontWeight: "700", color: "#6b7684" },
  { tag: tags.strong, fontWeight: "700" },
  { tag: tags.emphasis, fontStyle: "italic" },
  { tag: tags.strikethrough, textDecoration: "line-through" },
  { tag: tags.monospace, fontFamily: "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace", fontSize: "0.92em", backgroundColor: "rgba(125,135,150,0.12)", borderRadius: "3px" },
  { tag: tags.link, color: "var(--accent, #2f6fed)", textDecoration: "underline" },
  { tag: tags.url, color: "#6b7684" },
  { tag: tags.quote, color: "#5a6472", fontStyle: "italic" },
  { tag: tags.meta, color: "#8a939e" },
  { tag: tags.processingInstruction, color: "#8a939e" },
  { tag: tags.contentSeparator, color: "#8a939e", fontWeight: "700" }
]);
