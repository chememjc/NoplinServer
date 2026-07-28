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
})();
