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

  // Upgrade the note body textarea to the EasyMDE Markdown editor when the
  // vendored library is present. Falls back to a plain textarea otherwise.
  var textarea = document.getElementById("editor");
  if (textarea && typeof EasyMDE !== "undefined") {
    new EasyMDE({
      element: textarea,
      autoDownloadFontAwesome: false,
      spellChecker: false,
      status: false,
      // Text labels instead of FontAwesome icons so no external font is
      // needed (CSP forbids external hosts).
      toolbar: [
        { name: "bold", action: EasyMDE.toggleBold, text: "B", title: "Bold" },
        { name: "italic", action: EasyMDE.toggleItalic, text: "I", title: "Italic" },
        { name: "heading", action: EasyMDE.toggleHeadingSmaller, text: "H", title: "Heading" },
        "|",
        { name: "link", action: EasyMDE.drawLink, text: "Link", title: "Insert link" },
        { name: "list", action: EasyMDE.toggleUnorderedList, text: "List", title: "Bullet list" },
        "|",
        { name: "preview", action: EasyMDE.togglePreview, text: "Preview", title: "Toggle preview" }
      ]
    });
  }
})();
