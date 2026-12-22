/*! Stipple background v1.3.0 — dot grid with drifting noise, cursor spotlight, stroking and ripples.
 *  Part of the Stipple design system. No dependencies, no inline script needed (CSP-safe: load as a file).
 *
 *  Usage:
 *    <canvas id="stipple-bg" aria-hidden="true"></canvas>   ← first child of <body>
 *    <script src="stipple-bg.js" defer></script>            ← auto-initialises on that canvas
 *  Mark empty containers that should count as "bare background" with the attribute data-bg.
 *  Optional: <canvas id="stipple-bg" data-manual> and call Stipple.init(canvas, { ...overrides }) yourself.
 *
 *  Rules this file implements (see DESIGN.md §6–§8):
 *   - dots never leave the grid; only brightness and size change
 *   - hover = dim spotlight; press = bright spotlight; press-and-drag strokes the noise (lag + momentum)
 *   - touch/pen: a drag scrolls the page; press-and-hold (touchHold ms) on bare background, then drag, strokes
 *   - only bare background reacts (the canvas, or an element that itself has data-bg — not its children)
 *   - colours come from CSS custom properties --dot-rgb / --dot-gain / --dot-base and follow the system theme
 *   - frame pacing: ≤30 fps active, ~12 fps idle, ~4 fps unfocused, 0 when hidden; batched drawing
 *   - prefers-reduced-motion: one static frame, nothing moves
 */
(() => {
  "use strict";

  // Tuned values. Change them in one place per product via Stipple.init(canvas, overrides), not by forking this file.
  const DEFAULTS = {
    gap: 20,             // grid spacing (px)
    base: 0.9,           // dot radius at rest (px)
    baseAlpha: 0.13,     // resting brightness – keep low ("very dark")
    vignette: 0.85,      // how much dots fade toward the edges (0 = none)
    // cursor spotlight
    hoverRadius: 150,    // px
    hoverAlpha: 0.3,     // brightness while hovering
    hoverGrow: 0.45,     // dot growth while hovering
    pressAlpha: 0.75,    // brightness while pressed
    pressGrow: 1.1,      // dot growth while pressed
    pressEase: 0.12,     // how fast it brightens / dims on press / release
    // stroking the noise (press-and-drag only)
    stirRadius: 170,     // px
    follow: 0.07,        // how slowly the invisible "hand" trails the pointer (lower = more lag)
    stir: 0.22,          // push per stroke
    flow: 0.94,          // momentum after a stroke (higher = keeps gliding)
    stirMax: 260,        // cap on the smear (px)
    // touch and pen: a drag scrolls the page; only press-and-hold on bare background strokes
    touchHold: 300,      // ms a finger must rest before it strokes the dots
    touchSlop: 10,       // px a finger may drift during the hold; more is a scroll
    heat: 0.09,          // how much stroking coaxes patches to appear
    heatIn: 0.035,       // how slowly that glow fades in
    relax: 0.99,         // settle back to normal per frame (higher = lingers)
    // drifting noise patches
    noise: true,
    noiseScale: 0.0014,  // smaller = bigger patches
    noiseSpeed: 0.03,
    noiseThreshold: 0.1, // only the brightest part of the noise lights dots (−1…1)
    noiseAlpha: 0.42,
    noiseGrow: 0.55,
    // ripples: a faint, wide, slow bloom from clicked controls – meant to be barely noticed
    rippleSelector: 'button, a[href], [role="button"], [data-ripple]',
    rippleSpeed: 4.5,    // px per frame at 60 fps (≈ 270 px/s; was 9)
    rippleLife: 0.02,    // life lost per frame – gone after ≈ 0.8 s (was 0.012 ≈ 1.4 s)
    rippleWidth: 90,     // width of the soft ring in px (was 26)
    rippleAlpha: 0.2,    // brightness added at the ring's centre line (was 0.55)
    rippleGrow: 0.3,     // dot growth at the ring's centre line (was 0.8)
    ripplePush: 0.06,    // outward nudge given to the noise (was 0.25)
    // performance
    maxFps: 30,          // hard cap while active, also on 120 Hz displays
    idleFps: 12,         // only the slow drift is running
    blurFps: 4,          // window not focused
    maxDpr: 2,
    levels: 48,          // brightness buckets for batched drawing
    rgb: "235,236,240"   // fallback if --dot-rgb is not set
  };

  // Compact 2D simplex noise (after Stefan Gustavson, public domain). Returns −1…1.
  function makeSimplex() {
    const g = [[1,1],[-1,1],[1,-1],[-1,-1],[1,0],[-1,0],[0,1],[0,-1]];
    const p = new Uint8Array(512), perm = [...Array(256).keys()];
    for (let i = 255; i > 0; i--) { const j = (Math.random() * (i + 1)) | 0; [perm[i], perm[j]] = [perm[j], perm[i]]; }
    for (let i = 0; i < 512; i++) p[i] = perm[i & 255];
    const F = 0.5 * (Math.sqrt(3) - 1), G = (3 - Math.sqrt(3)) / 6;
    return (x, y) => {
      const s = (x + y) * F, i = Math.floor(x + s), j = Math.floor(y + s), t = (i + j) * G;
      const x0 = x - (i - t), y0 = y - (j - t), i1 = x0 > y0 ? 1 : 0, j1 = 1 - i1;
      const x1 = x0 - i1 + G, y1 = y0 - j1 + G, x2 = x0 - 1 + 2 * G, y2 = y0 - 1 + 2 * G;
      const ii = i & 255, jj = j & 255;
      let n = 0, q;
      if ((q = 0.5 - x0 * x0 - y0 * y0) > 0) { const v = g[p[ii + p[jj]] & 7]; n += q * q * q * q * (v[0] * x0 + v[1] * y0); }
      if ((q = 0.5 - x1 * x1 - y1 * y1) > 0) { const v = g[p[ii + i1 + p[jj + j1]] & 7]; n += q * q * q * q * (v[0] * x1 + v[1] * y1); }
      if ((q = 0.5 - x2 * x2 - y2 * y2) > 0) { const v = g[p[ii + 1 + p[jj + 1]] & 7]; n += q * q * q * q * (v[0] * x2 + v[1] * y2); }
      return 70 * n;
    };
  }
  const smooth = (e0, e1, x) => { x = Math.min(Math.max((x - e0) / (e1 - e0), 0), 1); return x * x * (3 - 2 * x); };

  let instance = null;

  function init(cv, overrides) {
    if (instance) instance.destroy();
    const C = Object.assign({}, DEFAULTS, overrides || {});
    const ctx = cv.getContext("2d");
    const simplex = makeSimplex();
    // two layers drifting in different directions → patches that move AND change shape
    const field = (x, y, t) => {
      const s = C.noiseScale, v = t * C.noiseSpeed;
      return 0.65 * simplex(x * s + v, y * s + v * 0.6) + 0.35 * simplex(x * s * 1.9 - v * 1.3, y * s * 1.9 + v * 0.4 + 40);
    };
    const reduce = matchMedia("(prefers-reduced-motion: reduce)").matches;
    const minGap = 1000 / C.maxFps - 1.5;          // tolerance so 60 Hz frames land on every 2nd frame

    // theme: colour + brightness from CSS tokens (re-read when the system theme changes)
    let rgb = C.rgb, gain = 1, baseGain = 1;
    const readTheme = () => {
      const cs = getComputedStyle(document.documentElement);
      rgb = (cs.getPropertyValue("--dot-rgb") || "").trim() || C.rgb;
      gain = parseFloat(cs.getPropertyValue("--dot-gain")) || 1;
      baseGain = parseFloat(cs.getPropertyValue("--dot-base")) || 1;
    };
    readTheme();

    let W, H, cols, rows, mx = -9999, my = -9999, ease = 0, ripples = [], t0 = performance.now(), raf = 0, idleTimer = 0;
    let last = performance.now(), busy = 0;
    let warpX, warpY, flowX, flowY, heat, heatT, vigs;          // per-dot state
    let hx = -9999, hy = -9999, phx = -9999, phy = -9999;        // the lagging "hand" that does the stroking
    let press = 0, down = false, alive = true;

    let sizeKey = "";
    function resize() {
      // Size from the canvas's own CSS box (real visible size, also with iOS toolbars). This can change after start-up:
      // on a cold cache some browsers (notably Safari) run this script before stipple.css applies, when the canvas
      // still has the default 300×150 size – hence the ResizeObserver below, not just the window resize event.
      readTheme();                                    // a late stylesheet also means the theme tokens were missing
      const dpr = Math.min(devicePixelRatio || 1, C.maxDpr);
      const w = cv.clientWidth || innerWidth, h = cv.clientHeight || innerHeight;
      const key = w + "x" + h + "@" + dpr;
      if (key === sizeKey) { if (reduce) draw(performance.now(), 1, 0, 0); return; }   // same size: keep stroke state
      sizeKey = key; W = w; H = h;
      cv.width = Math.round(W * dpr); cv.height = Math.round(H * dpr);
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      cols = Math.ceil(W / C.gap) + 1; rows = Math.ceil(H / C.gap) + 1;
      const n = cols * rows;
      warpX = new Float32Array(n); warpY = new Float32Array(n); flowX = new Float32Array(n); flowY = new Float32Array(n);
      heat = new Float32Array(n); heatT = new Float32Array(n); vigs = new Float32Array(n);
      // vignette once per size, not every frame
      const ox = (W % C.gap) / 2, oy = (H % C.gap) / 2, cx = W / 2, cy = H / 2, maxD = Math.hypot(cx, cy);
      for (let i = 0; i < cols; i++) for (let j = 0; j < rows; j++)
        vigs[i * rows + j] = 1 - Math.pow(Math.hypot(ox + i * C.gap - cx, oy + j * C.gap - cy) / maxD, 1.6) * C.vignette;
      if (reduce) draw(performance.now(), 1, 0, 0);
    }

    // s = frame-time scale (1 at 60 fps); hvx/hvy = movement of the lagging hand this frame
    function draw(now, s, hvx, hvy) {
      const speed = Math.hypot(hvx, hvy), speedK = Math.min(speed / 10, 1);
      const relax = Math.pow(C.relax, s), flow = Math.pow(C.flow, s), heatIn = 1 - Math.pow(1 - C.heatIn, s);
      const spotA = C.hoverAlpha + (C.pressAlpha - C.hoverAlpha) * press;
      const spotR = C.hoverGrow + (C.pressGrow - C.hoverGrow) * press;
      const t = (now - t0) / 1000;
      ctx.clearRect(0, 0, W, H);
      const ox = (W % C.gap) / 2, oy = (H % C.gap) / 2;
      const paths = new Array(C.levels + 1);     // one path per brightness level instead of one fill per dot
      let moving = 0;
      for (let i = 0; i < cols; i++) {
        for (let j = 0; j < rows; j++) {
          const x = ox + i * C.gap, y = oy + j * C.gap, idx = i * rows + j, vig = vigs[idx];
          let a = C.baseAlpha * baseGain * vig, r = C.base;
          if (!reduce) {
            // stroke: only while pressed; the hand nudges the noise's momentum, not its position
            const hd = Math.hypot(x - hx, y - hy);
            if (press > 0.01 && speed > 0.2 && hd < C.stirRadius) {
              const f = Math.pow(1 - hd / C.stirRadius, 2) * press;
              flowX[idx] += hvx * C.stir * f * s;
              flowY[idx] += hvy * C.stir * f * s;
              heatT[idx] = Math.min(heatT[idx] + C.heat * f * speedK * s, 0.5);
            }
            // ripples: brighten the ring, push the noise outward softly
            for (const rp of ripples) {
              const rx = x - rp.x, ry = y - rp.y, rd = Math.hypot(rx, ry), ring = Math.abs(rd - rp.r);
              if (ring < C.rippleWidth) {
                // cosine falloff across the ring: no hard edges
                const k = (0.5 + 0.5 * Math.cos(Math.PI * ring / C.rippleWidth)) * rp.life;
                a += C.rippleAlpha * k; r += C.rippleGrow * k;
                if (rd > 0.01) { flowX[idx] += rx / rd * C.ripplePush * k; flowY[idx] += ry / rd * C.ripplePush * k; }
              }
            }
            // momentum carries on after the stroke, then everything settles back
            warpX[idx] = (warpX[idx] + flowX[idx] * s) * relax;
            warpY[idx] = (warpY[idx] + flowY[idx] * s) * relax;
            flowX[idx] *= flow; flowY[idx] *= flow;
            const wd = Math.hypot(warpX[idx], warpY[idx]);
            if (wd > C.stirMax) { warpX[idx] *= C.stirMax / wd; warpY[idx] *= C.stirMax / wd; }
            heat[idx] += (heatT[idx] - heat[idx]) * heatIn;   // glow eases in behind the stroke
            heatT[idx] *= relax;
            moving += Math.abs(flowX[idx]) + Math.abs(flowY[idx]) + heatT[idx];
          }
          if (C.noise) {
            // sample the noise "upstream" of the stroke → patches look combed along
            const n = field(x - warpX[idx], y - warpY[idx], reduce ? 0 : t) + heat[idx];
            const k = smooth(C.noiseThreshold, 0.85, n) * vig;
            a += C.noiseAlpha * k; r += C.noiseGrow * k;
          }
          const d = Math.hypot(x - mx, y - my);
          if (d < C.hoverRadius) {
            const k = Math.pow(1 - d / C.hoverRadius, 2) * ease;
            a += spotA * k; r += spotR * k;
          }
          a *= gain;
          if (a < 0.01) continue;
          const lv = Math.min(C.levels, Math.round(Math.min(a, 1) * C.levels));
          if (!lv) continue;
          const pth = paths[lv] || (paths[lv] = new Path2D());
          pth.moveTo(x + r, y); pth.arc(x, y, r, 0, 6.2832);
        }
      }
      for (let lv = 1; lv <= C.levels; lv++) {
        if (!paths[lv]) continue;
        ctx.fillStyle = `rgba(${rgb},${lv / C.levels})`;
        ctx.fill(paths[lv]);
      }
      busy = moving + ripples.length;
    }

    function loop(now) {
      if (!alive) return;
      if (now - last < minGap) { raf = requestAnimationFrame(loop); return; }   // frame cap
      const s = Math.min(Math.max((now - last) / 16.667, 0.25), 16); last = now;
      ease += ((mx > -999 ? 1 : 0) - ease) * 0.08 * s;
      press += ((down ? 1 : 0) - press) * C.pressEase * s;
      ripples = ripples.filter(rp => (rp.r += C.rippleSpeed * s, rp.life -= C.rippleLife * s, rp.life > 0));
      let hvx = 0, hvy = 0;
      if (mx > -999) {
        if (hx < -999) { hx = mx; hy = my; }
        const k = 1 - Math.pow(1 - C.follow, s);
        hx += (mx - hx) * k; hy += (my - hy) * k;
        if (phx > -999) { hvx = (hx - phx) / s; hvy = (hy - phy) / s; }
        phx = hx; phy = hy;
      } else { hx = hy = phx = phy = -9999; }
      draw(now, s, hvx, hvy);
      // pace by activity: full cap only while something moves; the slow drift looks identical at ~12 fps
      const active = ease > 0.01 || press > 0.01 || busy > 0.5;
      // the timer is followed by one more display frame (~16.7 ms), so subtract it to land on the target rate
      const wait = active ? 0 : Math.max(1, 1000 / (document.hasFocus() ? C.idleFps : C.blurFps) - 16.7);
      if (wait) { clearTimeout(idleTimer); idleTimer = setTimeout(() => { idleTimer = 0; raf = requestAnimationFrame(loop); }, wait); }
      else raf = requestAnimationFrame(loop);
    }
    // leave the slow pace at once when the user comes back
    const wake = () => {
      if (reduce || !alive || document.hidden) return;
      if (idleTimer) { clearTimeout(idleTimer); idleTimer = 0; cancelAnimationFrame(raf); raf = requestAnimationFrame(loop); }
    };

    // bare background = the canvas itself, or an element that itself carries data-bg (not its children)
    const isBg = (t) => t === cv || (t instanceof Element && t.hasAttribute("data-bg"));

    const on = [];
    const listen = (target, type, fn, opts) => { target.addEventListener(type, fn, opts); on.push([target, type, fn, opts]); };

    listen(window, "resize", resize);
    if (window.visualViewport) listen(visualViewport, "resize", resize);
    listen(window, "load", resize);                   // all stylesheets are in by now
    // redraw whenever the canvas's CSS size changes for any reason (late CSS, fonts, layout)
    let ro = null;
    if (window.ResizeObserver) { ro = new ResizeObserver(() => resize()); ro.observe(cv); }
    // Mouse: hover = dim spotlight, held = bright + strokes.
    // Touch/pen: a drag scrolls as on any page. Only a finger resting on bare background for touchHold ms becomes a
    // press: from then on it strokes, and the page doesn't scroll until it lifts. A quick tap does nothing.
    let hold = null;      // { id, x, y, timer } while a touch on bare background waits to become a press
    let touchDown = false;  // the current press came from touch/pen (blocks scrolling while it lasts)
    const cancelHold = () => { if (hold) { clearTimeout(hold.timer); hold = null; } };
    listen(window, "pointermove", e => {
      if (e.pointerType !== "mouse" && !down) {       // touch without a press: never a spotlight, maybe a scroll
        if (hold && e.pointerId === hold.id) {
          if (Math.hypot(e.clientX - hold.x0, e.clientY - hold.y0) > C.touchSlop) cancelHold();
          else { hold.x = e.clientX; hold.y = e.clientY; }
        }
        return;
      }
      if (down || isBg(e.target)) { if (mx < -999) wake(); mx = e.clientX; my = e.clientY; }
      else { mx = my = -9999; }                     // over a panel/card the spotlight fades out
    });
    listen(window, "pointerdown", e => {
      cancelHold();
      if (!isBg(e.target)) return;                  // presses inside the UI never stroke
      if (e.pointerType === "mouse") { mx = e.clientX; my = e.clientY; down = true; wake(); return; }
      if (down) return;                             // a second finger during a stroke: ignore it
      hx = hy = phx = phy = -9999;                  // new touch: no glide from the last spot
      const id = e.pointerId, x = e.clientX, y = e.clientY;
      hold = { id, x, y, x0: x, y0: y, timer: setTimeout(() => {
        if (!hold || hold.id !== id) return;
        mx = hold.x; my = hold.y; hold = null;
        down = true; touchDown = true;
        wake();
      }, C.touchHold) };
    });
    // once a touch press has started, its drag is for the dots: keep the page from scrolling (non-passive on purpose)
    listen(window, "touchmove", e => { if (touchDown && e.cancelable) e.preventDefault(); }, { passive: false });
    // a long press can open the context menu on Android; not while the finger is stroking
    listen(window, "contextmenu", e => { if (touchDown || hold) e.preventDefault(); });
    // a press on bare background is for the dots: no text selection, but still blur a focused field like a click would
    listen(window, "mousedown", e => {
      if (e.button !== 0 || !isBg(e.target)) return;
      e.preventDefault();
      const a = document.activeElement;
      if (a && a !== document.body && typeof a.blur === "function") a.blur();
      const sel = getSelection();
      if (sel && !sel.isCollapsed) sel.removeAllRanges();
    });
    const release = e => {
      cancelHold();
      down = false; touchDown = false;
      if (e && e.pointerType !== "mouse") { mx = my = -9999; }
    };
    listen(window, "pointerup", release);
    listen(window, "pointercancel", release);        // also fires when the browser takes a touch over for scrolling
    listen(document, "pointerleave", () => { cancelHold(); mx = my = -9999; down = false; touchDown = false; });
    listen(window, "blur", () => { cancelHold(); down = false; touchDown = false; });
    listen(document, "visibilitychange", () => {
      if (reduce) return;
      if (document.hidden) { cancelAnimationFrame(raf); clearTimeout(idleTimer); idleTimer = 0; }
      else { last = performance.now(); cancelAnimationFrame(raf); raf = requestAnimationFrame(loop); }
    });
    const mq = matchMedia("(prefers-color-scheme: light)");
    const onTheme = () => { readTheme(); if (reduce) draw(performance.now(), 1, 0, 0); };
    mq.addEventListener("change", onTheme);
    // ripples from controls, delegated (works for UI that is created later). Never blocks the click.
    listen(document, "click", e => {
      const el = e.target instanceof Element && C.rippleSelector && e.target.closest(C.rippleSelector);
      if (!el) return;
      const r = el.getBoundingClientRect();
      ripple(r.left + r.width / 2, r.top + r.height / 2);
    });

    function ripple(x, y) { if (!reduce && alive) { ripples.push({ x, y, r: 0, life: 1 }); wake(); } }

    function destroy() {
      alive = false;
      cancelAnimationFrame(raf); clearTimeout(idleTimer); cancelHold();
      on.forEach(([t, type, fn, opts]) => t.removeEventListener(type, fn, opts));
      mq.removeEventListener("change", onTheme);
      if (ro) ro.disconnect();
      ctx.clearRect(0, 0, cv.width, cv.height);
      if (instance === api) instance = null;
    }

    // ?bgstats in the URL: Stipple.bench() returns drawing cost without the browser's frame pacing
    function bench(n = 60) {
      const t = performance.now();
      for (let i = 0; i < n; i++) draw(t + i * 16.7, 1, 0, 0);
      return { msPerFrame: +((performance.now() - t) / n).toFixed(2), dots: cols * rows, canvas: cv.width + "×" + cv.height };
    }

    resize();
    if (!reduce) raf = requestAnimationFrame(loop);
    const api = { ripple, destroy, bench, config: C };
    instance = api;
    return api;
  }

  window.Stipple = {
    init,
    ripple: (x, y) => instance && instance.ripple(x, y),
    bench: (n) => instance && instance.bench(n),
    defaults: Object.freeze(Object.assign({}, DEFAULTS))
  };

  const auto = () => {
    const cv = document.getElementById("stipple-bg");
    if (cv && !cv.hasAttribute("data-manual")) init(cv);
  };
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", auto);
  else auto();
})();
