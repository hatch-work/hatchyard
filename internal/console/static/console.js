// console.js: "Updated <n>s ago · refreshes every 5s".
//
// Every second the count under [data-ago] grows. Every 5 seconds, while the
// tab is shown, the page asks [data-fresh] for the workspace's version; when
// it changed, the page fetches itself, swaps each [data-live][id] region for
// the new one (the server's own HTML, through DOMParser) and gives each row
// ([data-key]) that is new or whose data-state changed one soft highlight,
// none with reduced motion. A failed fetch keeps the count growing and waits
// longer before the next try.
// [data-autosubmit] fields submit their form for the person: a search box 300 ms
// after the last key, a select as soon as it changes. Without this script the
// form still works with its own button and Enter. After a search reloads the
// page the box gets the cursor back, at the end of its text.
// <time data-local-date datetime="..."> shows its day in this browser's time
// zone ("15 Jan 2027"); without this script it keeps the server's UTC day.
// [data-copy] buttons put their value on the clipboard and say "Copied" for
// 2 seconds; without a clipboard they select the text beside them instead.
// [data-logs] is an app's log: new lines arrive from its live tail (an
// EventSource) and are added at the bottom, built with textContent only.
// Follow keeps the newest line in view; scrolling up turns it off. Pause
// holds new lines and counts them. At most 2000 lines are kept.
// The topbar's menus (<details class="profile">, <details class="switcher">)
// close on a click outside them and on Escape, which gives the focus back
// to the button that opened them. Opening one closes the other. Without
// this script they still open and close as <details>.
// [data-upload] sends a project's files (sites_upload.go): a folder or files
// picked, or dropped on [data-drop] (folders are walked). It leaves out the
// paths with a segment named in data-ignored (counted in the field
// data-ignored-field), checks the caps the page gives in data-max-*, names
// the file that is over, and posts the csrf field first, then the form's
// fields, then a path and a file part for each file. The answer's next page
// is opened; a refusal's plain-text sentence is shown. Submitting the form
// while its upload is the chosen start starts the upload instead.
// [data-addresses] is a name field whose form shows the address the name
// gets: each [data-address] in the form holds its pattern, such as
// <name>.example.com, and shows it with the name typed (lower case), or
// the pattern itself while the field is empty. Without this script the
// address the page was drawn with stays, beside the pattern.
// [data-tz-default] is a time zone field: left empty, it takes the
// browser's own zone (the Team page's Changes section).
// [data-vpn] is the header's VPN line (network.go): every data-vpn-every
// ms, while the tab is shown, it asks its address for the viewer's own
// VPN state and shows data-vpn-on or data-vpn-off with its dot, with no
// page reload. With no device, or the network off, it hides.
// [data-once] sections hold a secret shown once (a join code, a VPN setup):
// they are taken off the page when it is left (pagehide), so Back cannot
// bring them up again from the browser's memory. A [data-submit-once]
// form's buttons are turned off once it is sent, so a double click sends
// it once.
(function () {
  "use strict";

  var MENUS = "header details.profile, header details.switcher";

  function closeAll(except) {
    var open = document.querySelectorAll(MENUS);
    for (var i = 0; i < open.length; i++) {
      if (open[i] !== except && open[i].open) {
        open[i].open = false;
      }
    }
  }

  document.addEventListener("click", function (e) {
    var t = e.target && e.target.closest ? e.target.closest(MENUS) : null;
    closeAll(t);
  });
  document.addEventListener("focusin", function (e) {
    var t = e.target && e.target.closest ? e.target.closest(MENUS) : null;
    closeAll(t);
  });
  document.addEventListener("keydown", function (e) {
    if (e.key !== "Escape" && e.key !== "Esc") {
      return;
    }
    var open = document.querySelectorAll(MENUS);
    for (var i = 0; i < open.length; i++) {
      if (open[i].open) {
        open[i].open = false;
        var s = open[i].querySelector("summary");
        if (s && open[i].contains(document.activeElement)) {
          s.focus();
        }
      }
    }
  });
})();

(function () {
  "use strict";

  function selectNear(b) {
    var el = b.previousElementSibling;
    if (!el || !window.getSelection || !document.createRange) {
      return;
    }
    var range = document.createRange();
    range.selectNodeContents(el);
    var sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
  }

  function copied(b) {
    if (b.hasAttribute("data-done")) {
      return;
    }
    var text = b.textContent;
    var label = b.getAttribute("aria-label");
    b.setAttribute("data-done", "");
    b.textContent = "Copied";
    if (label !== null) {
      b.setAttribute("aria-label", "Copied");
    }
    setTimeout(function () {
      b.removeAttribute("data-done");
      b.textContent = text;
      if (label !== null) {
        b.setAttribute("aria-label", label);
      }
    }, 2000);
  }

  // One listener for the page: live regions swap their buttons.
  document.addEventListener("click", function (e) {
    var b = e.target && e.target.closest ? e.target.closest("[data-copy]") : null;
    if (!b) {
      return;
    }
    e.preventDefault();
    var value = b.getAttribute("data-copy") || "";
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(value).then(
        function () {
          copied(b);
        },
        function () {
          selectNear(b);
        }
      );
    } else {
      selectNear(b);
    }
  });
})();

(function () {
  "use strict";

  var fields = document.querySelectorAll("[data-autosubmit]");
  var KEEP = "hatchyard-keep-focus";
  var timer = 0;

  function send(el) {
    if (!el.form) {
      return;
    }
    try {
      if (el.type === "search") {
        sessionStorage.setItem(KEEP, el.name);
      }
    } catch (e) {
      // No storage: the page just loads without the cursor.
    }
    if (el.form.requestSubmit) {
      el.form.requestSubmit();
    } else {
      el.form.submit();
    }
  }

  for (var i = 0; i < fields.length; i++) {
    (function (el) {
      if (el.type === "search") {
        el.addEventListener("input", function () {
          clearTimeout(timer);
          timer = setTimeout(function () {
            send(el);
          }, 300);
        });
      } else {
        el.addEventListener("change", function () {
          send(el);
        });
      }
    })(fields[i]);
  }

  try {
    var keep = sessionStorage.getItem(KEEP);
    if (keep) {
      sessionStorage.removeItem(KEEP);
      var box = document.querySelector('[data-autosubmit][name="' + keep + '"]');
      if (box && box.focus) {
        box.focus();
        if (box.setSelectionRange && box.value) {
          box.setSelectionRange(box.value.length, box.value.length);
        }
      }
    }
  } catch (e) {
    // No storage.
  }
})();

(function () {
  "use strict";

  var line = document.querySelector("[data-fresh]");
  if (!line || !window.fetch || !window.DOMParser) {
    return;
  }
  var url = line.getAttribute("data-fresh");
  var v = line.getAttribute("data-v") || "";
  var at = Number(line.getAttribute("data-at")) || 0;
  // since is when the page last had good data, by this browser's clock.
  var since = Date.now();
  var busy = false;
  var fails = 0;
  var wait = 0; // ticks of 5 s to skip after failures
  // These requests are not the person's activity: they do not keep the
  // session alive.
  var PASSIVE = { "X-Hatchyard-Passive": "1" };
  var still = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)");

  function ago() {
    var s = Math.max(0, Math.floor((Date.now() - since) / 1000));
    var text = s < 60 ? s + "s" : Math.floor(s / 60) + " min";
    var els = document.querySelectorAll("[data-ago]");
    for (var i = 0; i < els.length; i++) {
      if (els[i].textContent !== text) {
        els[i].textContent = text;
      }
    }
  }

  function failed() {
    fails++;
    wait = Math.min(Math.pow(2, fails) - 1, 11); // next try after 10 s, 20 s, 40 s, then each minute
  }

  function flash(el) {
    if (still && still.matches) {
      return;
    }
    var done = function () {
      el.classList.remove("flash");
    };
    el.addEventListener("animationend", done, { once: true });
    setTimeout(done, 2500);
    el.classList.add("flash");
  }

  // swap replaces each live region with the same one from doc, and returns
  // the rows to highlight.
  function swap(doc) {
    var before = {};
    var old = document.querySelectorAll("[data-live] [data-key]");
    for (var i = 0; i < old.length; i++) {
      before[old[i].getAttribute("data-key")] = old[i].getAttribute("data-state");
    }
    var regions = document.querySelectorAll("[data-live][id]");
    var swapped = false;
    for (var j = 0; j < regions.length; j++) {
      var next = doc.getElementById(regions[j].id);
      if (next && next.hasAttribute("data-live")) {
        regions[j].replaceChildren.apply(regions[j], Array.prototype.slice.call(next.childNodes));
        swapped = true;
      }
    }
    if (!swapped) {
      return null;
    }
    var rows = [];
    var now = document.querySelectorAll("[data-live] [data-key]");
    for (var k = 0; k < now.length; k++) {
      var key = now[k].getAttribute("data-key");
      if (!Object.prototype.hasOwnProperty.call(before, key) || before[key] !== now[k].getAttribute("data-state")) {
        rows.push(now[k]);
      }
    }
    return rows;
  }

  function reload(nv, nat) {
    return fetch(location.href, { cache: "no-store", credentials: "same-origin", headers: PASSIVE })
      .then(function (r) {
        if (!r.ok) {
          throw new Error("page " + r.status);
        }
        return r.text();
      })
      .then(function (html) {
        var doc = new DOMParser().parseFromString(html, "text/html");
        // A workspace that got its first app (or lost its last) is laid
        // out differently: load the whole page rather than swap regions.
        var was = document.querySelector("[data-shape]");
        var now = doc.querySelector("[data-shape]");
        if (was && now && was.getAttribute("data-shape") !== now.getAttribute("data-shape")) {
          window.location.reload();
          return;
        }
        var rows = swap(doc);
        if (rows === null) {
          throw new Error("no live regions");
        }
        rows.forEach(flash);
        v = nv;
        at = nat;
        line.setAttribute("data-v", v);
        line.setAttribute("data-at", String(at));
        since = Date.now();
      });
  }

  function poll() {
    if (busy || document.hidden) {
      return;
    }
    busy = true;
    fetch(url, { cache: "no-store", credentials: "same-origin", headers: PASSIVE })
      .then(function (r) {
        if (!r.ok) {
          throw new Error("version " + r.status);
        }
        return r.json();
      })
      .then(function (d) {
        if (!d || typeof d.v !== "string" || d.v === "") {
          throw new Error("no version");
        }
        var nat = Number(d.at) || 0;
        if (d.v !== v) {
          return reload(d.v, nat);
        }
        // The same version: good data, but only as new as its read.
        if (nat !== at) {
          at = nat;
          since = Date.now();
        }
      })
      .then(function () {
        fails = 0;
        wait = 0;
      }, failed)
      .then(function () {
        busy = false;
        ago();
      });
  }

  setInterval(ago, 1000);
  setInterval(function () {
    if (wait > 0) {
      wait--;
      return;
    }
    poll();
  }, 5000);
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden) {
      wait = 0;
      poll();
    }
  });
  ago();
})();

(function () {
  "use strict";

  var box = document.querySelector("[data-logs]");
  var ctl = document.querySelector("[data-logctl]");
  if (!box || !ctl || !window.EventSource) {
    return;
  }
  var list = box.querySelector("ol");
  var note = document.querySelector("[data-logs-note]");
  var followB = ctl.querySelector("[data-follow]");
  var pauseB = ctl.querySelector("[data-pause]");
  var waitEl = ctl.querySelector("[data-waiting]");
  var url = box.getAttribute("data-logs");
  var q = (box.getAttribute("data-q") || "").toLowerCase();
  var only = box.getAttribute("data-level") || "";
  var MAX = 2000;
  var follow = true;
  var paused = false;
  var held = [];
  var es = null;
  var retried = false;
  var over = false; // the page is going away, or the gateway said no
  var from = Date.now(); // new lines are those after this

  function say(text) {
    if (note) {
      note.textContent = text;
    }
  }

  function atBottom() {
    return box.scrollHeight - box.scrollTop - box.clientHeight < 8;
  }

  function toBottom() {
    box.scrollTop = box.scrollHeight;
  }

  function setFollow(on) {
    follow = on;
    followB.setAttribute("aria-pressed", on ? "true" : "false");
    if (on) {
      toBottom();
    }
  }

  function part(tag, cls, text) {
    var el = document.createElement(tag);
    if (cls) {
      el.className = cls;
    }
    el.textContent = text;
    return el;
  }

  function row(d) {
    var li = document.createElement("li");
    if (d.gap) {
      li.className = "lg-gap";
      li.textContent = d.time + " · The app restarted here, so some lines may be missing.";
      return li;
    }
    if (d.level === "error" || d.level === "warn") {
      li.className = "lv-" + d.level;
    }
    li.appendChild(part("time", "", String(d.time || "")));
    li.appendChild(part("span", "lw", String(d.word || "")));
    li.appendChild(part("span", "lt", String(d.text || "")));
    if (d.restart) {
      li.appendChild(part("span", "lr", "before restart"));
    }
    return li;
  }

  function add(items) {
    if (!items.length) {
      return;
    }
    var empty = box.querySelector(".lge");
    if (empty) {
      empty.remove();
    }
    var frag = document.createDocumentFragment();
    for (var i = 0; i < items.length; i++) {
      frag.appendChild(row(items[i]));
    }
    list.appendChild(frag);
    while (list.childElementCount > MAX) {
      list.firstElementChild.remove();
    }
    if (follow) {
      toBottom();
    }
  }

  function waiting() {
    var n = held.length;
    waitEl.textContent = n === 0 ? "" : n === 1 ? "1 new line waiting" : n + " new lines waiting";
  }

  function take(d) {
    if (paused) {
      held.push(d);
      if (held.length > MAX) {
        held.shift();
      }
      waiting();
      return;
    }
    add([d]);
  }

  function close() {
    if (es) {
      es.close();
      es = null;
    }
  }

  function stopped() {
    close();
    if (over) {
      return;
    }
    say("The live view stopped. Reload to start it again.");
    if (!retried) {
      // One more try after 10 s, never a storm of them.
      retried = true;
      var at = Date.now();
      setTimeout(function () {
        if (!over && !es) {
          open(at);
        }
      }, 10000);
    }
  }

  function open(since) {
    var secs = Math.min(300, Math.max(1, Math.ceil((Date.now() - since) / 1000) + 1));
    es = new EventSource(url + (url.indexOf("?") < 0 ? "?" : "&") + "since=" + secs + "s");
    es.addEventListener("open", function () {
      say("");
    });
    es.addEventListener("line", function (e) {
      var d;
      try {
        d = JSON.parse(e.data);
      } catch (x) {
        return;
      }
      if (only && d.level !== only) {
        return;
      }
      if (q && String(d.text || "").toLowerCase().indexOf(q) < 0) {
        return;
      }
      take(d);
    });
    es.addEventListener("gap", function (e) {
      try {
        var d = JSON.parse(e.data);
        take({ gap: true, time: String(d.time || "") });
      } catch (x) {
        // A gap the page cannot read is left out.
      }
    });
    es.addEventListener("busy", function () {
      over = true;
      close();
      say("Too many live views are open for this app. Close one and reload.");
    });
    es.addEventListener("end", stopped);
    es.onerror = stopped;
  }

  followB.addEventListener("click", function () {
    setFollow(!follow);
  });
  pauseB.addEventListener("click", function () {
    paused = !paused;
    pauseB.textContent = paused ? "Resume" : "Pause";
    if (!paused) {
      var lines = held;
      held = [];
      waiting();
      add(lines);
    }
  });
  box.addEventListener("scroll", function () {
    var bottom = atBottom();
    if (follow !== bottom) {
      setFollow(bottom);
    }
  });
  window.addEventListener("pagehide", function () {
    over = true;
    close();
  });

  ctl.hidden = false;
  toBottom();
  open(from);
})();

(function () {
  "use strict";

  var MB = 1048576;

  function mb(n) {
    return Math.ceil(n / MB);
  }

  function setup(box) {
    var maxFiles = Number(box.getAttribute("data-max-files"));
    var maxFile = Number(box.getAttribute("data-max-file-bytes"));
    var maxTotal = Number(box.getAttribute("data-max-total-bytes"));
    var ignoredNames = (box.getAttribute("data-ignored") || "").split(" ");
    var ignoredField = box.getAttribute("data-ignored-field");
    var SEP = String.fromCharCode(47);
    var left = 0;
    var busy = false;
    var drop = box.querySelector("[data-drop]");
    var chosenLine = box.querySelector("[data-chosen]");
    var errLine = box.querySelector("[data-upload-error]");
    var go = box.querySelector("[data-upload-go]");
    var chosen = [];

    function fail(msg) {
      errLine.textContent = msg;
      errLine.hidden = !msg;
    }

    // check is the first cap the files break, in words, or "".
    function check(files) {
      if (files.length > maxFiles) {
        return "This upload has " + files.length.toLocaleString() + " files; an upload may have at most " + maxFiles + ".";
      }
      var total = 0;
      for (var i = 0; i < files.length; i++) {
        var f = files[i];
        if (f.file.size > maxFile) {
          return f.path + " is " + mb(f.file.size) + " MB; a file may be at most " + mb(maxFile) + " MB.";
        }
        total += f.file.size;
      }
      if (total > maxTotal) {
        return "These files come to " + mb(total) + " MB; an upload may be at most " + mb(maxTotal) + " MB in total.";
      }
      return "";
    }

    function ignored(path) {
      return path.split(SEP).some(function (seg) { return ignoredNames.indexOf(seg) >= 0; });
    }

    function choose(all) {
      var files = all.filter(function (f) { return !ignored(f.path); });
      left = all.length - files.length;
      chosen = files;
      var bad = files.length ? check(files) : "";
      fail(bad);
      var line = files.length ? files.length.toLocaleString() + " files chosen." : "";
      if (left) {
        line += " " + left.toLocaleString() + " files in " + ignoredNames.join(", ") + " are left out: they are not needed to run the site.";
      }
      chosenLine.textContent = line;
      go.disabled = !files.length || bad !== "";
    }

    var picks = box.querySelectorAll("[data-pick]");
    for (var i = 0; i < picks.length; i++) {
      picks[i].addEventListener("change", function (e) {
        var list = e.target.files;
        var files = [];
        for (var j = 0; j < list.length; j++) {
          files.push({ path: list[j].webkitRelativePath || list[j].name, file: list[j] });
        }
        choose(files);
      });
    }

    // walk adds the files under a dropped entry; fullPath starts with the
    // separator, which is left off.
    function walk(entry, out) {
      return new Promise(function (resolve, reject) {
        if (entry.isFile) {
          entry.file(function (f) {
            out.push({ path: entry.fullPath.slice(1), file: f });
            resolve();
          }, reject);
          return;
        }
        var reader = entry.createReader();
        var all = [];
        (function more() {
          reader.readEntries(function (batch) {
            if (!batch.length) {
              Promise.all(all.map(function (c) { return walk(c, out); })).then(resolve, reject);
              return;
            }
            all = all.concat(Array.prototype.slice.call(batch));
            more();
          }, reject);
        })();
      });
    }

    drop.addEventListener("dragover", function (e) {
      e.preventDefault();
      drop.classList.add("over");
    });
    drop.addEventListener("dragleave", function () {
      drop.classList.remove("over");
    });
    drop.addEventListener("drop", function (e) {
      e.preventDefault();
      drop.classList.remove("over");
      var items = e.dataTransfer.items;
      var out = [];
      var walks = [];
      for (var j = 0; j < items.length; j++) {
        var entry = items[j].webkitGetAsEntry ? items[j].webkitGetAsEntry() : null;
        if (entry) {
          walks.push(walk(entry, out));
        }
      }
      Promise.all(walks).then(function () {
        out.sort(function (a, b) { return a.path < b.path ? -1 : a.path > b.path ? 1 : 0; });
        choose(out);
      }, function () {
        fail("Some of the dropped files could not be read. Choose the folder instead.");
      });
    });

    function send() {
      if (busy) {
        return;
      }
      var bad = check(chosen);
      if (bad || !chosen.length) {
        fail(bad || "Choose a folder or files to upload first.");
        return;
      }
      var fd = new FormData();
      fd.append("csrf", box.getAttribute("data-csrf"));
      var form = box.closest("form");
      if (form) {
        var els = form.elements;
        for (var k = 0; k < els.length; k++) {
          var el = els[k];
          if (!el.name || el.name === "csrf" || el.type === "file" || ((el.type === "radio" || el.type === "checkbox") && !el.checked)) {
            continue;
          }
          fd.append(el.name, el.value);
        }
      }
      fd.append(ignoredField, String(left));
      for (var n = 0; n < chosen.length; n++) {
        fd.append("path", chosen[n].path);
        fd.append("file", chosen[n].file, chosen[n].path);
      }
      busy = true;
      go.disabled = true;
      fail("");
      chosenLine.textContent = "Uploading " + chosen.length.toLocaleString() + " files. Keep this page open.";
      fetch(box.getAttribute("data-action"), { method: "POST", body: fd, credentials: "same-origin", cache: "no-store" }).then(function (res) {
        var json = (res.headers.get("Content-Type") || "").indexOf("application/json") === 0;
        if (res.ok && json) {
          return res.json().then(function (j) {
            window.location.assign(j.next);
          });
        }
        var plain = (res.headers.get("Content-Type") || "").indexOf("text/plain") === 0;
        return res.text().then(function (t) {
          var refusal = new Error(res.ok ? "Your session may have ended. Reload the page and try again." : plain && t ? t : "The upload was refused. Reload the page and try again.");
          refusal.refused = true;
          throw refusal;
        });
      }).catch(function (err) {
        busy = false;
        go.disabled = false;
        chosenLine.textContent = "";
        fail(err && err.refused && err.message ? err.message : "The upload did not go through. Check your connection and try again.");
      });
    }

    go.addEventListener("click", send);
    var opt = box.closest(".sf-opt");
    var owner = box.closest("form");
    if (owner && opt) {
      owner.addEventListener("submit", function (e) {
        if (opt.querySelector(".sf-pick:checked")) {
          e.preventDefault();
          send();
        }
      });
    }
  }

  var boxes = document.querySelectorAll("[data-upload]");
  for (var b = 0; b < boxes.length; b++) {
    setup(boxes[b]);
  }
})();

(function () {
  "use strict";

  function bindAddresses(field) {
    var form = field.closest("form");
    if (!form) {
      return;
    }
    var shown = form.querySelectorAll("[data-address]");
    field.addEventListener("input", function () {
      var name = field.value.trim().toLowerCase();
      for (var i = 0; i < shown.length; i++) {
        var pattern = shown[i].getAttribute("data-address") || "";
        shown[i].textContent = name ? pattern.split("<name>").join(name) : pattern;
      }
    });
  }

  var names = document.querySelectorAll("[data-addresses]");
  for (var n = 0; n < names.length; n++) {
    bindAddresses(names[n]);
  }
})();

(function () {
  "use strict";

  // A [data-tz-default] field left empty takes the browser's own time
  // zone, such as Europe/Amsterdam; the person can still change it.
  var zone = "";
  try {
    zone = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
  } catch (e) {
    zone = "";
  }
  var fields = document.querySelectorAll("[data-tz-default]");
  for (var i = 0; i < fields.length && zone; i++) {
    if (!fields[i].value) {
      fields[i].value = zone;
    }
  }
})();

(function () {
  "use strict";

  var box = document.querySelector("[data-vpn]");
  if (!box || !window.fetch) {
    return;
  }
  var url = box.getAttribute("data-vpn");
  var every = Number(box.getAttribute("data-vpn-every")) || 30000;
  var word = box.querySelector("[data-vpn-word]");
  // Not the person's activity: it does not keep the session alive.
  var PASSIVE = { "X-Hatchyard-Passive": "1" };
  var busy = false;

  function show(d) {
    if (!d || !d.on || !d.devices) {
      box.hidden = true;
      return;
    }
    var on = d.connected === true;
    box.hidden = false;
    box.classList.toggle("st-run", on);
    box.classList.toggle("st-off", !on);
    box.setAttribute("data-state", on ? "connected" : "not-connected");
    if (word) {
      word.textContent = box.getAttribute(on ? "data-vpn-on" : "data-vpn-off") || "";
    }
  }

  function poll() {
    if (busy || document.hidden) {
      return;
    }
    busy = true;
    fetch(url, { cache: "no-store", credentials: "same-origin", headers: PASSIVE })
      .then(function (r) {
        if (!r.ok) {
          throw new Error("vpn " + r.status);
        }
        return r.json();
      })
      .then(show, function () {
        // Unknown right now: keep what is shown.
      })
      .then(function () {
        busy = false;
      });
  }

  setInterval(poll, every);
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden) {
      poll();
    }
  });
})();

(function () {
  "use strict";

  window.addEventListener("pagehide", function () {
    var once = document.querySelectorAll("[data-once]");
    for (var i = 0; i < once.length; i++) {
      once[i].parentNode.removeChild(once[i]);
    }
  });

  document.addEventListener("submit", function (e) {
    var f = e.target;
    if (!f || !f.hasAttribute || !f.hasAttribute("data-submit-once")) {
      return;
    }
    if (f.getAttribute("data-sent") === "1") {
      e.preventDefault();
      return;
    }
    f.setAttribute("data-sent", "1");
    // After this event, so the button's own name and value are still sent.
    setTimeout(function () {
      var bs = f.querySelectorAll("button[type=submit], button:not([type])");
      for (var i = 0; i < bs.length; i++) {
        bs[i].disabled = true;
      }
    }, 0);
  });
})();

(function () {
  "use strict";

  var months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  var els = document.querySelectorAll("time[data-local-date]");
  for (var i = 0; i < els.length; i++) {
    var d = new Date(els[i].getAttribute("datetime"));
    if (!isNaN(d.getTime())) {
      els[i].textContent = d.getDate() + " " + months[d.getMonth()] + " " + d.getFullYear();
    }
  }
})();
