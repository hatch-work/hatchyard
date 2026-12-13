// env.js: an app's Environment page (appenv.go).
//
// Every rule it uses comes from the form's data attributes, which the
// console fills from the gateway model: the secret words, the reserved
// names and prefixes, the name pattern and the limits. Nothing is typed
// here a second time.
//
// - A new row's Secret box follows its name until the person ticks or
//   unticks it: a name with a secret word in it (split on _ - and .) is
//   secret, as the gateway decides.
// - A value field is a password field while its row is secret. While
//   the session has to confirm it's you (data-env-stepup), a new row's
//   value can't be typed while the row is secret; the console refuses
//   such a save as well.
// - Add a row makes one more empty row, up to the most variables a
//   component may have.
// - Paste a .env file turns its lines into rows: a name already listed
//   gets the new value, any other a new row. The text itself is never
//   sent (the box has no name); the rows go through the same Save.
//   parseDotenv takes "export ", # comments, blank lines, single and
//   double quotes, = inside values and CRLF; a value over several lines,
//   or with \n in double quotes, is left for the person to add by hand.
// Without this script the page works with its empty rows and its button,
// and the paste box stays hidden.
(function () {
  "use strict";

  function words(form, name) {
    var raw = form.getAttribute(name) || "";
    return raw.split(" ").filter(function (w) { return w !== ""; });
  }

  // isSecretName is the gateway's IsSecretName with the form's words.
  function isSecretName(form, name) {
    var list = words(form, "data-env-words");
    var parts = name.split(/[_.\-]/);
    for (var i = 0; i < parts.length; i++) {
      if (parts[i] !== "" && list.indexOf(parts[i].toLowerCase()) >= 0) {
        return true;
      }
    }
    return false;
  }

  function valueOf(row) {
    return row.querySelector("input[name^='value.']");
  }

  function secretOf(row) {
    return row.querySelector("input[data-env-secret]");
  }

  // showSecret makes the row's value a password field while it is secret,
  // and a new row's one that can't be typed in before step-up.
  function showSecret(form, row) {
    var v = valueOf(row);
    var s = secretOf(row);
    if (v && s) {
      v.type = s.checked ? "password" : "text";
      if (form.hasAttribute("data-env-stepup") && row.hasAttribute("data-env-new")) {
        v.disabled = s.checked;
      }
    }
  }

  function wireRow(form, row) {
    var s = secretOf(row);
    if (s) {
      s.addEventListener("change", function () {
        s.setAttribute("data-env-touched", "");
        showSecret(form, row);
      });
    }
    var n = row.querySelector("input[name^='name.']");
    if (n && s) {
      n.addEventListener("input", function () {
        if (!s.hasAttribute("data-env-touched")) {
          s.checked = isSecretName(form, n.value.trim());
          showSecret(form, row);
        }
      });
    }
  }

  // renumber gives a new row index i in its inputs' names and ids.
  function renumber(row, i) {
    var els = row.querySelectorAll("input, label");
    for (var k = 0; k < els.length; k++) {
      var el = els[k];
      if (el.name) {
        el.name = el.name.replace(/\.\d+$/, "." + i);
      }
      if (el.id) {
        el.id = el.id.replace(/\d+$/, String(i));
      }
      if (el.htmlFor) {
        el.htmlFor = el.htmlFor.replace(/\d+$/, String(i));
      }
    }
  }

  // addRow adds an empty row to form and answers it, or null at the
  // limit.
  function addRow(form) {
    var rows = form.querySelector("[data-env-rows]");
    var news = form.querySelectorAll("tr[data-env-new]");
    var all = form.querySelectorAll("tr input[name^='value.']").length;
    var max = parseInt(form.getAttribute("data-env-max-vars"), 10) || 0;
    if (!rows || news.length === 0 || all >= max) {
      return null;
    }
    var last = news[news.length - 1];
    var row = last.cloneNode(true);
    var inputs = row.querySelectorAll("input");
    for (var k = 0; k < inputs.length; k++) {
      if (inputs[k].type === "checkbox") {
        inputs[k].checked = false;
        inputs[k].removeAttribute("data-env-touched");
      } else {
        inputs[k].value = "";
      }
    }
    var i = parseInt(rows.value, 10) || 0;
    renumber(row, i);
    rows.value = String(i + 1);
    last.parentNode.appendChild(row);
    wireRow(form, row);
    showSecret(form, row);
    return row;
  }

  // parseDotenv reads a .env file: its rows as {name, value}, and the
  // lines it could not take.
  function parseDotenv(text) {
    var rows = [];
    var skipped = [];
    var lines = text.replace(/\r\n?/g, "\n").split("\n");
    var inside = ""; // the quote a value over several lines is open with
    for (var i = 0; i < lines.length; i++) {
      var line = lines[i].trim();
      if (inside !== "") {
        // The rest of a value over several lines, up to its closing quote.
        if (line.indexOf(inside) >= 0) {
          inside = "";
        }
        continue;
      }
      if (line === "" || line.charAt(0) === "#") {
        continue;
      }
      if (/^export\s/.test(line)) {
        line = line.replace(/^export\s+/, "");
      }
      var eq = line.indexOf("=");
      if (eq <= 0) {
        skipped.push("line " + (i + 1));
        continue;
      }
      var name = line.slice(0, eq).trim();
      var raw = line.slice(eq + 1).trim();
      var q = raw.charAt(0);
      var value;
      if (q === '"' || q === "'") {
        var end = raw.indexOf(q, 1);
        while (q === '"' && end > 0 && raw.charAt(end - 1) === "\\") {
          end = raw.indexOf(q, end + 1);
        }
        if (end < 0) {
          skipped.push(name); // its value goes on over the next lines
          inside = q;
          continue;
        }
        value = raw.slice(1, end);
        if (q === '"') {
          if (/\\n/.test(value)) {
            skipped.push(name);
            continue;
          }
          value = value.replace(/\\(["\\$`])/g, "$1");
        }
      } else {
        var hash = raw.search(/\s#/);
        value = (hash >= 0 ? raw.slice(0, hash) : raw).trim();
      }
      rows.push({ name: name, value: value });
    }
    return { rows: rows, skipped: skipped };
  }

  // rowNamed is the row of form whose name is name, listed or new.
  function rowNamed(form, name) {
    var trs = form.querySelectorAll("tr");
    for (var i = 0; i < trs.length; i++) {
      var was = trs[i].querySelector("input[name^='was.']");
      var typed = trs[i].querySelector("input[name^='name.']");
      if ((was && was.value === name) || (typed && typed.value.trim() === name)) {
        return trs[i];
      }
    }
    return null;
  }

  // emptyRow is a new row with no name yet, made when there is none.
  function emptyRow(form) {
    var news = form.querySelectorAll("tr[data-env-new]");
    for (var i = 0; i < news.length; i++) {
      var n = news[i].querySelector("input[name^='name.']");
      if (n && n.value.trim() === "") {
        return news[i];
      }
    }
    return addRow(form);
  }

  // paste puts the rows of a .env file into form and says what it did.
  function paste(form, text, note) {
    var got = parseDotenv(text);
    var added = 0;
    for (var i = 0; i < got.rows.length; i++) {
      var r = got.rows[i];
      var row = rowNamed(form, r.name);
      if (!row) {
        row = emptyRow(form);
        if (!row) {
          got.skipped.push(r.name);
          continue;
        }
        var n = row.querySelector("input[name^='name.']");
        n.value = r.name;
        n.dispatchEvent(new Event("input"));
      }
      valueOf(row).value = r.value;
      added++;
    }
    var msg = added + (added === 1 ? " row filled in." : " rows filled in.");
    if (got.skipped.length > 0) {
      msg += " Add these by hand: " + got.skipped.join(", ") + ".";
    }
    msg += " Check them, then press Save.";
    note.textContent = msg;
  }

  var forms = document.querySelectorAll("form.env-form");
  for (var f = 0; f < forms.length; f++) {
    (function (form) {
      var trs = form.querySelectorAll("tr");
      for (var r = 0; r < trs.length; r++) {
        wireRow(form, trs[r]);
      }
      var box = form.querySelector("[data-env-paste]");
      if (box) {
        box.hidden = false;
        var text = box.querySelector("[data-env-paste-text]");
        var note = box.querySelector("[data-env-paste-note]");
        box.querySelector("[data-env-paste-go]").addEventListener("click", function () {
          paste(form, text.value, note);
          text.value = "";
        });
      }
      var add = form.querySelector("[data-env-add]");
      if (add) {
        add.hidden = false;
        add.addEventListener("click", function () {
          var row = addRow(form);
          if (row) {
            row.querySelector("input[name^='name.']").focus();
          }
        });
      }
    })(forms[f]);
  }
})();
