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
// - Add a row makes one more empty row, up to the most variables a
//   component may have.
// Without this script the page works with its empty rows and its button.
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
  function showSecret(row) {
    var v = valueOf(row);
    var s = secretOf(row);
    if (v && s) {
      v.type = s.checked ? "password" : "text";
    }
  }

  function wireRow(form, row) {
    var s = secretOf(row);
    if (s) {
      s.addEventListener("change", function () {
        s.setAttribute("data-env-touched", "");
        showSecret(row);
      });
    }
    var n = row.querySelector("input[name^='name.']");
    if (n && s) {
      n.addEventListener("input", function () {
        if (!s.hasAttribute("data-env-touched")) {
          s.checked = isSecretName(form, n.value.trim());
          showSecret(row);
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
    showSecret(row);
    return row;
  }

  var forms = document.querySelectorAll("form.env-form");
  for (var f = 0; f < forms.length; f++) {
    (function (form) {
      var trs = form.querySelectorAll("tr");
      for (var r = 0; r < trs.length; r++) {
        wireRow(form, trs[r]);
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
