// Admin SMTP page enhancements. Loaded (with `defer`) only on the admin
// settings page. Two jobs:
//   1. "Send test email" posts the settings form's CURRENT values via fetch
//      and renders the server's diagnostic verdict inline, instead of a
//      full-page redirect. Without JavaScript the form still posts normally
//      and the verdict arrives as a flash (using the saved settings).
//   2. Changing the TLS mode fills in that mode's conventional port, but only
//      when the port field is empty or still holds the previous mode's
//      default — a hand-entered port is never clobbered.
(function () {
  "use strict";

  var settingsForm = document.querySelector('form[action="/admin/smtp"]');
  var testForm = document.getElementById("smtp-test-form");
  var result = document.getElementById("smtp-test-result");
  if (!settingsForm || !testForm || !result) return;

  // --- TLS mode -> default port -------------------------------------------
  var DEFAULT_PORTS = { starttls: 587, tls: 465, none: 25 };
  var modeSel = settingsForm.querySelector('select[name="tls_mode"]');
  var portInput = settingsForm.querySelector('input[name="port"]');
  if (modeSel && portInput) {
    var prevMode = modeSel.value;
    modeSel.addEventListener("change", function () {
      var cur = portInput.value.trim();
      if (cur === "" || cur === String(DEFAULT_PORTS[prevMode])) {
        portInput.value = DEFAULT_PORTS[modeSel.value] || "";
      }
      prevMode = modeSel.value;
    });
  }

  // --- Inline test send ----------------------------------------------------
  // All verdict rendering uses createElement/textContent only; the detail
  // text echoes server strings and must never reach innerHTML.
  function show(ok, message, detail) {
    result.textContent = "";
    result.className = ok ? "result-ok" : "result-err";
    var p = document.createElement("p");
    p.textContent = (ok ? "✓ " : "✗ ") + message;
    result.appendChild(p);
    if (detail) {
      var d = document.createElement("details");
      var s = document.createElement("summary");
      s.textContent = "Technical detail";
      d.appendChild(s);
      var pre = document.createElement("pre");
      pre.textContent = detail;
      d.appendChild(pre);
      result.appendChild(d);
    }
    result.hidden = false;
  }

  testForm.addEventListener("submit", function (e) {
    e.preventDefault();
    var button = testForm.querySelector('button[type="submit"]');
    var label = button.textContent;
    button.disabled = true;
    button.textContent = "Sending…";
    result.hidden = true;

    // The settings form's current values ride along so the server tests what
    // the admin sees, saved or not (a blank password means the stored one).
    var body = new URLSearchParams(new FormData(testForm));
    new FormData(settingsForm).forEach(function (value, key) {
      if (key !== "csrf") body.append(key, value);
    });

    fetch(testForm.action, {
      method: "POST",
      credentials: "same-origin",
      headers: { Accept: "application/json" },
      body: body,
    })
      .then(function (resp) {
        var ct = resp.headers.get("Content-Type") || "";
        // An expired session answers with a redirect to the login HTML page;
        // require JSON so that is reported, never parsed.
        if (!resp.ok || ct.indexOf("application/json") === -1) {
          throw new Error("request failed (" + resp.status + ") — reload the page and try again");
        }
        return resp.json();
      })
      .then(function (data) {
        show(!!data.ok, data.message || "No verdict returned.", data.detail || "");
      })
      .catch(function (err) {
        show(false, "Test could not run: " + err.message, "");
      })
      .then(function () {
        button.disabled = false;
        button.textContent = label;
      });
  });
})();
