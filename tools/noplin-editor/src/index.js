import { EditorState } from "@codemirror/state";
import { EditorView, keymap, drawSelection, dropCursor, rectangularSelection, highlightActiveLine } from "@codemirror/view";
import { defaultKeymap, history, historyKeymap, indentWithTab } from "@codemirror/commands";
import { markdown, markdownLanguage, insertNewlineContinueMarkup, deleteMarkupBackward } from "@codemirror/lang-markdown";
import { syntaxHighlighting, indentUnit, forceParsing } from "@codemirror/language";
import { livePreview } from "./livePreview.js";
import { buildToolbar, toolbarKeymap } from "./toolbar.js";
import { editorTheme, markdownHighlightStyle } from "./theme.js";

// Progressive enhancement: attach() upgrades a plain <textarea> that must keep
// working (and submitting) on its own if this bundle never loads. The textarea
// stays in the form as the value carrier; the editor mirrors into it.
export function attach(textarea, opts = {}) {
  if (!textarea || textarea.dataset.npEditor) return null;
  textarea.dataset.npEditor = "1";

  const wrap = document.createElement("div");
  wrap.className = "np-editor";
  // Never build the editor inside a <label>: the injected toolbar's first
  // button would become the label's labelable descendant, so any click in the
  // editor would synthesize a toolbar click. If the textarea is nested in a
  // label, mount the editor just before that label instead.
  const enclosingLabel = textarea.closest("label");
  (enclosingLabel || textarea).insertAdjacentElement("beforebegin", wrap);

  let view; // assigned below; toolbar closures resolve it lazily
  const toolbar = buildToolbar(() => view);
  wrap.appendChild(toolbar);

  const host = document.createElement("div");
  host.className = "np-editor-host";
  wrap.appendChild(host);

  // --- dirty tracking + leave-page guard -------------------------------------
  // lastSaved is the content the server (or the E2EE save path) last accepted;
  // navigating away while the doc differs from it loses work, so warn.
  let lastSaved = textarea.value;
  const isDirty = () => view && view.state.doc.toString() !== lastSaved;
  const onBeforeUnload = (e) => {
    if (isDirty()) {
      e.preventDefault();
      e.returnValue = ""; // required by Chrome for the prompt to appear
    }
  };
  window.addEventListener("beforeunload", onBeforeUnload);

  const syncTextarea = () => {
    textarea.value = view.state.doc.toString();
  };

  view = new EditorView({
    state: EditorState.create({
      doc: textarea.value,
      extensions: [
        history(),
        drawSelection(),
        dropCursor(),
        rectangularSelection(),
        highlightActiveLine(),
        EditorView.lineWrapping,
        indentUnit.of("  "),
        markdown({ base: markdownLanguage }),
        syntaxHighlighting(markdownHighlightStyle),
        livePreview({ render: opts.render || window.NoplinRender || null }),
        editorTheme,
        keymap.of([
          ...toolbarKeymap,
          { key: "Enter", run: insertNewlineContinueMarkup },
          { key: "Backspace", run: deleteMarkupBackward },
          indentWithTab,
          ...historyKeymap,
          ...defaultKeymap
        ]),
        EditorView.updateListener.of((u) => {
          if (u.docChanged) syncTextarea();
        })
      ]
    }),
    parent: host
  });

  // The live-preview decorations come from a StateField, which sees only the
  // syntax tree parsed so far. For a freshly loaded note that can be partial,
  // leaving the first paint undecorated until an edit nudges it. Force a full
  // parse (notes are small) so the initial render is complete.
  forceParsing(view, view.state.doc.length, 5000);

  textarea.classList.add("np-editor-src"); // hidden via CSS, stays in the form

  // Belt and braces: sync right before submit, and treat a submit as "saved"
  // so the beforeunload guard doesn't fire on the save navigation itself.
  const form = textarea.form;
  const onSubmit = () => {
    syncTextarea();
    lastSaved = textarea.value;
  };
  if (form) form.addEventListener("submit", onSubmit);

  return {
    getValue: () => view.state.doc.toString(),
    setValue: (text, markClean = true) => {
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: text } });
      syncTextarea();
      if (markClean) lastSaved = text;
    },
    // for save paths that don't submit a form (the E2EE fetch-based save)
    markClean: () => {
      lastSaved = view.state.doc.toString();
    },
    isDirty,
    focus: () => view.focus(),
    view,
    destroy: () => {
      window.removeEventListener("beforeunload", onBeforeUnload);
      if (form) form.removeEventListener("submit", onSubmit);
      view.destroy();
      wrap.remove();
      textarea.classList.remove("np-editor-src");
      delete textarea.dataset.npEditor;
    }
  };
}
