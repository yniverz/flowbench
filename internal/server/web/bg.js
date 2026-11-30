"use strict";
/* ---------- Dot grid ----------
   Static base = NetBird Control Center's grid (20px gap, 1px dots),
   plus a drifting noise field that lights up patches, a cursor spotlight,
   cursor "stirring" that smears the noise and slowly relaxes,
   and a ripple fired from clicks on the buttons. Dots never leave the grid.

   Same tuned script as the SSO login page, with three flowbench changes (marked "flowbench:"):
   1. dot colour/brightness come from the CSS tokens --dot-rgb / --dot-gain (dark + light theme),
   2. the cursor only counts on bare background (the canvas or an element marked data-bg) – working inside
      panels, cards and dialogs never strokes the noise,
   3. ripples are wired by delegation, because the UI is built dynamically. */
(() => {
  const C = {
    gap: 20,            // NetBird Control Center uses 20
    base: 0.9,          // dot radius at rest (px)
    baseAlpha: 0.13,    // resting brightness – keep low for "very dark"
    hoverRadius: 150,   // cursor influence (px)
    hoverAlpha: 0.3,    // spotlight brightness while just hovering
    hoverGrow: 0.45,    // spotlight dot growth while just hovering
    pressAlpha: 0.75,   // spotlight brightness while the mouse button is held
    pressGrow: 1.1,     // spotlight dot growth while the mouse button is held
    pressEase: 0.12,    // how quickly it brightens / dims on press / release
    // Click-and-drag strokes the noise (hovering alone does not): dots never move, but the patches are smoothed
    // along your path – with lag and momentum, like fur – then settle back
    stirRadius: 170,    // how wide the stroked area is (px)
    follow: 0.07,       // how slowly the "hand" trails the real cursor (lower = more lag)
    stir: 0.22,         // how much each stroke pushes the noise
    flow: 0.94,         // momentum of the noise after a stroke (higher = keeps gliding)
    stirMax: 260,       // cap on the smear (px)
    heat: 0.09,         // how much stroking coaxes patches to appear (keep small)
    heatIn: 0.035,      // how slowly that glow fades in (lower = more delay)
    relax: 0.99,        // per-frame settle back to normal (higher = lingers longer)
    // Noise field: soft patches of dots that light up and drift across the grid
    noise: true,        // false = turn the patches off
    noiseScale: 0.0014, // size of the patches (smaller = bigger patches)
    noiseSpeed: 0.03,   // how fast patches drift and morph
    noiseThreshold: 0.1, // only the brightest part of the noise lights dots (−1…1)
    noiseAlpha: 0.42,   // brightness added inside a patch
    noiseGrow: 0.55,    // radius added inside a patch
    rgb: '235,236,240'
  };

  // flowbench: colour + brightness from the theme tokens, re-read when the system theme changes
  // --dot-base scales only the resting dots (light mode needs more, dark dots on white read fainter)
  let gain = 1, baseGain = 1;
  const readTheme = () => {
    const cs = getComputedStyle(document.documentElement);
    C.rgb = (cs.getPropertyValue('--dot-rgb') || C.rgb).trim() || C.rgb;
    gain = parseFloat(cs.getPropertyValue('--dot-gain')) || 1;
    baseGain = parseFloat(cs.getPropertyValue('--dot-base')) || 1;
  };
  readTheme();

  /* Compact 2D simplex noise (after Stefan Gustavson, public domain). Returns −1…1. */
  const simplex = (() => {
    const g = [[1,1],[-1,1],[1,-1],[-1,-1],[1,0],[-1,0],[0,1],[0,-1]];
    const p = new Uint8Array(512), perm = [...Array(256).keys()];
    for (let i = 255; i > 0; i--){ const j = (Math.random()*(i+1))|0; [perm[i],perm[j]] = [perm[j],perm[i]]; }
    for (let i = 0; i < 512; i++) p[i] = perm[i & 255];
    const F = 0.5*(Math.sqrt(3)-1), G = (3-Math.sqrt(3))/6;
    return (x, y) => {
      const s = (x+y)*F, i = Math.floor(x+s), j = Math.floor(y+s), t = (i+j)*G;
      const x0 = x-(i-t), y0 = y-(j-t), i1 = x0>y0?1:0, j1 = 1-i1;
      const x1 = x0-i1+G, y1 = y0-j1+G, x2 = x0-1+2*G, y2 = y0-1+2*G;
      const ii = i&255, jj = j&255;
      let n = 0, q;
      if ((q = 0.5-x0*x0-y0*y0) > 0){ const v = g[p[ii+p[jj]]&7]; n += q*q*q*q*(v[0]*x0+v[1]*y0); }
      if ((q = 0.5-x1*x1-y1*y1) > 0){ const v = g[p[ii+i1+p[jj+j1]]&7]; n += q*q*q*q*(v[0]*x1+v[1]*y1); }
      if ((q = 0.5-x2*x2-y2*y2) > 0){ const v = g[p[ii+1+p[jj+1]]&7]; n += q*q*q*q*(v[0]*x2+v[1]*y2); }
      return 70*n;
    };
  })();
  // Two layers drifting in different directions → patches that move AND change shape
  const field = (x, y, t) => {
    const s = C.noiseScale, v = t*C.noiseSpeed;
    return 0.65*simplex(x*s + v, y*s + v*0.6) + 0.35*simplex(x*s*1.9 - v*1.3, y*s*1.9 + v*0.4 + 40);
  };
  const smooth = (e0, e1, x) => { x = Math.min(Math.max((x-e0)/(e1-e0),0),1); return x*x*(3-2*x); };
  const reduce = matchMedia('(prefers-reduced-motion: reduce)').matches;
  const cv = document.getElementById('dots'), ctx = cv.getContext('2d');
  let W, H, dpr, cols, rows, mx = -9999, my = -9999, ease = 0, ripples = [], t0 = performance.now(), raf;
  let last = performance.now();
  let warpX, warpY, flowX, flowY, heat, heatT;   // per-dot noise disturbance + its momentum
  let vigs;                                      // flowbench: per-dot vignette, computed once per size
  let busy = 0;                                  // flowbench: how much stroke/ripple motion the last frame had
  const LEVELS = 48;                             // flowbench: dots are drawn in batches of equal brightness
  let hx = -9999, hy = -9999, phx = -9999, phy = -9999;  // lagging "hand" that does the stroking
  let press = 0, down = false;

  function resize(){
    dpr = Math.min(devicePixelRatio || 1, 2);
    W = cv.clientWidth || innerWidth; H = cv.clientHeight || innerHeight;  // real visible size (iOS toolbars)
    cv.width = W * dpr; cv.height = H * dpr;
    ctx.setTransform(dpr,0,0,dpr,0,0);
    cols = Math.ceil(W / C.gap) + 1; rows = Math.ceil(H / C.gap) + 1;
    const n = cols * rows;
    warpX = new Float32Array(n); warpY = new Float32Array(n); flowX = new Float32Array(n); flowY = new Float32Array(n);
    heat = new Float32Array(n); heatT = new Float32Array(n);
    vigs = new Float32Array(n);
    const ox = (W % C.gap) / 2, oy = (H % C.gap) / 2, cx = W/2, cy = H/2, maxD = Math.hypot(cx, cy);
    for (let i = 0; i < cols; i++) for (let j = 0; j < rows; j++)
      vigs[i * rows + j] = 1 - Math.pow(Math.hypot(ox + i*C.gap - cx, oy + j*C.gap - cy)/maxD, 1.6) * 0.85;
    if (reduce) draw(performance.now(), 1, 0, 0);
  }

  // s = frame-time scale (1 at 60fps); hvx/hvy = movement of the lagging "hand" this frame
  function draw(now, s, hvx, hvy){
    const speed = Math.hypot(hvx, hvy), speedK = Math.min(speed / 10, 1);
    const relax = Math.pow(C.relax, s), flow = Math.pow(C.flow, s), heatIn = 1 - Math.pow(1 - C.heatIn, s);
    const spotA = C.hoverAlpha + (C.pressAlpha - C.hoverAlpha) * press;
    const spotR = C.hoverGrow + (C.pressGrow - C.hoverGrow) * press;
    const t = (now - t0) / 1000;
    ctx.clearRect(0,0,W,H);
    const ox = (W % C.gap) / 2, oy = (H % C.gap) / 2;
    const paths = new Array(LEVELS + 1); // flowbench: one path per brightness level instead of one fill per dot
    let moving = 0;
    for (let i = 0; i < cols; i++){
      for (let j = 0; j < rows; j++){
        const x = ox + i*C.gap, y = oy + j*C.gap;
        const idx = i * rows + j;
        // vignette: dots fade toward the edges
        const vig = vigs[idx];
        let a = C.baseAlpha * baseGain * vig, r = C.base;
        if (!reduce){
          // stroke: the lagging hand nudges the noise's momentum, not its position directly
          const hd = Math.hypot(x - hx, y - hy);
          // only while the mouse button is held (press eases 0→1, so it starts softly)
          if (press > 0.01 && speed > 0.2 && hd < C.stirRadius){
            const f = Math.pow(1 - hd / C.stirRadius, 2) * press;
            flowX[idx] += hvx * C.stir * f * s;
            flowY[idx] += hvy * C.stir * f * s;
            heatT[idx] = Math.min(heatT[idx] + C.heat * f * speedK * s, 0.5);
          }
          // clicks send a soft push outward through the noise
          for (const rp of ripples){
            const rx = x - rp.x, ry = y - rp.y, rd = Math.hypot(rx, ry), ring = Math.abs(rd - rp.r);
            if (ring < 26){
              const k = (1 - ring/26) * rp.life; a += 0.55*k; r += 0.8*k;
              if (rd > 0.01){ flowX[idx] += rx/rd * 0.25 * k; flowY[idx] += ry/rd * 0.25 * k; }
            }
          }
          // momentum carries the noise on after the stroke, then it settles back
          warpX[idx] = (warpX[idx] + flowX[idx] * s) * relax;
          warpY[idx] = (warpY[idx] + flowY[idx] * s) * relax;
          flowX[idx] *= flow; flowY[idx] *= flow;
          const wd = Math.hypot(warpX[idx], warpY[idx]);
          if (wd > C.stirMax){ warpX[idx] *= C.stirMax/wd; warpY[idx] *= C.stirMax/wd; }
          // the glow eases in behind the stroke instead of appearing instantly
          heat[idx] += (heatT[idx] - heat[idx]) * heatIn;
          heatT[idx] *= relax;
          moving += Math.abs(flowX[idx]) + Math.abs(flowY[idx]) + heatT[idx];
        }
        if (C.noise){
          // sample the noise from "upstream" of the stroke → patches get combed along
          const n = field(x - warpX[idx], y - warpY[idx], reduce ? 0 : t) + heat[idx];
          const k = smooth(C.noiseThreshold, 0.85, n) * vig;
          a += C.noiseAlpha * k; r += C.noiseGrow * k;
        }
        // cursor spotlight: dim while hovering, full brightness while pressed
        const d = Math.hypot(x - mx, y - my);
        if (d < C.hoverRadius){
          const k = Math.pow(1 - d / C.hoverRadius, 2) * ease;
          a += spotA * k; r += spotR * k;
        }
        a *= gain; // flowbench: theme brightness
        if (a < 0.01) continue;
        const lv = Math.min(LEVELS, Math.round(Math.min(a, 1) * LEVELS));
        if (!lv) continue;
        const pth = paths[lv] || (paths[lv] = new Path2D());
        pth.moveTo(x + r, y); pth.arc(x, y, r, 0, 6.2832);
      }
    }
    for (let lv = 1; lv <= LEVELS; lv++){
      if (!paths[lv]) continue;
      ctx.fillStyle = `rgba(${C.rgb},${lv / LEVELS})`;
      ctx.fill(paths[lv]);
    }
    busy = moving + ripples.length;
  }

  function loop(now){
    // flowbench: never more than 30 fps, also on 60/120 Hz displays (the browser calls us at the display's rate)
    if (now - last < 32) { raf = requestAnimationFrame(loop); return; }
    const s = Math.min(Math.max((now - last) / 16.667, 0.25), 16); last = now;
    ease += ((mx > -999 ? 1 : 0) - ease) * 0.08 * s;
    press += ((down ? 1 : 0) - press) * C.pressEase * s;
    ripples = ripples.filter(rp => (rp.r += 9 * s, rp.life -= 0.012 * s, rp.life > 0));
    // the "hand" glides after the real cursor, so strokes arrive softly and a beat late
    let hvx = 0, hvy = 0;
    if (mx > -999){
      if (hx < -999){ hx = mx; hy = my; }
      const k = 1 - Math.pow(1 - C.follow, s);
      hx += (mx - hx) * k; hy += (my - hy) * k;
      if (phx > -999){ hvx = (hx - phx) / s; hvy = (hy - phy) / s; }
      phx = hx; phy = hy;
    } else { hx = hy = phx = phy = -9999; }
    draw(now, s, hvx, hvy);
    // flowbench: up to 30 fps only while the cursor is on the background, a stroke or ripple is moving; the slow drift of
    // the patches alone looks the same at ~12 fps (a fraction of the GPU work), and at ~4 fps without window focus
    const active = ease > 0.01 || press > 0.01 || busy > 0.5;
    const wait = active ? 0 : (document.hasFocus() ? 83 : 250);
    if (wait) { clearTimeout(idleTimer); idleTimer = setTimeout(() => { raf = requestAnimationFrame(loop); }, wait); }
    else raf = requestAnimationFrame(loop);
  }
  let idleTimer = 0;
  // waking up from the slow pace at once when the cursor comes back
  const wake = () => { if (idleTimer) { clearTimeout(idleTimer); idleTimer = 0; cancelAnimationFrame(raf); raf = requestAnimationFrame(loop); } };

  // flowbench: bare background = the canvas itself or a container marked data-bg (gaps between cards), not its children
  const isBg = (t) => t === cv || (t instanceof Element && t.hasAttribute('data-bg'));

  addEventListener('resize', resize);
  if (window.visualViewport) visualViewport.addEventListener('resize', resize);
  // Mouse: hover = dim spotlight, held = bright + strokes the noise.
  // Touch/pen: there is no hover, so touching = held, and lifting the finger ends everything.
  addEventListener('pointermove', e => {
    if (down || isBg(e.target)){ if (mx < -999) wake(); mx = e.clientX; my = e.clientY; }
    else { mx = my = -9999; }   // flowbench: over a panel/card the spotlight fades out
  });
  addEventListener('pointerdown', e => {
    if (!isBg(e.target)) return;   // flowbench: presses inside the UI never stroke
    if (e.pointerType !== 'mouse'){ hx = hy = phx = phy = -9999; }  // new touch: don't glide from the last spot
    mx = e.clientX; my = e.clientY; down = true;
    wake();
  });
  // flowbench: a press on bare background is for the dots – don't start a text selection there (it would highlight
  // texts like "No runs yet" while dragging). Still take focus away from a field, as a normal click would.
  addEventListener('mousedown', e => {
    if (e.button !== 0 || !isBg(e.target)) return;
    e.preventDefault();
    const a = document.activeElement;
    if (a && a !== document.body && typeof a.blur === 'function') a.blur();
    const sel = getSelection();
    if (sel && !sel.isCollapsed) sel.removeAllRanges();
  });
  const release = e => { down = false; if (e && e.pointerType !== 'mouse'){ mx = my = -9999; } };
  addEventListener('pointerup', release);
  addEventListener('pointercancel', release);
  document.addEventListener('pointerleave', () => { mx = my = -9999; down = false; });
  addEventListener('blur', () => { down = false; });
  window.ripple = (x, y) => { if (!reduce) { ripples.push({x, y, r: 0, life: 1}); wake(); } };
  document.addEventListener('visibilitychange', () => {
    if (reduce) return;
    if (document.hidden) { cancelAnimationFrame(raf); clearTimeout(idleTimer); idleTimer = 0; }
    else { last = performance.now(); raf = requestAnimationFrame(loop); }
  });
  // flowbench: follow the system theme
  matchMedia('(prefers-color-scheme: light)').addEventListener('change', () => { readTheme(); if (reduce) draw(performance.now(), 1, 0, 0); });
  resize();
  if (!reduce) raf = requestAnimationFrame(loop);
  // flowbench: ?bgstats exposes a benchmark – ms per frame of drawing, measured without the browser's frame pacing
  if (location.search.includes('bgstats')) {
    window.__bgFrames = 0;
    const orig = draw;
    draw = (...a) => { window.__bgFrames++; return orig(...a); };
    window.__bgBench = (n = 60) => {
      const t = performance.now();
      for (let i = 0; i < n; i++) draw(t + i * 16.7, 1, 0, 0);
      return { msPerFrame: +((performance.now() - t) / n).toFixed(2), dots: cols * rows, canvas: cv.width + '×' + cv.height };
    };
  }
})();

/* ---------- Ripple wiring ----------
   Fire a ripple from the clicked control. Never preventDefault: links and forms must work normally.
   flowbench: delegated, because buttons are created and replaced all the time. */
document.addEventListener('click', e => {
  const el = e.target instanceof Element && e.target.closest('button, a.linkbtn, .thumb, .slot');
  if (!el || !window.ripple) return;
  const r = el.getBoundingClientRect();
  ripple(r.left + r.width/2, r.top + r.height/2);
});
