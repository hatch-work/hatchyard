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
// - A value field is a password field while its row is secret.
// - A new row's name is checked as the gateway's EnvNameProblem checks it
//   (pattern, length, reserved names and prefixes, the same sentences from
//   data-env-name-texts), and a row with a problem says so under its name
//   and stops the save. While the session has to confirm it's you
//   (data-env-stepup holds the sentence), a new row whose name is a
//   secret's is stopped the same way: the console would refuse it.
// - The page draws one empty row for a new variable, so it works without
//   this script. With it, empty rows stay hidden until Add variable (in
//   the card's head), which shows one, or makes one more, up to the most
//   variables a component may have. The table itself is hidden while it
//   has no row to show.
// - Paste .env (in the card's head) opens the Paste a .env file box,
//   which stays hidden while closed. It turns its lines into rows: a name already listed
//   gets the new value, any other a new row. The text itself is never
//   sent (the box has no name); the rows go through the same Save.
//   parseDotenv takes "export ", # comments, blank lines, single and
//   double quotes, = inside values and CRLF; a value over several lines,
//   or with \n in double quotes, is left for the person to add by hand.
// Without this script the page works with its empty row and its Save
// button; Add variable, Paste .env and the paste box stay hidden.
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

  // showSecret makes the row's value a password field while it is secret.
  function showSecret(form, row) {
    var v = valueOf(row);
    var s = secretOf(row);
    if (v && s) {
      v.type = s.checked ? "password" : "text";
    }
  }

  function byteLength(text) {
    return new TextEncoder().encode(text).length;
  }

  // nameText is the sentence of kind for name, filled in as the gateway
  // fills it.
  function nameText(form, kind, name, prefix) {
    var texts = JSON.parse(form.getAttribute("data-env-name-texts") || "{}");
    var len = parseInt(form.getAttribute("data-env-shown-len"), 10) || 40;
    var shown = function (n) {
      var chars = Array.from(n);
      return chars.length > len ? chars.slice(0, len).join("") + "\u2026" : n;
    };
    return (texts[kind] || "")
      .split("{name}").join(shown(name))
      .split("{max}").join(form.getAttribute("data-env-max-name") || "")
      .split("{prefix}").join(prefix);
  }

  // nameProblem is the gateway's EnvNameProblem with the form's rules:
  // why name can't be added, or "".
  function nameProblem(form, name) {
    var re = new RegExp(form.getAttribute("data-env-pattern") || "^$");
    var max = parseInt(form.getAttribute("data-env-max-name"), 10) || 0;
    if (name === "") {
      return nameText(form, "empty", name, "");
    }
    if (byteLength(name) > max) {
      return nameText(form, "long", name, "");
    }
    if (!re.test(name)) {
      return nameText(form, "bad", name, "");
    }
    // Reserved names and prefixes count in any case, as the gateway's.
    var upper = name.toUpperCase();
    var reserved = words(form, "data-env-reserved");
    for (var r = 0; r < reserved.length; r++) {
      if (reserved[r].toUpperCase() === upper) {
        return nameText(form, "reserved", name, "");
      }
    }
    var prefixes = words(form, "data-env-prefixes");
    for (var i = 0; i < prefixes.length; i++) {
      if (upper.indexOf(prefixes[i].toUpperCase()) === 0) {
        return nameText(form, "prefix", name, prefixes[i]);
      }
    }
    return "";
  }

  // checkRow says under a new row's name why it can't be saved, if it
  // can't, and answers that.
  function checkRow(form, row) {
    var n = row.querySelector("input[name^='name.']");
    if (!n) {
      return "";
    }
    var name = n.value.trim();
    var value = valueOf(row);
    var msg = "";
    if (name !== "" || (value && value.value !== "")) {
      msg = nameProblem(form, name);
    }
    if (msg === "" && name !== "" && form.hasAttribute("data-env-stepup") && isSecretName(form, name)) {
      msg = form.getAttribute("data-env-stepup");
    }
    n.setCustomValidity(msg);
    var line = row.querySelector("[data-env-problem]");
    if (!line) {
      line = document.createElement("p");
      line.className = "l";
      line.setAttribute("data-env-problem", "");
      n.parentNode.appendChild(line);
    }
    line.textContent = msg;
    line.hidden = msg === "";
    return msg;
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
    if (n) {
      n.addEventListener("input", function () {
        if (s && !s.hasAttribute("data-env-touched")) {
          s.checked = isSecretName(form, n.value.trim());
          showSecret(form, row);
        }
        checkRow(form, row);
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

  // isEmpty says a new row has no name and no value typed.
  function isEmpty(row) {
    var n = row.querySelector("input[name^='name.']");
    var v = valueOf(row);
    return n && n.value.trim() === "" && (!v || v.value === "");
  }

  // syncTable hides form's table while it has no row to show.
  function syncTable(form) {
    var wrap = form.querySelector(".table-wrap");
    if (wrap) {
      wrap.hidden = form.querySelector("tr:not([hidden]) td") === null;
    }
  }

  // show makes a hidden row visible and answers it.
  function show(form, row) {
    row.hidden = false;
    syncTable(form);
    return row;
  }

  // addRow shows a hidden empty row of form, or adds one, and answers it,
  // or null at the limit.
  function addRow(form) {
    var waiting = form.querySelector("tr[data-env-new][hidden]");
    if (waiting) {
      return show(form, waiting);
    }
    var rows = form.querySelector("[data-env-rows]");
    var news = form.querySelectorAll("tr[data-env-new]");
    var all = form.querySelectorAll("tr input[name^='value.']").length;
    var max = parseInt(form.getAttribute("data-env-max-vars"), 10) || 0;
    if (!rows || news.length === 0 || all >= max) {
      return null;
    }
    var last = news[news.length - 1];
    var row = last.cloneNode(true);
    var problem = row.querySelector("[data-env-problem]");
    if (problem) {
      problem.parentNode.removeChild(problem);
    }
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
    return show(form, row);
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
        return show(form, news[i]);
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
      if (row && valueOf(row).disabled) {
        got.skipped.push(r.name); // a secret, before confirming it's you
        continue;
      }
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
      checkRow(form, row);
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
      var card = form.closest("section") || form;
      var trs = form.querySelectorAll("tr");
      for (var r = 0; r < trs.length; r++) {
        wireRow(form, trs[r]);
        if (trs[r].hasAttribute("data-env-new") && isEmpty(trs[r])) {
          trs[r].hidden = true;
        }
      }
      syncTable(form);
      var box = form.querySelector("[data-env-paste]");
      var open = card.querySelector("[data-env-paste-open]");
      if (box && open) {
        open.hidden = false;
        open.addEventListener("click", function () {
          box.hidden = false;
          box.open = true;
          box.querySelector("[data-env-paste-text]").focus();
        });
        box.addEventListener("toggle", function () {
          // Closed, the box goes away again: Paste .env opens it.
          box.hidden = !box.open;
          open.setAttribute("aria-expanded", box.open ? "true" : "false");
        });
        var text = box.querySelector("[data-env-paste-text]");
        var note = box.querySelector("[data-env-paste-note]");
        box.querySelector("[data-env-paste-go]").addEventListener("click", function () {
          paste(form, text.value, note);
          text.value = "";
        });
      }
      form.addEventListener("submit", function (ev) {
        var bad = false;
        var news = form.querySelectorAll("tr[data-env-new]");
        for (var k = 0; k < news.length; k++) {
          if (checkRow(form, news[k]) !== "") {
            bad = true;
          }
        }
        if (bad) {
          ev.preventDefault();
          form.reportValidity();
        }
      });
      var add = card.querySelector("[data-env-add]");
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
