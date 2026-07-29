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
  var editorHandle = null;
  if (textarea && window.NoplinEditor) {
    editorHandle = NoplinEditor.attach(textarea, { render: window.NoplinRender || null });
  }

  // In-place "Save" on the note editor: post the form via fetch and stay in
  // the editor, keeping cursor, scroll and undo history. Without JS the same
  // button submits normally and the server redirects back to the editor
  // (name="stay"). Mirrors the E2EE editor's save path (app-e2ee.js).
  var saveBtn = document.getElementById("save-btn");
  var saveStatus = document.getElementById("save-status");
  var saveForm = saveBtn && saveBtn.closest("form");
  if (saveBtn && saveForm && textarea && saveForm.contains(textarea)) {
    var setStatus = function (text, isError) {
      if (!saveStatus) return;
      saveStatus.textContent = text;
      saveStatus.className = isError ? "error" : "muted";
    };
    saveBtn.addEventListener("click", function (e) {
      e.preventDefault();
      saveBtn.disabled = true;
      setStatus("Saving…", false);
      // The editor mirrors every change into the textarea, so FormData
      // carries the current body with or without the CodeMirror upgrade.
      fetch(saveForm.action, {
        method: "POST",
        credentials: "same-origin",
        headers: { Accept: "application/json" },
        body: new URLSearchParams(new FormData(saveForm)),
      })
        .then(function (resp) {
          var ct = resp.headers.get("Content-Type") || "";
          // An expired session answers with the login page; require JSON so
          // that surfaces as an error instead of parsing HTML.
          if (ct.indexOf("application/json") === -1) {
            throw new Error("request failed (" + resp.status + ")");
          }
          return resp.json().then(function (data) {
            if (!resp.ok || !data.ok) {
              throw new Error(data.message || "save failed (" + resp.status + ")");
            }
          });
        })
        .then(function () {
          if (editorHandle && editorHandle.markClean) editorHandle.markClean();
          var now = new Date();
          setStatus(
            "Saved " +
              String(now.getHours()).padStart(2, "0") + ":" +
              String(now.getMinutes()).padStart(2, "0"),
            false
          );
        })
        .catch(function (err) {
          setStatus("Not saved: " + err.message, true);
        })
        .then(function () {
          saveBtn.disabled = false;
        });
    });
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
