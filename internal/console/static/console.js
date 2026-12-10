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
