// Sidebar notebook tree enhancement. Loaded (with `defer`) only on pages
// that render the sidebar. Remembers which notebooks are expanded for the
// session and lazily fetches a notebook's notes the first time it is opened.
// The tree is fully server-rendered and navigable without JavaScript.
(function () {
  "use strict";

  var sidebar = document.querySelector(".sidebar");
  if (!sidebar) return;

  var KEY = "noplin.tree.open";

  // sessionStorage can throw (privacy modes, quota); persistence is
  // best-effort and never blocks the tree from working.
  function loadOpen() {
    try {
      var val = JSON.parse(window.sessionStorage.getItem(KEY));
      return val && typeof val === "object" ? val : {};
    } catch (err) {
      return {};
    }
  }
  function saveOpen(open) {
    try {
      window.sessionStorage.setItem(KEY, JSON.stringify(open));
    } catch (err) { /* best-effort */ }
  }

  var open = loadOpen();
  var dirs = sidebar.querySelectorAll("details[data-folder-id]");

  // Restore remembered expansions. Never close server-opened folders: the
  // server pre-expands the chain to the current selection, and that wins.
  dirs.forEach(function (d) {
    if (open[d.getAttribute("data-folder-id")]) d.open = true;
  });
  // Merge every currently-open folder (including server-opened ones) back
  // into the stored set so it survives navigation.
  dirs.forEach(function (d) {
    if (d.open) open[d.getAttribute("data-folder-id")] = 1;
  });
  saveOpen(open);

  var inflight = {}; // folder id -> true while its notes fetch is running

  function noteItem(note) {
    // Built exclusively with createElement/textContent: note titles are
    // user-controlled and must never reach innerHTML.
    var li = document.createElement("li");
    var a = document.createElement("a");
    a.className = "notelink";
    a.href = "/notes/" + encodeURIComponent(note.id);
    a.textContent = note.title || "(untitled)";
    li.appendChild(a);
    if (note.published) {
      var badge = document.createElement("span");
      badge.className = "badge-pub-mini";
      badge.title = "Published";
      badge.textContent = "🌐";
      li.appendChild(document.createTextNode(" "));
      li.appendChild(badge);
    }
    return li;
  }

  function mutedItem(text) {
    var li = document.createElement("li");
    li.className = "muted";
    li.textContent = text;
    return li;
  }

  function loadNotes(details, id) {
    // Own list only (":scope >"): a nested folder's list must not match.
    var list = details.querySelector(":scope > ul[data-notes-for][data-unloaded]");
    if (!list || inflight[id]) return;
    inflight[id] = true;
    list.textContent = ""; // clear a previous error row before retrying
    fetch("/notebooks/" + encodeURIComponent(id) + "/notes", { credentials: "same-origin" })
      .then(function (resp) {
        // An expired session answers with the login HTML page; require JSON
        // so that is treated as a failure, never parsed.
        var ct = resp.headers.get("Content-Type") || "";
        if (!resp.ok || ct.indexOf("application/json") === -1) {
          throw new Error("notes fetch failed: " + resp.status);
        }
        return resp.json();
      })
      .then(function (data) {
        var notes = data && Array.isArray(data.notes) ? data.notes : [];
        notes.forEach(function (n) { list.appendChild(noteItem(n)); });
        if (notes.length === 0 && !details.querySelector(":scope > ul.tree:not(.treenotes)")) {
          list.appendChild(mutedItem("(empty)"));
        }
        list.removeAttribute("data-unloaded"); // loaded: no refetch on toggle
        delete inflight[id];
      })
      .catch(function () {
        list.textContent = "";
        list.appendChild(mutedItem("Couldn't load notes"));
        delete inflight[id]; // keep data-unloaded so re-toggling retries
      });
  }

  // 'toggle' does not bubble, so listen in the capture phase on the sidebar.
  sidebar.addEventListener("toggle", function (e) {
    var d = e.target;
    if (!d || d.tagName !== "DETAILS" || !d.hasAttribute("data-folder-id")) return;
    var id = d.getAttribute("data-folder-id");
    if (d.open) {
      open[id] = 1;
      loadNotes(d, id);
    } else {
      delete open[id];
    }
    saveOpen(open);
  }, true);

  // Folders that are already open on load — the server-expanded chain to the
  // current location and the ones restored above — never fire a user toggle,
  // so fetch their notes now. (The selected folder's list is server-rendered
  // and skipped via the data-unloaded check; the inflight guard absorbs the
  // async toggle events the restore above queued.)
  dirs.forEach(function (d) {
    if (d.open) loadNotes(d, d.getAttribute("data-folder-id"));
  });

  // "Collapse all": close every notebook except the chain containing the
  // current selection. Closing via d.open fires the toggle handler above,
  // which prunes each folder from the stored set — no extra bookkeeping.
  // Hidden without JS; unhide now that it works.
  var collapseBtn = document.getElementById("tree-collapse-all");
  if (collapseBtn) {
    collapseBtn.hidden = false;
    collapseBtn.addEventListener("click", function () {
      var keep = [];
      sidebar.querySelectorAll(".treelink.active, .notelink.active").forEach(function (el) {
        var d = el.closest("details[data-folder-id]");
        while (d) {
          keep.push(d);
          d = d.parentElement && d.parentElement.closest("details[data-folder-id]");
        }
      });
      dirs.forEach(function (d) {
        if (keep.indexOf(d) === -1) d.open = false;
      });
    });
  }
})();
