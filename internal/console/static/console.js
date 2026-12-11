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
