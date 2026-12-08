"use strict";
// market.js: live search and endless scroll on /marketplace.
//
// The page works without it: search is a GET form and "Show 50 more" is a
// link. This script only fetches the same page with partial=grid and moves
// the server's own, already escaped, nodes into place. It never builds HTML
// from strings, and it fetches nothing but /marketplace on this origin.
(function () {
  const form = document.querySelector("form[data-search]");
  const input = document.getElementById("mkt-q");
  const live = document.querySelector("[data-live]");
  const top = document.querySelector(".mkt-top");
  if (!form || !input) {
    return;
  }

  const DEBOUNCE_MS = 120;
  const MIN_CHARS = 2;
  let timer = 0;
  let searchCtl = null;
  let moreCtl = null;
  let lastKey = keyOf(normalised(new URLSearchParams(location.search)));
  let observer = null;
  let sayTimer = 0;
  const RETRY_MS = 5000;

  // paramsOf is the form's fields without partial. Unless forced, a query of
  // fewer than MIN_CHARS letters is left out, which brings the shelves back.
  function paramsOf(force) {
    return normalised(new URLSearchParams(new FormData(form)), force);
  }

  // normalised drops partial and page, and a q that is blank or too short,
  // and sorts the rest, so a key from the address and a key from the form
  // compare equal whatever order their fields came in.
  function normalised(p, force) {
    const q = (p.get("q") || "").trim();
    if (q === "" || (!force && Array.from(q).length < MIN_CHARS)) {
      p.delete("q");
    }
    p.delete("partial");
    p.delete("page");
    p.sort();
    return p;
  }

  function keyOf(p) {
    const s = p.toString();
    return s === "" ? "/marketplace" : "/marketplace?" + s;
  }

  // partialURL is href with partial=grid, or "" when href is not the
  // marketplace on this origin.
  function partialURL(href) {
    let u;
    try {
      u = new URL(href, document.baseURI);
    } catch (e) {
      return "";
    }
    if (u.origin !== location.origin || u.pathname !== "/marketplace") {
      return "";
    }
    u.searchParams.set("partial", "grid");
    return "/marketplace" + u.search;
  }

  // fetchGrid fetches a fragment and parses it, or resolves to null on any
  // failure, so the caller leaves the page as it is.
  async function fetchGrid(url, signal) {
    if (url === "" || !url.startsWith("/marketplace")) {
      return null;
    }
    try {
      const res = await fetch(url, {
        signal: signal,
        credentials: "same-origin",
        redirect: "error",
        headers: { "Accept": "text/html" },
      });
      const type = res.headers.get("Content-Type") || "";
      if (!res.ok || !type.startsWith("text/html")) {
        return null;
      }
      const text = await res.text();
      return new DOMParser().parseFromString(text, "text/html");
    } catch (e) {
      return null; // aborted, offline or refused
    }
  }

  // say announces text in the live region. It empties the region first
  // and fills it a moment later, so the same text twice is read twice.
  function say(text) {
    if (!live) {
      return;
    }
    clearTimeout(sayTimer);
    live.textContent = "";
    sayTimer = setTimeout(function () {
      live.textContent = text;
    }, 60);
  }

  // countText is what the fragment says about its results, for the live
  // region.
  function countText(doc) {
    const bar = doc.querySelector(".mkt-resbar p");
    if (bar) {
      return bar.textContent.trim();
    }
    const empty = doc.querySelector(".mkt-empty p");
    if (empty) {
      return empty.textContent.trim();
    }
    return "Showing the marketplace front page.";
  }

  // search swaps in the results for the form as it is now. It resolves to
  // false only when the fetch failed and no newer search replaced it.
  async function search(force) {
    clearTimeout(timer);
    const key = keyOf(paramsOf(force));
    // Any search still on its way is out of date now, even when the box is
    // back to what is on screen ("phx", then backspace to "ph").
    if (searchCtl) {
      searchCtl.abort();
      searchCtl = null;
    }
    if (key === lastKey) {
      return true;
    }
    if (moreCtl) {
      moreCtl.abort();
      moreCtl = null;
    }
    const ctl = new AbortController();
    searchCtl = ctl;
    const doc = await fetchGrid(partialURL(key), ctl.signal);
    if (ctl !== searchCtl) {
      return true;
    }
    searchCtl = null;
    if (doc === null) {
      return false;
    }
    const rail = document.querySelector("[data-rail]");
    const grid = document.querySelector("[data-grid]");
    const newRail = doc.querySelector("[data-rail]");
    const newGrid = doc.querySelector("[data-grid]");
    if (!rail || !grid || !newRail || !newGrid) {
      return false;
    }
    const text = countText(doc); // before the nodes leave doc
    rail.replaceWith(newRail);
    grid.replaceWith(newGrid);
    lastKey = key;
    if (top) {
      top.classList.toggle("is-compact", newGrid.getAttribute("data-view") === "grid");
    }
    history.replaceState(history.state, "", key);
    say(text);
    watchMore();
    return true;
  }

  async function loadMore(link) {
    if (moreCtl) {
      return;
    }
    const ctl = new AbortController();
    moreCtl = ctl;
    const doc = await fetchGrid(partialURL(link.getAttribute("href") || ""), ctl.signal);
    if (ctl !== moreCtl) {
      return;
    }
    moreCtl = null;
    const list = document.querySelector("[data-grid] .mkt-grid");
    const newList = doc && doc.querySelector("[data-grid] .mkt-grid");
    if (doc && link.isConnected && list && !newList) {
      // A fragment that parses but holds no grid is the end.
      link.remove();
      watchMore();
      return;
    }
    if (!link.isConnected || !list || !newList) {
      // The link stays a working link; try again in a while if it is
      // still the one on the page.
      setTimeout(function () {
        if (observer && link === document.querySelector("[data-grid] .mkt-more")) {
          observer.unobserve(link);
          observer.observe(link);
        }
      }, RETRY_MS);
      return;
    }
    const items = Array.from(newList.children);
    if (items.length === 0) {
      link.remove();
      watchMore();
      return;
    }
    list.append(...items);
    const next = doc.querySelector("[data-grid] .mkt-more");
    if (next) {
      link.replaceWith(next);
    } else {
      link.remove();
    }
    say(items.length === 1 ? "Loaded 1 more." : "Loaded " + items.length + " more.");
    watchMore();
  }

  // watchMore loads the next page when the more link comes near the screen.
  function watchMore() {
    if (!("IntersectionObserver" in window)) {
      return;
    }
    if (observer) {
      observer.disconnect();
    }
    const link = document.querySelector("[data-grid] .mkt-more");
    if (!link) {
      return;
    }
    observer = new IntersectionObserver(function (entries) {
      for (const e of entries) {
        if (e.isIntersecting) {
          loadMore(e.target);
        }
      }
    }, { rootMargin: "0px 0px 600px 0px" });
    observer.observe(link);
  }

  // ripple asks the background field, when the page has one, to ripple
  // from about where the caret is.
  function ripple() {
    const field = window.hatchField;
    if (!field || typeof field.ripple !== "function") {
      return;
    }
    const r = form.getBoundingClientRect();
    const x = r.left + Math.min(r.width - 40, 40 + input.value.length * 9);
    field.ripple(x, r.top + r.height / 2);
  }

  input.addEventListener("input", function () {
    ripple();
    clearTimeout(timer);
    timer = setTimeout(function () {
      search(false);
    }, DEBOUNCE_MS);
  });
  form.addEventListener("submit", function (ev) {
    // Enter searches at once, even for one letter. If that fails, the
    // form goes the ordinary way.
    ev.preventDefault();
    search(true).then(function (ok) {
      if (!ok) {
        form.submit();
      }
    });
  });
  watchMore();
})();
