"use strict";

// field.js draws the living background of the marketplace front page,
// ported from the approved prototype (front-page-v7): a grid of dots, the
// building blocks sending pulses to each other along the grid, a block being
// replaced blue/green (the new one lights up beside the old, then the old
// fades out), and a ripple under the mouse and on each keystroke in the
// search box. The numbers and colours are the prototype's.
//
// One canvas, one requestAnimationFrame loop, the device pixel ratio capped
// at 2. Under prefers-reduced-motion it draws one still frame. While the tab
// is hidden the loop stops. The only global is window.hatchField, whose
// ripple(x, y) takes viewport pixels, as getBoundingClientRect gives them.
//
// Frame budget: the still grid is drawn once into a second canvas and copied
// in each frame; only the dots that glow, sit under the mouse or under a
// ripple are drawn one by one, so a frame is one copy plus a few dozen dots,
// the pulses and the blocks.
(function () {
  const cv = document.querySelector("canvas.mkt-field");
  if (!cv || typeof cv.getContext !== "function") {
    return;
  }
  const cx = cv.getContext("2d");
  if (!cx) {
    return;
  }
  const base = document.createElement("canvas");
  const bx = base.getContext("2d");

  const S = 24; // grid spacing
  const COLORS = ["#f2c94c", "#ff8c69", "#8ab4f8", "#c39bff", "#7fd18b", "#9ad", "#f5a", "#7fe0c0"];
  const MOUSE = 120; // how far the mouse reaches
  const BAND = 18; // how wide a ripple's ring is
  const MAX_WAVES = 16; // fast typing keeps at most this many rings

  const reduceQ = window.matchMedia("(prefers-reduced-motion: reduce)");
  const darkQ = window.matchMedia("(prefers-color-scheme: dark)");

  let W = 0;
  let H = 0;
  let cols = 0;
  let rows = 0;
  let glow = new Float32Array(0);
  let nodes = [];
  let pulses = [];
  let waves = [];
  const mouse = { x: -999, y: -999 };
  let ink = "#fff"; // the dots' colour
  let strength = 1; // the dots' opacity, muted on a light page
  let raf = 0;
  let last = 0;
  let acc = 0;
  let macc = 0;
  let resizeTimer = 0;
  let still = false; // the still frame for reduced motion is drawn

  function clamp(v, lo, hi) {
    return Math.max(lo, Math.min(hi, v));
  }

  // moving is true when the field animates: motion is allowed and the tab
  // is in view.
  function moving() {
    return !reduceQ.matches && !document.hidden;
  }

  // colours follows the system theme: white dots on the dark page, as in the
  // prototype; on the light page the page's own text colour, a little
  // quieter, so the dots read the same on white.
  function colours() {
    if (darkQ.matches) {
      ink = "#fff";
      strength = 1;
    } else {
      ink = getComputedStyle(document.body).color || "#000";
      strength = 0.8;
    }
  }

  function randCell() {
    return { c: 1 + Math.floor(Math.random() * (cols - 2)), r: 1 + Math.floor(Math.random() * (rows - 2)) };
  }

  // drawBase draws the still grid once, for every frame to copy.
  function drawBase(d) {
    base.width = Math.max(1, Math.round(W * d));
    base.height = Math.max(1, Math.round(H * d));
    bx.setTransform(d, 0, 0, d, 0, 0);
    bx.clearRect(0, 0, W, H);
    bx.fillStyle = ink;
    bx.globalAlpha = 0.13 * strength;
    bx.beginPath();
    for (let r = 0; r < rows; r++) {
      for (let c = 0; c < cols; c++) {
        bx.moveTo(c * S + 0.9, r * S);
        bx.arc(c * S, r * S, 0.9, 0, 6.283);
      }
    }
    bx.fill();
    bx.globalAlpha = 1;
  }

  function size() {
    const d = Math.min(2, window.devicePixelRatio || 1);
    W = cv.clientWidth || window.innerWidth;
    H = cv.clientHeight || window.innerHeight;
    cv.width = Math.max(1, Math.round(W * d));
    cv.height = Math.max(1, Math.round(H * d));
    cx.setTransform(d, 0, 0, d, 0, 0);
    cols = Math.ceil(W / S) + 1;
    rows = Math.ceil(H / S) + 1;
    glow = new Float32Array(cols * rows);
    pulses = [];
    waves = [];
    nodes = [];
    const n = Math.round(Math.min(26, Math.max(12, (W * H) / 60000)));
    for (let i = 0; i < n; i++) {
      const p = randCell();
      nodes.push({ c: p.c, r: p.r, x: p.c * S, y: p.r * S, col: COLORS[i % COLORS.length], lit: 0, a: 1, state: "on" });
    }
    colours();
    drawBase(d);
  }

  // swap replaces a block blue/green: a new one lights up beside the old
  // one, and 650 ms later the old one starts to fade out.
  function swap(old) {
    if (old.out || old.outIn) {
      return;
    }
    const c = clamp(old.c + (Math.random() < 0.5 ? -1 : 1) * (1 + ((Math.random() * 3) | 0)), 1, cols - 2);
    const r = clamp(old.r + (((Math.random() * 3) | 0) - 1), 1, rows - 2);
    const n = { c: c, r: r, x: c * S, y: r * S, col: old.col, lit: 0.8, a: 0, state: "in" };
    nodes.push(n);
    old.successor = n;
    old.outIn = 650;
  }

  // route is the cells from a to b, one leg across and one down, in either
  // order.
  function route(a, b) {
    const path = [];
    let c = a.c;
    let r = a.r;
    function across() {
      while (c !== b.c) {
        c += Math.sign(b.c - c);
        path.push([c, r]);
      }
    }
    function down() {
      while (r !== b.r) {
        r += Math.sign(b.r - r);
        path.push([c, r]);
      }
    }
    if (Math.random() < 0.5) {
      across();
      down();
    } else {
      down();
      across();
    }
    return path;
  }

  function near(a) {
    let best = null;
    let bd = 1e9;
    for (const n of nodes) {
      if (n === a || n.out) {
        continue;
      }
      const d = Math.abs(n.c - a.c) + Math.abs(n.r - a.r) + Math.random() * 12;
      if (d < bd) {
        bd = d;
        best = n;
      }
    }
    return best;
  }

  // spawn sends a pulse from a random block to target, a cell, or to a
  // block near it.
  function spawn(target) {
    const live = nodes.filter(function (n) {
      return !n.out;
    });
    const a = live[(Math.random() * live.length) | 0];
    if (!a) {
      return;
    }
    const b = target || near(a);
    if (!b || a === b) {
      return;
    }
    pulses.push({ path: route(a, b), i: 0, col: a.col, to: b, speed: target ? 1 : 0.5 });
    a.lit = Math.max(a.lit, 0.6);
  }

  // paint moves the field on by dt milliseconds and draws it. A dt of 0
  // draws it as it is: the still frame.
  function paint(dt) {
    const k = dt / 16;
    if (dt > 0) {
      acc += dt;
      macc += dt;
      if (acc > 380) {
        acc = 0;
        if (pulses.length < nodes.length) {
          spawn(null);
        }
      }
      if (macc > 1500) {
        macc = 0;
        const live = nodes.filter(function (n) {
          return !n.out && !n.outIn && n.state !== "in";
        });
        if (live.length) {
          swap(live[(Math.random() * live.length) | 0]);
        }
      }
    }
    cx.clearRect(0, 0, W, H);
    cx.globalAlpha = 1;
    cx.drawImage(base, 0, 0, W, H);

    const reach = Math.max(W, H) * 0.9;
    for (const w of waves) {
      w.r += dt * 0.5;
    }
    waves = waves.filter(function (w) {
      return w.r < reach;
    });

    for (const p of pulses) {
      p.i += p.speed * k;
      const at = Math.floor(p.i);
      for (let j = Math.max(0, at - 1); j <= Math.min(at, p.path.length - 1); j++) {
        const c = p.path[j][0];
        const r = p.path[j][1];
        if (c >= 0 && r >= 0 && c < cols && r < rows) {
          glow[r * cols + c] = 1;
        }
      }
      if (at >= p.path.length) {
        p.done = true;
        if (p.to.lit !== undefined) {
          p.to.lit = 1;
        }
      }
    }
    pulses = pulses.filter(function (p) {
      return !p.done;
    });

    // The dots: the still grid is already there; a dot that glows, or sits
    // under the mouse or a ripple, is cleared and drawn again.
    const decay = Math.pow(0.94, k);
    cx.fillStyle = ink;
    for (let r = 0; r < rows; r++) {
      for (let c = 0; c < cols; c++) {
        const x = c * S;
        const y = r * S;
        const idx = r * cols + c;
        const g = glow[idx];
        if (g) {
          const ng = g * decay;
          glow[idx] = ng < 0.004 ? 0 : ng;
        }
        const dx = x - mouse.x;
        const dy = y - mouse.y;
        let dm = Infinity;
        let m = 0;
        if (dx < MOUSE && dx > -MOUSE && dy < MOUSE && dy > -MOUSE) {
          dm = Math.hypot(dx, dy);
          if (dm < MOUSE) {
            m = 1 - dm / MOUSE;
          }
        }
        for (const w of waves) {
          const d = Math.abs(Math.hypot(x - w.x, y - w.y) - w.r);
          if (d < BAND) {
            m = Math.max(m, (1 - d / BAND) * Math.max(0, 1 - w.r / 900));
          }
        }
        if (g < 0.004 && m === 0) {
          continue;
        }
        const a = 0.13 + g * 0.6 + m * 0.4;
        const rad = 0.9 + g * 1.2 + m * 1.1;
        const off = m * 3;
        const pushed = dm < MOUSE && dm > 0;
        const ox = pushed ? (dx / dm) * off : 0;
        const oy = pushed ? (dy / dm) * off : 0;
        cx.clearRect(x - 2, y - 2, 4, 4);
        cx.globalAlpha = Math.min(1, a) * strength;
        cx.beginPath();
        cx.arc(x + ox, y + oy, rad, 0, 6.283);
        cx.fill();
      }
    }
    cx.globalAlpha = 1;

    for (const p of pulses) {
      const at = Math.min(p.path.length - 1, Math.floor(p.i));
      if (at < 0) {
        continue;
      }
      const c = p.path[at][0];
      const r = p.path[at][1];
      cx.fillStyle = p.col;
      cx.shadowColor = p.col;
      cx.shadowBlur = 12;
      cx.beginPath();
      cx.arc(c * S, r * S, 2.6, 0, 6.283);
      cx.fill();
      cx.shadowBlur = 0;
    }

    const fade = Math.pow(0.96, k);
    for (const n of nodes) {
      if (n.state === "in") {
        n.a = Math.min(1, n.a + dt / 700);
        if (n.a >= 1) {
          n.state = "on";
        }
      }
      if (n.outIn) {
        n.outIn -= dt;
        if (n.outIn <= 0) {
          n.outIn = 0;
          n.out = true;
        }
      }
      if (n.out) {
        n.a -= dt / 700;
        if (n.a <= 0) {
          n.dead = true;
        }
      }
      n.lit *= fade;
      cx.globalAlpha = Math.max(0, n.a) * (0.4 + n.lit * 0.6);
      cx.fillStyle = n.col;
      if (n.lit > 0.05) {
        cx.shadowColor = n.col;
        cx.shadowBlur = 18 * n.lit;
      }
      cx.beginPath();
      if (typeof cx.roundRect === "function") {
        cx.roundRect(n.x - 5, n.y - 5, 10, 10, 3);
      } else {
        cx.rect(n.x - 5, n.y - 5, 10, 10);
      }
      cx.fill();
      cx.shadowBlur = 0;
      cx.globalAlpha = 1;
    }
    for (const p of pulses) {
      if (p.to.dead && p.to.successor) {
        p.to = p.to.successor;
      }
    }
    nodes = nodes.filter(function (n) {
      return !n.dead;
    });
  }

  function frame(t) {
    raf = 0;
    const dt = Math.min(50, t - last || 16);
    last = t;
    paint(dt);
    if (moving()) {
      raf = window.requestAnimationFrame(frame);
    }
  }

  // update starts or stops the loop to match the tab and the motion
  // setting. Without motion it draws one still frame.
  function update() {
    if (moving()) {
      still = false;
      if (!raf) {
        last = 0;
        raf = window.requestAnimationFrame(frame);
      }
      return;
    }
    if (raf) {
      window.cancelAnimationFrame(raf);
      raf = 0;
    }
    if (reduceQ.matches && !still) {
      size();
      paint(0);
      still = true;
    }
  }

  function onScroll() {
    document.body.classList.toggle("mkt-scrolled", window.scrollY > 4);
  }

  window.addEventListener("resize", function () {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(function () {
      size();
      if (!moving()) {
        paint(0);
      }
    }, 150);
  });
  window.addEventListener("scroll", onScroll, { passive: true });
  window.addEventListener(
    "mousemove",
    function (e) {
      mouse.x = e.clientX;
      mouse.y = e.clientY;
    },
    { passive: true }
  );
  document.addEventListener("mouseleave", function () {
    mouse.x = -999;
    mouse.y = -999;
  });
  document.addEventListener("visibilitychange", update);
  reduceQ.addEventListener("change", update);
  darkQ.addEventListener("change", function () {
    size();
    if (!moving()) {
      paint(0);
    }
  });

  window.hatchField = Object.freeze({
    // ripple sends a ring out from (x, y), in viewport pixels, and three
    // pulses towards it. It does nothing while the field stands still.
    ripple: function (x, y) {
      x = Number(x);
      y = Number(y);
      if (!moving() || !isFinite(x) || !isFinite(y)) {
        return;
      }
      waves.push({ x: x, y: y, r: 0 });
      if (waves.length > MAX_WAVES) {
        waves.shift();
      }
      // Capped like the pulses that start on their own, with room for a
      // ripple's three on top, so fast typing cannot pile them up.
      const t = { c: Math.round(x / S), r: Math.round(y / S) };
      for (let i = 0; i < 3 && pulses.length < nodes.length + 3; i++) {
        spawn(t);
      }
    },
  });

  document.body.classList.add("mkt-field-on");
  onScroll();
  size();
  if (moving()) {
    update();
  } else {
    paint(0);
    still = reduceQ.matches;
  }
})();
