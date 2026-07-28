// Progressive enhancement for the Noplin web UI. Loaded on every page with
// `defer`; the app is fully functional with JavaScript disabled.
(function () {
  "use strict";

  // Confirm-before-submit for forms carrying a data-confirm message.
  document.querySelectorAll("form[data-confirm]").forEach(function (form) {
    form.addEventListener("submit", function (e) {
      if (!window.confirm(form.getAttribute("data-confirm"))) {
        e.preventDefault();
      }
    });
  });

  // Upgrade the note body textarea to the live-preview editor when the
  // vendored bundle is present (see vendor/noplin-editor/BUILD.md). Falls
  // back to a plain, fully functional textarea otherwise — the form never
  // depends on JS. The editor carries its own unsaved-changes guard.
  var textarea = document.getElementById("editor");
  if (textarea && window.NoplinEditor) {
    NoplinEditor.attach(textarea, { render: window.NoplinRender || null });
  }

  // Upgrade the new-note textarea on the notebooks page. Attach on first open
  // of the <details>, not at parse time: CodeMirror mis-measures itself inside
  // a closed (display:none) details element. attach() already no-ops on a
  // second call via dataset.npEditor, but keep a local guard too.
  var newNoteBody = document.getElementById("new-note-body");
  var newNoteDetails = newNoteBody && newNoteBody.closest("details.newnote");
  if (newNoteDetails) {
    var newNoteAttached = false;
    var attachNewNote = function () {
      if (newNoteAttached || !window.NoplinEditor) {
        return;
      }
      newNoteAttached = true;
      NoplinEditor.attach(newNoteBody, { render: window.NoplinRender || null });
    };
    if (newNoteDetails.open) {
      attachNewNote();
    }
    newNoteDetails.addEventListener("toggle", function () {
      if (newNoteDetails.open) {
        attachNewNote();
      }
    });
  }
})();
