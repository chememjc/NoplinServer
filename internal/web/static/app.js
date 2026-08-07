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

  // Scroll + focus restoration across PRG round-trips. State-changing POSTs
  // answer with a 303 back to the same page, which loads scrolled to the top;
  // remember where the user was and put them back. Keyed by pathname only —
  // per-click query params (?reveal=..., ?virtual=...) must share one entry.
  // sessionStorage can throw (privacy modes, quota); persistence is
  // best-effort and failure just means today's scroll-to-top behaviour.
  var SCROLL_KEY = "noplin.scroll." + location.pathname;
  var saveScroll = function () {
    try {
      var focusId = "";
      var ae = document.activeElement;
      if (ae && ae.id && /^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(ae.tagName)) {
        focusId = ae.id;
      }
      window.sessionStorage.setItem(
        SCROLL_KEY,
        JSON.stringify({ y: window.scrollY, focusId: focusId, t: Date.now() })
      );
    } catch (err) { /* best-effort */ }
  };
  // Document-level listener in the bubble phase: it runs after the per-form
  // data-confirm handlers above, so a cancelled confirm never saves a
  // position that would then be restored on an unrelated later visit.
  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (e.defaultPrevented || !form || String(form.method).toLowerCase() !== "post") return;
    saveScroll();
  });
  // GET links that re-render the page in place (e.g. "reveal password" on the
  // published-notes table) opt in with data-preserve-scroll.
  document.querySelectorAll("[data-preserve-scroll]").forEach(function (el) {
    el.addEventListener("click", saveScroll);
  });
  // Restore (one-shot, and only if recent so a stale entry never yanks a
  // genuinely fresh visit). A saved position wins over any #fragment: the
  // user is returning to where they were, not following a fresh anchor.
  try {
    var savedRaw = window.sessionStorage.getItem(SCROLL_KEY);
    if (savedRaw) {
      window.sessionStorage.removeItem(SCROLL_KEY);
      var saved = JSON.parse(savedRaw);
      if (saved && typeof saved.y === "number" && Date.now() - saved.t < 5 * 60 * 1000) {
        if (saved.focusId) {
          var focusEl = document.getElementById(saved.focusId);
          if (focusEl && focusEl.focus) focusEl.focus({ preventScroll: true });
        }
        window.scrollTo(0, saved.y);
      }
    }
  } catch (err) { /* best-effort */ }

  // Copy-to-clipboard buttons next to public links and revealed passwords.
  // The text lives in the button's data-copy attribute (already present in
  // the DOM as the adjacent input/code, so no new exposure). Uses the async
  // Clipboard API where available, falling back to a hidden-textarea
  // execCommand for non-secure contexts (a plain-HTTP deployment, where
  // navigator.clipboard is undefined). Purely additive: without JS the
  // adjacent input stays click-to-select as before.
  var copyText = function (text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text);
    }
    return new Promise(function (resolve, reject) {
      try {
        var ta = document.createElement("textarea");
        ta.value = text;
        ta.setAttribute("readonly", "");
        ta.style.position = "fixed";
        ta.style.top = "-1000px";
        document.body.appendChild(ta);
        ta.select();
        var ok = document.execCommand("copy");
        document.body.removeChild(ta);
        ok ? resolve() : reject(new Error("copy failed"));
      } catch (err) {
        reject(err);
      }
    });
  };
  document.addEventListener("click", function (e) {
    var btn = e.target.closest ? e.target.closest(".copybtn") : null;
    if (!btn) return;
    e.preventDefault();
    copyText(btn.getAttribute("data-copy") || "").then(
      function () {
        btn.classList.add("copied");
        var prev = btn.getAttribute("title");
        btn.setAttribute("title", "Copied!");
        window.setTimeout(function () {
          btn.classList.remove("copied");
          btn.setAttribute("title", prev || "Copy to clipboard");
        }, 1200);
      },
      function () { /* clipboard blocked; the input remains selectable */ }
    );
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

  // Import page: show typed-confirm for overwrite; confirm merge/overwrite.
  var importForm = document.getElementById("import-form");
  if (importForm) {
    var confirmWrap = document.getElementById("import-confirm-wrap");
    var confirmInput = document.getElementById("import-confirm");
    var syncImportMode = function () {
      var checked = importForm.querySelector('input[name="mode"]:checked');
      var mode = checked ? checked.value : "additive";
      var need = mode === "overwrite";
      if (confirmWrap) {
        confirmWrap.hidden = !need;
      }
      if (confirmInput) {
        confirmInput.required = need;
      }
    };
    importForm.querySelectorAll('input[name="mode"]').forEach(function (r) {
      r.addEventListener("change", syncImportMode);
    });
    syncImportMode();
    importForm.addEventListener("submit", function (e) {
      var checked = importForm.querySelector('input[name="mode"]:checked');
      var mode = checked ? checked.value : "additive";
      if (mode === "overwrite") {
        if (!window.confirm("Overwrite will DELETE all your current notes and shares, then import the archive. Continue?")) {
          e.preventDefault();
        }
      } else if (mode === "merge-newest" || mode === "backup-wins") {
        if (!window.confirm("This may replace existing notes with versions from the archive. Continue?")) {
          e.preventDefault();
        }
      }
    });
  }
})();
