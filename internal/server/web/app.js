"use strict";
// flowbench web UI – vanilla JS, no build step.

// ---------- background (stipple-bg.js) ----------
Stipple.init(document.getElementById("stipple-bg"), { rippleSelector: 'button, a.linkbtn, .thumb, .slot' });

// ---------- helpers ----------
const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

// el("div", {class: "x", onclick: fn}, child, "text", ...) – never uses innerHTML, so data is always text.
function el(tag, attrs, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "onclick" && tag === "button") onPress(e, v);
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "class") e.className = v;
    else if (k === "dataset") Object.assign(e.dataset, v);
    else if (k === "value") e.value = v;
    else if (k === "checked") e.checked = !!v;
    else e.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return e;
}

// onPress runs an async action once: further clicks on the button are dropped until it is done, and a spinner shows
// when it takes longer than a moment (Stipple rule "send once").
const pressed = new WeakSet();
function onPress(btn, fn) {
  btn.addEventListener("click", (e) => {
    if (pressed.has(btn)) return;
    const p = fn.call(btn, e);
    if (!p || typeof p.then !== "function") return;
    pressed.add(btn);
    const t = setTimeout(() => btn.setAttribute("aria-busy", "true"), 200);
    const done = () => { clearTimeout(t); pressed.delete(btn); btn.removeAttribute("aria-busy"); };
    p.then(done, (err) => { done(); console.error(err); });
  });
}

async function api(method, path, body) {
  const opts = { method, headers: { "X-Flowbench": "1" } };
  if (body instanceof FormData) opts.body = body;
  else if (body !== undefined) { opts.body = JSON.stringify(body); opts.headers["Content-Type"] = "application/json"; }
  const res = await fetch(path, opts);
  let data = null;
  try { data = await res.json(); } catch { /* not json */ }
  if (!res.ok) {
    const err = new Error((data && data.error) || `${res.status} ${res.statusText}`);
    err.data = data;
    throw err;
  }
  return data;
}

function toast(msg, isErr) {
  const t = el("div", { class: "toast" + (isErr ? " err" : "") }, msg);
  $("#toasts").append(t);
  setTimeout(() => t.remove(), isErr ? 9000 : 3500);
}

const store = {
  get(k, d) { try { const v = localStorage.getItem("flowbench." + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem("flowbench." + k, JSON.stringify(v)); } catch { /* private mode */ } },
};

function ago(iso) {
  if (!iso) return "";
  const s = Math.max(0, (Date.now() - new Date(iso)) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return Math.floor(s / 60) + " min ago";
  if (s < 86400) return Math.floor(s / 3600) + " h ago";
  return new Date(iso).toLocaleDateString();
}
function dur(run) {
  if (!run.started || !run.finished) return "";
  const s = (new Date(run.finished) - new Date(run.started)) / 1000;
  return s < 60 ? s.toFixed(1) + " s" : Math.floor(s / 60) + " min " + Math.round(s % 60) + " s";
}
function fmtVal(v) {
  if (typeof v === "number" && !Number.isInteger(v)) return String(+v.toFixed(4));
  return String(v);
}
const gb = (b) => (b / 1073741824).toFixed(1);

// ---------- state ----------
const S = {
  workflows: [],
  wf: null,            // selected workflow name
  runs: new Map(),     // id -> run
  library: [],
  libSet: store.get("libSet", ""),
  libSel: new Set(),
  sel: new Set(),      // selected run ids (compare)
  forms: store.get("forms", {}), // workflow -> {values, random, images}
  modalRun: null,
  me: { id: "", email: "", admin: false, multi_user: false, chat: false },
};

function formState(name) {
  if (!S.forms[name]) S.forms[name] = { values: {}, random: {}, images: {} };
  return S.forms[name];
}
function saveForms() { store.set("forms", S.forms); }

// ---------- tabs ----------
function showView(v) {
  $$(".tabs button").forEach((b) => b.classList.toggle("active", b.dataset.view === v));
  $$(".view").forEach((s) => s.classList.toggle("active", s.id === "view-" + v));
  store.set("view", v);
  if (v === "library") renderLibrary();
  if (v === "workflows") renderWorkflowList();
  if (v === "users") loadUsers();
  if (v === "chat" && S.me.chat && C.models.length) refreshChatStatus();
  if (v === "chat" && C.fitInput) requestAnimationFrame(C.fitInput);
}

// ---------- signed-in user & roles ----------
function applyRole() {
  const me = S.me;
  $('.tabs button[data-view="workflows"]').hidden = !me.admin;
  $('.tabs button[data-view="users"]').hidden = !(me.admin && me.multi_user);
  $('.tabs button[data-view="chat"]').hidden = !me.chat;
  const badge = $("#me");
  if (me.multi_user && me.email) {
    badge.hidden = false;
    badge.replaceChildren(el("span", { class: "me-email" }, me.email), me.admin ? el("span", { class: "me-role" }, "admin") : "");
    badge.title = "Signed in through NetBird";
  }
}

// ---------- users (admins) ----------
const fmtBytes = (b) => (b >= 1073741824 ? (b / 1073741824).toFixed(1) + " GB" : b >= 1048576 ? (b / 1048576).toFixed(1) + " MB" : Math.round(b / 1024) + " KB");

async function loadUsers() {
  const box = $("#users-list");
  let users;
  try { users = await api("GET", "/api/users"); } catch (e) { box.replaceChildren(el("p", { class: "empty" }, e.message)); return; }
  if (!users.length) { box.replaceChildren(el("p", { class: "empty" }, "Nobody has signed in yet.")); return; }
  box.replaceChildren(el("div", { class: "card users-card" }, el("table", { class: "users-table" },
    el("tr", {}, ["User", "Role", "Last seen", "Runs", "Generation time", "Avg", "Images", "Library", "Chats", "Disk", ""].map((h) => el("th", {}, h))),
    users.map((u) => {
      const isMe = u.id === S.me.id;
      const role = u.env_admin ? el("span", { class: "tag", title: "Admin through FLOWBENCH_ADMINS (stack setting)" }, "admin · fixed")
        : el("label", { class: "role", title: isMe ? "You cannot change your own role" : "" },
          el("input", { type: "checkbox", checked: u.admin, disabled: isMe, onchange: (e) => setAdmin(u, e.target.checked, e.target) }), " admin");
      const top = Object.entries(u.workflows || {}).sort((a, b) => b[1] - a[1]).slice(0, 3).map(([n, c]) => `${n} (${c})`).join(", ");
      return el("tr", {},
        el("td", {}, el("div", { class: "u-email" }, u.email, isMe ? el("span", { class: "muted" }, " (you)") : ""),
          el("div", { class: "u-sub" }, "since " + new Date(u.first_seen).toLocaleDateString() + (top ? " · " + top : ""))),
        el("td", {}, role),
        el("td", { class: "num" }, ago(u.last_seen)),
        el("td", { class: "num", title: `${u.done} done · ${u.failed} failed/stopped · ${u.active} active` }, String(u.runs)),
        el("td", { class: "num" }, u.gen_seconds ? fmtSecs(u.gen_seconds) : "–"),
        el("td", { class: "num" }, u.avg_seconds ? fmtSecs(u.avg_seconds) : "–"),
        el("td", { class: "num" }, String(u.images)),
        el("td", { class: "num" }, String(u.library)),
        el("td", { class: "num" }, String(u.chats || 0)),
        el("td", { class: "num" }, fmtBytes(u.disk_bytes)),
        el("td", {}, u.runs ? el("button", { class: "small", onclick: () => openUserRuns(u) }, "Activity") : ""));
    }))));
}

async function setAdmin(u, admin, box) {
  try {
    await api("PATCH", `/api/users/${u.id}`, { admin });
    toast(`${u.email} is ${admin ? "now an admin" : "no longer an admin"}`);
  } catch (e) { toast(e.message, true); box.checked = !admin; }
}

async function openUserRuns(u) {
  let runs;
  try { runs = await api("GET", `/api/users/${u.id}/runs`); } catch (e) { toast(e.message, true); return; }
  openModal(`Activity of ${u.email}`, el("div", {},
    el("p", { class: "muted" }, "Metadata only – prompts, settings and images stay private."),
    el("table", { class: "users-table" },
      el("tr", {}, ["When", "Workflow", "Status", "Duration", "Output"].map((h) => el("th", {}, h))),
      runs.map((r) => el("tr", {},
        el("td", { class: "num" }, new Date(r.created).toLocaleString()),
        el("td", {}, r.workflow),
        el("td", {}, r.status),
        el("td", { class: "num" }, r.seconds ? fmtSecs(r.seconds) : "–"),
        el("td", { class: "num" }, r.outputs.length ? r.outputs.map((o) => (o.width ? `${o.width}×${o.height}` : o.kind) + " · " + fmtBytes(o.bytes)).join(", ") : "–"))))));
}
$$(".tabs button").forEach((b) => b.addEventListener("click", () => showView(b.dataset.view)));

// ---------- status ----------
async function refreshStatus() {
  const pill = $("#status-pill");
  try {
    const st = await api("GET", "/api/status");
    const parts = [st.connected ? "ComfyUI" : "ComfyUI (no live events)"];
    if (st.gpu) parts.push(`VRAM ${gb(st.gpu.vram_total - st.gpu.vram_free)}/${gb(st.gpu.vram_total)} GB`);
    if (st.queue_running !== undefined) {
      const q = st.queue_running + st.queue_pending;
      parts.push(q ? `${q} in queue` : "idle");
    }
    pill.textContent = parts.join(" · ");
    pill.className = "pill " + (st.error ? "bad" : "ok");
    pill.title = st.error || (st.gpu ? st.gpu.name + " · ComfyUI " + (st.comfyui_version || "") : "");
  } catch (e) {
    pill.textContent = "flowbench unreachable";
    pill.className = "pill bad";
  }
}
onPress($("#btn-interrupt"), async () => {
  try { await api("POST", "/api/interrupt"); toast("Stopping the current image…"); } catch (e) { toast(e.message, true); }
});

// ---------- workflows: data ----------
async function loadWorkflows(refresh) {
  try {
    S.workflows = await api(refresh ? "POST" : "GET", refresh ? "/api/workflows/refresh" : "/api/workflows");
  } catch (e) { toast("Workflows: " + e.message, true); S.workflows = S.workflows || []; }
  const sel = $("#wf-select");
  const active = activeWfs();
  sel.replaceChildren(...active.map((w) => el("option", { value: w.name }, w.name + (w.errors.length ? " ⚠" : ""))));
  if (!active.length) sel.append(el("option", { value: "" }, S.workflows.length ? "all workflows are deactivated" : "no workflows – import one under Workflows"));
  const want = S.wf || store.get("wf", "");
  S.wf = active.some((w) => w.name === want) ? want : (active[0] && active[0].name) || null;
  if (S.wf) sel.value = S.wf;
  renderForm();
  if ($("#view-workflows").classList.contains("active")) renderWorkflowList();
  if (S.me.chat) fillChatWf();
}
$("#wf-select").addEventListener("change", (e) => { S.wf = e.target.value; store.set("wf", S.wf); renderForm(); renderGallery(); });
// deactivated workflows are only listed for admins (Workflows page) and never offered for runs
const activeWfs = () => S.workflows.filter((w) => !w.disabled);
const runnableWf = (name) => activeWfs().find((w) => w.name === name);
const currentWf = () => runnableWf(S.wf);

// ---------- generate: form ----------
function renderForm() {
  const form = $("#wf-form"), notes = $("#wf-notes");
  form.replaceChildren();
  notes.replaceChildren();
  const wf = currentWf();
  $("#btn-run").disabled = !wf || wf.errors.length > 0;
  if (!wf) return;
  for (const e of wf.errors) notes.append(el("div", { class: "note err" }, e));
  for (const w of wf.warnings) notes.append(el("div", { class: "note warn" }, w));
  if (!wf.comfy_info) notes.append(el("div", { class: "note warn" }, "ComfyUI unreachable – field types are guessed"));
  const fs = formState(wf.name);
  const files = wf.inputs.filter((i) => isFileKind(i.kind));
  const others = wf.inputs.filter((i) => !isFileKind(i.kind));
  const firstText = others.findIndex((i) => i.kind === "textarea");
  const texts = firstText === 0 ? others.filter((i) => i.kind === "textarea") : [];
  const rest = others.filter((i) => !texts.includes(i));
  texts.forEach((i) => form.append(fieldFor(wf, i, fs)));
  if (files.length) {
    const kinds = new Set(files.map((i) => i.kind));
    const title = files.length === 1 ? files[0].name : kinds.size > 1 ? "Files" : kinds.has("audio") ? "Audio" : "Images";
    const box = el("div", { class: "field" },
      el("div", { class: "lbl" }, el("span", {}, title),
        el("span", { class: "sub" }, "click to pick from the library, or drop a file")),
      el("div", { class: "slots" }, files.map((i) => slotFor(wf, i, fs))));
    form.append(box);
  }
  rest.forEach((i) => form.append(fieldFor(wf, i, fs)));
}

function fieldFor(wf, inp, fs) {
  const has = Object.prototype.hasOwnProperty.call(fs.values, inp.name);
  const val = has ? fs.values[inp.name] : inp.default;
  const set = (v) => { fs.values[inp.name] = v; saveForms(); };
  const reset = el("button", { type: "button", class: "reset", title: "Back to the workflow's value", hidden: !has,
    onclick: () => { delete fs.values[inp.name]; saveForms(); renderForm(); } }, "reset");
  const onChange = (v) => { set(v); reset.hidden = false; };
  let control;
  const num = (step) => el("input", { type: "number", value: val, step: step ?? inp.step ?? "any", min: inp.min, max: inp.max,
    oninput: (e) => onChange(e.target.value === "" ? null : Number(e.target.value)) });
  switch (inp.kind) {
    case "textarea":
      control = el("textarea", { rows: 4, oninput: (e) => onChange(e.target.value) });
      control.value = val ?? "";
      break;
    case "int": control = num(inp.step ?? 1); break;
    case "float": control = num(); break;
    case "seed": {
      const random = fs.random[inp.name] !== false;
      const n = num(1);
      n.disabled = random;
      control = el("div", { class: "inline" }, n,
        el("label", { class: "muted", title: "New random seed for every run" },
          el("input", { type: "checkbox", checked: random, onchange: (e) => { fs.random[inp.name] = e.target.checked; n.disabled = e.target.checked; saveForms(); } }),
          " random"));
      break;
    }
    case "bool":
      control = el("label", {}, el("input", { type: "checkbox", checked: !!val, onchange: (e) => onChange(e.target.checked) }), " on");
      break;
    case "select":
      control = el("select", { onchange: (e) => onChange(e.target.value) },
        (inp.options && inp.options.length ? inp.options : [val]).map((o) => el("option", { value: o }, o)));
      control.value = val;
      break;
    default:
      control = el("input", { type: "text", value: val ?? "", oninput: (e) => onChange(e.target.value) });
  }
  const sub = inp.label && inp.label !== inp.name ? inp.label : "";
  return el("div", { class: "field" },
    el("div", { class: "lbl" }, el("span", { title: inp.tooltip || "" }, inp.name), el("span", { class: "sub", title: sub }, sub), reset),
    control);
}

function libItem(id) { return S.library.find((x) => x.id === id); }
const isFileKind = (k) => k === "image" || k === "audio";
const itemKind = (im) => im.kind || "image";
const fileMatches = (f, kind) => f.type.startsWith(kind + "/") || (kind === "audio" && /\.(mp3|flac|wav|ogg|opus|m4a|aac)$/i.test(f.name));

// libVisual is the small picture of a library item: the thumbnail for images, a waveform for audio.
function libVisual(im) {
  if (itemKind(im) === "image") return el("img", { src: `/files/library/${im.id}/thumb`, alt: "", loading: "lazy" });
  return el("div", { class: "lib-audio" }, waveBars(im.id, 18), el("span", { class: "fmt" }, "♪ " + (im.ext || "").toUpperCase()));
}

function slotFor(wf, inp, fs) {
  const id = fs.images[inp.name];
  const item = id && libItem(id);
  const where = `slot:${wf.name}:${inp.name}`;
  const up = uploadsFor(where)[0];
  if (up) return uploadTile(up, "slot filled");
  const slot = el("button", { type: "button", class: "slot" + (item ? " filled" : ""), title: inp.label || inp.name,
    onclick: () => openPicker(inp.name, inp.kind, (im) => { fs.images[inp.name] = im.id; saveForms(); renderForm(); }) });
  if (item) {
    slot.append(libVisual(item),
      el("span", { class: "name" }, itemKind(item) === "audio" ? `${inp.name} · ${item.name}` : inp.name),
      el("button", { type: "button", class: "x", title: "Remove", onclick: (e) => { e.stopPropagation(); delete fs.images[inp.name]; saveForms(); renderForm(); } }, "×"));
  } else {
    slot.append(el("span", {}, inp.kind === "audio" ? "♪ " : "+ ", inp.name, el("br"), el("small", {}, inp.kind === "audio" ? "audio" : "image"),
      inp.optional ? el("small", {}, " · optional") : ""));
  }
  slot.addEventListener("dragover", (e) => { e.preventDefault(); slot.classList.add("drag"); });
  slot.addEventListener("dragleave", () => slot.classList.remove("drag"));
  slot.addEventListener("drop", async (e) => {
    e.preventDefault(); slot.classList.remove("drag");
    const files = [...e.dataTransfer.files].filter((f) => fileMatches(f, inp.kind));
    if (!files.length) return;
    const added = await uploadImages(files.slice(0, 1), S.libSet, where);
    if (added.length) { fs.images[inp.name] = added[0].id; saveForms(); renderForm(); }
  });
  return slot;
}

$("#wf-form").addEventListener("submit", (e) => e.preventDefault());
$("#btn-run").addEventListener("click", () => {
  const wf = currentWf();
  if (!wf) return;
  const fs = formState(wf.name);
  submitRun(wf.name, fs.values, randomList(wf, fs), fs.images, Math.max(1, Math.min(50, Number($("#run-count").value) || 1)));
});
function randomList(wf, fs) { return wf.inputs.filter((i) => i.kind === "seed" && fs.random[i.name] !== false).map((i) => i.name); }

async function submitRun(workflow, values, random, images, count) {
  const btn = $("#btn-run");
  btn.disabled = true;
  try {
    const res = await api("POST", "/api/runs", { workflow, values, random, images, count });
    res.runs.forEach(upsertRun);
    const chat = formState(workflow).chat;
    if (chat) {
      const links = store.get("runChat", {});
      res.runs.forEach((r) => { links[r.id] = chat; });
      store.set("runChat", Object.fromEntries(Object.entries(links).slice(-1000)));
    }
    renderGallery();
  } catch (e) {
    (e.data && e.data.runs || []).forEach(upsertRun);
    renderGallery();
    toast(e.message, true);
  } finally {
    btn.disabled = false;
  }
}

// ---------- generate: gallery ----------
function upsertRun(r) { S.runs.set(r.id, r); }
const imgOutputs = (r) => (r.outputs || []).filter((o) => o.kind === "image");

function visibleRuns() {
  const onlyWf = $("#filter-wf").checked, onlyStar = $("#filter-star").checked;
  return [...S.runs.values()]
    .filter((r) => (!onlyWf || r.workflow === S.wf) && (!onlyStar || r.starred))
    .sort((a, b) => (a.created < b.created ? 1 : a.created > b.created ? -1 : a.id < b.id ? 1 : -1));
}

function renderGallery() {
  const g = $("#gallery");
  const runs = visibleRuns();
  $("#gallery-empty").hidden = runs.length > 0;
  g.hidden = runs.length === 0; // no empty scroll area above the "No runs yet" note
  const existing = new Map($$(".card", g).map((c) => [c.dataset.id, c]));
  const frag = [];
  for (const r of runs) {
    let card = existing.get(r.id);
    const sig = cardSig(r);
    if (!card || card.dataset.sig !== sig) card = cardFor(r);
    frag.push(card);
  }
  g.replaceChildren(...frag);
  updateSelInfo();
  tick();
}
function cardSig(r) {
  return [r.status, r.starred, S.sel.has(r.id), (r.outputs || []).length, r.error || ""].join("|");
}

function fmtSecs(s) {
  s = Math.round(s);
  return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, "0")} s`;
}

// progressInfo returns the bar width (only ever grows) and the text lines for a queued/running run.
const peak = new Map();
function progressInfo(r) {
  if (r.status === "queued") {
    // the server counts every user's prompts ahead of this one (counts only, nothing else is shared)
    const ahead = r.progress && typeof r.progress.ahead === "number" ? r.progress.ahead
      : [...S.runs.values()].filter((x) => x.status === "running" || (x.status === "queued" && x.created < r.created)).length;
    return { pct: 0, lines: ["Waiting in queue", ahead ? `${ahead} ahead of you` : "up next"] };
  }
  const p = r.progress;
  const elapsed = r.started ? Math.max(0, (Date.now() - new Date(r.started)) / 1000) : 0;
  if (!p) return { pct: 1, lines: ["Starting…", elapsed ? fmtSecs(elapsed) + " elapsed" : ""] };
  const since = Math.max(0, (Date.now() - p.at) / 1000);
  let pct, left = null, leftNote = "";
  if (p.basis === "history" && p.eta >= 0) {
    left = Math.max(0, p.eta - since);
    pct = elapsed + left > 0 ? (100 * elapsed) / (elapsed + left) : 0;
  } else {
    pct = p.total ? (100 * (Math.max(0, p.done) + (p.max ? p.value / p.max : 0))) / p.total : 0;
    if (p.step_eta >= 0) { left = Math.max(0, p.step_eta - since); leftNote = " in this step"; }
  }
  pct = Math.max(pct, peak.get(r.id) || 0, 1);
  peak.set(r.id, pct);
  const stage = (p.label || "Working") + (p.max ? ` · step ${p.value}/${p.max}` : "");
  let leftText;
  if (left !== null) leftText = left < 1 ? (leftNote ? "finishing this step" : "almost done") : `~${fmtSecs(left)} left${leftNote}`;
  else leftText = p.basis === "" ? "time left known after the first finished run" : "";
  return { pct: Math.min(100, pct), lines: [stage, `node ${Math.min(p.done + 1, p.total)} of ${p.total} · ${fmtSecs(elapsed)}`, leftText] };
}

// tick refreshes every live progress display without rebuilding cards.
function tick() {
  $$("[data-live]").forEach((n) => {
    const r = S.runs.get(n.dataset.live);
    if (!r || !(r.status === "running" || r.status === "queued")) return;
    const info = progressInfo(r);
    if (n.tagName === "I") n.style.width = info.pct + "%";
    else n.replaceChildren(...info.lines.filter(Boolean).map((l, i) => el("div", { class: i === 0 ? "stage" : "" }, l)));
  });
}

// ---------- audio results ----------
const audioOutputs = (r) => (r.outputs || []).filter((o) => o.kind === "audio");
const fileExt = (o) => (o.file.split(".").pop() || "").toUpperCase();
const fmtClock = (s) => `${Math.floor(s / 60)}:${String(Math.round(s % 60)).padStart(2, "0")}`;

// waveBars draws a decorative waveform that is always the same for the same key (no audio decoding needed).
function waveBars(key, n = 32) {
  let h = 2166136261;
  for (const c of key) h = Math.imul(h ^ c.charCodeAt(0), 16777619) >>> 0;
  const box = el("div", { class: "wave", "aria-hidden": "true" });
  for (let i = 0; i < n; i++) {
    h = (Math.imul(h, 1103515245) + 12345) >>> 0;
    const env = Math.sin((Math.PI * (i + 0.5)) / n); // louder in the middle
    const bar = el("i");
    bar.style.height = Math.round(18 + 82 * env * (0.35 + ((h >>> 16) % 1000) / 1540)) + "%";
    box.append(bar);
  }
  return box;
}

function audioPlayer(r, o, onDuration) {
  const a = el("audio", { controls: true, preload: "metadata", src: `/files/runs/${r.id}/${o.file}` });
  if (onDuration) a.addEventListener("loadedmetadata", () => { if (isFinite(a.duration)) onDuration(a.duration); });
  return a;
}

function cardFor(r) {
  const outs = imgOutputs(r);
  const auds = audioOutputs(r);
  const img = el("div", { class: "img", onclick: () => openRun(r.id) });
  let audioRow = null;
  if (outs.length) {
    img.append(el("img", { src: `/files/runs/${r.id}/${outs[0].thumb || outs[0].file}`, alt: "", loading: "lazy" }));
    if (outs.length > 1) img.append(el("span", { class: "more" }, "+" + (outs.length - 1)));
  } else if (auds.length) {
    const len = el("span", { class: "more" }, fileExt(auds[0]));
    img.classList.add("is-audio");
    img.append(waveBars(r.id), len);
    audioRow = el("div", { class: "audio-row" }, audioPlayer(r, auds[0], (d) => { len.textContent = `${fileExt(auds[0])} · ${fmtClock(d)}`; }));
  } else if (r.status === "running" || r.status === "queued") {
    img.append(el("div", { class: "state live", dataset: { live: r.id } }));
  } else {
    const label = { error: "error", interrupted: "stopped", done: "no result" }[r.status] || r.status;
    img.append(el("div", { class: "state" + (r.status === "error" ? " err" : "") }, label, r.error ? el("div", { class: "muted" }, r.error.slice(0, 140)) : ""));
  }
  if (r.status === "running" || r.status === "queued") {
    img.append(el("div", { class: "bar" }, el("i", { dataset: { live: r.id } })));
  }
  const chk = el("input", { type: "checkbox", class: "chk", title: "Select (compare or delete)", checked: S.sel.has(r.id),
    onchange: (e) => { e.target.checked ? S.sel.add(r.id) : S.sel.delete(r.id); renderGallery(); } });
  const star = el("button", { class: "star" + (r.starred ? " on" : ""), title: "Star", onclick: () => setStar(r, !r.starred) }, r.starred ? "★" : "☆");
  const card = el("div", { class: "card" + (S.sel.has(r.id) ? " sel" : ""), dataset: { id: r.id } },
    chk, img, audioRow,
    el("div", { class: "meta" }, el("span", { class: "wf", title: r.workflow }, r.workflow),
      el("span", { class: "t", title: new Date(r.created).toLocaleString() }, dur(r) || ago(r.created)), star));
  card.dataset.sig = cardSig(r);
  return card;
}

async function setStar(r, on) {
  try { upsertRun(await api("PATCH", `/api/runs/${r.id}`, { starred: on })); renderGallery(); } catch (e) { toast(e.message, true); }
}

function updateSelInfo() {
  const n = S.sel.size;
  $("#sel-info").textContent = n ? `${n} selected` : "";
  $("#btn-compare").disabled = n < 2 || n > 4;
  $("#btn-compare").title = n > 4 ? "Compare up to 4 runs" : "Select 2–4 runs with the checkboxes";
  $("#btn-clear-sel").hidden = n === 0;
  $("#btn-delete-sel").hidden = n === 0;
  $("#btn-delete-sel").textContent = n > 1 ? `Delete ${n}` : "Delete";
  const shown = visibleRuns();
  $("#btn-sel-all").hidden = !shown.length || shown.every((r) => S.sel.has(r.id));
}
$("#filter-wf").addEventListener("change", () => { store.set("filterWf", $("#filter-wf").checked); renderGallery(); });
$("#filter-star").addEventListener("change", renderGallery);
$("#btn-clear-sel").addEventListener("click", () => { S.sel.clear(); renderGallery(); });
$("#btn-sel-all").addEventListener("click", () => { visibleRuns().forEach((r) => S.sel.add(r.id)); renderGallery(); });
onPress($("#btn-delete-sel"), async () => {
  const ids = [...S.sel].filter((id) => S.runs.has(id));
  if (!ids.length) return;
  const active = ids.filter((id) => ["queued", "running"].includes(S.runs.get(id).status)).length;
  const what = ids.length === 1 ? "this run and its results" : `these ${ids.length} runs and their results`;
  if (!confirm(`Delete ${what}?${active ? ` ${active} still queued/running will be cancelled.` : ""} This cannot be undone.`)) return;
  try {
    const res = await api("POST", "/api/runs/delete", { ids });
    res.deleted.forEach((id) => { S.runs.delete(id); S.sel.delete(id); });
    (res.errors || []).forEach((e) => toast(e, true));
    toast(`Deleted ${res.deleted.length} run${res.deleted.length === 1 ? "" : "s"}`);
  } catch (e) { toast(e.message, true); }
  renderGallery();
});
$("#btn-compare").addEventListener("click", () => openCompare([...S.sel].map((id) => S.runs.get(id)).filter(Boolean)));

async function loadRuns() {
  try {
    const runs = await api("GET", "/api/runs");
    S.runs = new Map(runs.map((r) => [r.id, r]));
    renderGallery();
  } catch (e) { toast("Runs: " + e.message, true); }
}

// ---------- modal ----------
const modal = $("#modal");
function openModal(title, body, wide) {
  const head = el("div", { class: "m-head" }, el("h2", {}, title), el("button", { class: "ghost", onclick: closeModal }, "Close"));
  $("#modal-body").replaceChildren(head, el("div", { class: "m-body" }, body));
  modal.style.maxWidth = wide === false ? "720px" : "";
  if (!modal.open) modal.showModal();
}
function closeModal() { S.modalRun = null; modal.close(); }
modal.addEventListener("close", () => { S.modalRun = null; });
modal.addEventListener("click", (e) => { if (e.target === modal) closeModal(); });

// ---------- run detail ----------
function valuesTable(r, other) {
  const keys = new Set([...Object.keys(r.values || {}), ...Object.keys((other && other.values) || {})]);
  const rows = [];
  for (const [name, id] of Object.entries(r.images || {})) {
    const im = libItem(id);
    rows.push(el("tr", { class: other && (other.images || {})[name] !== id ? "diff" : "" }, el("td", {}, name),
      el("td", {}, !im ? el("span", { class: "muted" }, "(deleted file)")
        : itemKind(im) === "audio" ? el("span", { class: "kv-audio", title: im.name }, "♪ " + im.name)
        : el("img", { src: `/files/library/${id}/thumb`, alt: im.name, title: im.name }))));
  }
  for (const k of keys) {
    if ((r.images || {})[k]) continue;
    const v = (r.values || {})[k];
    if (v === undefined) continue;
    const isDiff = other && JSON.stringify(v) !== JSON.stringify((other.values || {})[k]);
    const long = typeof v === "string" && v.length > 40;
    rows.push(el("tr", { class: isDiff ? "diff" : "" }, el("td", {}, k), el("td", { class: long ? "long" : "" }, fmtVal(v))));
  }
  return el("table", { class: "kv" }, rows);
}

function openRun(id) {
  const r = S.runs.get(id);
  if (!r) return;
  S.modalRun = id;
  const outs = r.outputs || [];
  let cur = 0;
  const big = el("div", { class: "big" });
  const thumbs = el("div", { class: "outs" });
  const show = (i) => {
    cur = i;
    const o = outs[i];
    big.replaceChildren(!o ? el("div", { class: "muted" }, r.error || r.status)
      : o.kind === "image" ? el("img", { src: `/files/runs/${r.id}/${o.file}`, alt: "" })
      : o.kind === "video" ? el("video", { src: `/files/runs/${r.id}/${o.file}`, controls: true, loop: true, autoplay: true, muted: true })
      : o.kind === "audio" ? el("div", { class: "audio-big" }, waveBars(r.id + ":" + i, 72), audioPlayer(r, o),
        el("div", { class: "muted" }, fileExt(o) + (o.bytes ? " · " + fmtBytes(o.bytes) : "")))
      : el("a", { href: `/files/runs/${r.id}/${o.file}?download` }, o.file));
    $$("button", thumbs).forEach((b, j) => b.classList.toggle("active", j === i));
  };
  if (outs.length > 1) thumbs.append(...outs.map((o, i) => el("button", { onclick: () => show(i) },
    o.thumb ? el("img", { src: `/files/runs/${r.id}/${o.thumb}`, alt: "" }) : o.kind === "audio" ? "♪ " + (i + 1) : String(i + 1))));
  show(0);
  const note = el("textarea", { rows: 2, placeholder: "note…" });
  note.value = r.note || "";
  note.addEventListener("change", async () => { try { upsertRun(await api("PATCH", `/api/runs/${r.id}`, { note: note.value })); } catch (e) { toast(e.message, true); } });
  const wfExists = !!runnableWf(r.workflow);
  const o = () => outs[cur];
  const info = el("div", {},
    el("table", { class: "kv" },
      el("tr", {}, el("td", {}, "workflow"), el("td", {}, r.workflow)),
      el("tr", {}, el("td", {}, "status"), el("td", {}, r.status, r.error ? el("div", { class: "muted" }, r.error) : "",
        r.status === "running" || r.status === "queued" ? el("div", { class: "live muted", dataset: { live: r.id } }) : "")),
      el("tr", {}, el("td", {}, "created"), el("td", {}, new Date(r.created).toLocaleString())),
      dur(r) ? el("tr", {}, el("td", {}, "duration"), el("td", {}, dur(r))) : null,
      o() && o().width ? el("tr", {}, el("td", {}, "size"), el("td", {}, `${o().width} × ${o().height}`)) : null),
    el("h4", {}, "Inputs"), valuesTable(r),
    note,
    el("div", { class: "actions" },
      el("button", { disabled: !wfExists, onclick: () => { applyRun(r); closeModal(); } }, "Use these settings"),
      el("button", { disabled: !wfExists, onclick: () => rerun(r, false) }, "Run again"),
      el("button", { disabled: !wfExists, onclick: () => rerun(r, true) }, "Run with new seed"),
      el("button", { disabled: !o() || !isFileKind(o().kind), onclick: () => useAsInput(r, cur) }, "Use as input…"),
      el("button", { disabled: !o() || !isFileKind(o().kind), onclick: () => outputToLibrary(r, cur) }, "Add to library"),
      S.me.chat ? el("button", { title: "Improve the prompt with the assistant (Assist tab) – the image and the values used go along", onclick: () => refineInChat(r, cur) }, "Refine prompt") : null,
      o() ? el("a", { class: "linkbtn", href: `/files/runs/${r.id}/${o().file}?download` }, "download") : null,
      el("a", { class: "linkbtn", href: `/files/runs/${r.id}/prompt.json` }, "prompt.json"),
      r.status === "running" || r.status === "queued" ? el("button", { onclick: () => cancelRun(r) }, "Cancel") : null,
      el("button", { class: "danger", onclick: () => deleteRun(r) }, "Delete")));
  openModal(r.workflow + " · " + ago(r.created), el("div", { class: "detail" }, el("div", {}, big, thumbs), info));
}

function applyRun(r) {
  const wf = runnableWf(r.workflow);
  if (!wf) return;
  const fs = formState(wf.name);
  for (const inp of wf.inputs) {
    if (isFileKind(inp.kind)) {
      if ((r.images || {})[inp.name]) fs.images[inp.name] = r.images[inp.name]; else delete fs.images[inp.name];
    } else if (r.values && r.values[inp.name] !== undefined) {
      fs.values[inp.name] = r.values[inp.name];
      if (inp.kind === "seed") fs.random[inp.name] = false;
    }
  }
  saveForms();
  S.wf = wf.name;
  $("#wf-select").value = wf.name;
  store.set("wf", S.wf);
  showView("generate");
  renderForm();
  toast("Settings loaded into the form" + (wf.inputs.some((i) => i.kind === "seed") ? " (seed fixed – tick random for new ones)" : ""));
}

function rerun(r, newSeed) {
  const wf = runnableWf(r.workflow);
  if (!wf) return;
  const random = newSeed ? wf.inputs.filter((i) => i.kind === "seed").map((i) => i.name) : [];
  submitRun(r.workflow, r.values || {}, random, r.images || {}, 1);
  closeModal();
}

const targetSet = () => (S.libSet && S.libSet !== "\u0000" ? S.libSet : "generated");

async function outputToLibrary(r, n) {
  try {
    const im = await api("POST", `/api/runs/${r.id}/outputs/${n}/library`, { set: targetSet() });
    await loadLibrary();
    toast(`Added to the library (set "${im.set || "none"}")`);
    return im;
  } catch (e) { toast(e.message, true); return null; }
}

// useAsInput lets the user send an output image into an image input of any workflow (e.g. an upscaler).
function useAsInput(r, n) {
  const o = (r.outputs || [])[n];
  const kind = o ? o.kind : "image";
  const noun = kind === "audio" ? "song" : "image";
  const choices = [];
  for (const w of activeWfs()) {
    if (w.errors.length) continue;
    for (const i of w.inputs.filter((x) => x.kind === kind)) choices.push({ wf: w, inp: i });
  }
  if (!choices.length) { toast(`No workflow has an ${kind} input`, true); return; }
  const pick = async (c) => {
    const im = await outputToLibrary(r, n);
    if (!im) return;
    const fs = formState(c.wf.name);
    fs.images[c.inp.name] = im.id;
    saveForms();
    S.wf = c.wf.name;
    store.set("wf", S.wf);
    $("#wf-select").value = S.wf;
    closeModal();
    showView("generate");
    renderForm();
    toast(`${noun[0].toUpperCase() + noun.slice(1)} set as "${c.inp.name}" of ${c.wf.name} – press Run`);
  };
  const byWf = new Map();
  for (const c of choices) {
    if (!byWf.has(c.wf.name)) byWf.set(c.wf.name, []);
    byWf.get(c.wf.name).push(c);
  }
  openModal(`Use this ${noun} as input`, el("div", {},
    o && o.thumb ? el("img", { class: "use-thumb", src: `/files/runs/${r.id}/${o.thumb}`, alt: "" })
      : kind === "audio" ? el("div", { class: "use-audio" }, waveBars(r.id + ":" + n, 40), audioPlayer(r, o)) : null,
    el("p", { class: "muted" }, `Pick the workflow and the ${noun} field. The ${noun} is added to the library (set "${targetSet()}") and the form opens.`),
    [...byWf.entries()].map(([name, cs]) => el("div", { class: "use-row" },
      el("strong", {}, name),
      el("div", { class: "actions" }, cs.map((c) => el("button", { class: cs.length === 1 ? "primary" : "", onclick: () => pick(c) },
        c.inp.name + (c.inp.optional ? " (optional)" : ""))))))), false);
}
async function cancelRun(r) {
  try { await api("POST", `/api/runs/${r.id}/cancel`); toast("Cancelled"); } catch (e) { toast(e.message, true); }
}
async function deleteRun(r) {
  if (!confirm("Delete this run and its images?")) return;
  try {
    await api("DELETE", `/api/runs/${r.id}`);
    S.runs.delete(r.id); S.sel.delete(r.id);
    closeModal(); renderGallery();
  } catch (e) { toast(e.message, true); }
}

// ---------- compare ----------
function openCompare(runs) {
  if (runs.length < 2) return;
  const cols = el("div", { class: "compare" });
  cols.style.gridTemplateColumns = `repeat(${runs.length}, minmax(0, 1fr))`;
  runs.forEach((r, i) => {
    const o = imgOutputs(r)[0];
    const a = audioOutputs(r)[0];
    const other = runs[i === 0 ? 1 : 0];
    cols.append(el("div", { class: "col" },
      o ? el("img", { src: `/files/runs/${r.id}/${o.file}`, alt: "", onclick: () => openRun(r.id) })
        : a ? el("div", { class: "audio-big" }, waveBars(r.id, 40), audioPlayer(r, a))
        : el("div", { class: "muted" }, r.error || r.status),
      el("h4", {}, r.workflow, el("span", { class: "muted" }, " · " + (dur(r) || r.status))),
      valuesTable(r, other)));
  });
  openModal(`Compare ${runs.length} runs`, el("div", {}, el("p", { class: "muted" }, "Highlighted rows differ from the " + (runs.length > 2 ? "first/second" : "other") + " run."), cols));
}

// ---------- library ----------
async function loadLibrary() {
  try { S.library = await api("GET", "/api/library"); } catch (e) { toast("Library: " + e.message, true); }
  const sets = [...new Set(S.library.map((i) => i.set).filter(Boolean))].sort();
  $("#set-list").replaceChildren(...sets.map((s) => el("option", { value: s })));
  if ($("#view-library").classList.contains("active")) renderLibrary();
}

function libFiltered(set) { return S.library.filter((i) => set === "" || (set === "\u0000" ? !i.set : i.set === set)); }

function setChips(active, onPick) {
  const sets = [...new Set(S.library.map((i) => i.set).filter(Boolean))].sort();
  const count = (s) => libFiltered(s).length;
  const chips = [["", `All (${S.library.length})`], ...sets.map((s) => [s, `${s} (${count(s)})`])];
  if (S.library.some((i) => !i.set)) chips.push(["\u0000", `no set (${count("\u0000")})`]);
  return chips.map(([v, label]) => el("button", { class: "chip" + (v === active ? " active" : ""), onclick: () => onPick(v) }, label));
}

function renderLibrary() {
  $("#lib-sets").replaceChildren(...setChips(S.libSet, (v) => { S.libSet = v; store.set("libSet", v); renderLibrary(); }));
  if (S.libSet && S.libSet !== "\u0000" && !$("#lib-set").value) $("#lib-set").value = S.libSet;
  const items = libFiltered(S.libSet);
  $("#lib-empty").hidden = S.library.length > 0 || S.uploads.size > 0;
  for (const id of [...S.libSel]) if (!libItem(id)) S.libSel.delete(id);
  $("#lib-grid").replaceChildren(...uploadsFor().map((u) => uploadTile(u, "thumb")), ...items.map((im) => {
    const dims = itemKind(im) === "audio" ? "audio" : `${im.width}×${im.height}`;
    const t = el("div", { class: "thumb" + (S.libSel.has(im.id) ? " sel" : ""), title: `${im.name} · ${dims}${im.set ? " · " + im.set : ""}`,
      onclick: () => openLightbox(im) },
      libVisual(im),
      el("input", { type: "checkbox", class: "chk", checked: S.libSel.has(im.id),
        onclick: (e) => e.stopPropagation(),
        onchange: (e) => { e.target.checked ? S.libSel.add(im.id) : S.libSel.delete(im.id); renderLibrary(); } }),
      el("div", { class: "cap" }, im.name));
    return t;
  }));
  const n = S.libSel.size;
  $("#lib-sel-info").textContent = n ? `${n} selected` : "Tick files to move or delete them";
  $("#lib-move").disabled = $("#lib-delete").disabled = n === 0;
}

function openLightbox(im) {
  const audio = itemKind(im) === "audio";
  openModal(im.name, el("div", { class: "lightbox" },
    audio ? el("div", { class: "audio-big" }, waveBars(im.id, 72), el("audio", { controls: true, preload: "metadata", src: `/files/library/${im.id}` }))
      : el("img", { src: `/files/library/${im.id}`, alt: "" }),
    el("p", { class: "muted" }, `${audio ? (im.ext || "").toUpperCase() : `${im.width} × ${im.height}`} · ${(im.size / 1048576).toFixed(1)} MB · set: ${im.set || "none"}${im.source ? " · from " + im.source : ""}`)));
}

// ---------- uploads: every file shows up at once (preview + progress bar) wherever it was dropped ----------
// where: "library", "chat", "picker" or "slot:<workflow>:<input>" – the library always shows all uploads.
S.uploads = new Map(); // id -> {id, name, kind, url, pct, where, result}
S.upSeq = 0;
S.uploadHooks = new Set(); // extra views (an open picker) that show uploads

function xhrUpload(file, set, onProgress) {
  return new Promise((resolve, reject) => {
    const fd = new FormData();
    fd.append("file", file, file.name);
    if (set && set !== "\u0000") fd.append("set", set);
    const x = new XMLHttpRequest(); // fetch() can't report upload progress
    x.open("POST", "/api/library");
    x.setRequestHeader("X-Flowbench", "1");
    x.upload.onprogress = (e) => { if (e.lengthComputable) onProgress(e.loaded / e.total); };
    x.onload = () => {
      let d = null;
      try { d = JSON.parse(x.responseText); } catch { /* not json */ }
      if (x.status >= 200 && x.status < 300) resolve(d || {});
      else reject(new Error((d && d.error) || `${x.status} ${x.statusText}`));
    };
    x.onerror = () => reject(new Error("connection lost"));
    x.send(fd);
  });
}

function uploadsFor(where) { return [...S.uploads.values()].filter((u) => !where || u.where === where); }

// uploadTile is the placeholder of a file being uploaded
function uploadTile(u, cls) {
  const ext = (u.name.split(".").pop() || "").toUpperCase();
  const box = el("div", { class: cls + " uploading", dataset: { upload: u.id }, title: u.name },
    u.url ? el("img", { src: u.url, alt: "" }) : el("div", { class: "lib-audio" }, el("span", { class: "fmt" }, "♪ " + ext)),
    el("div", { class: "up-label" }), el("div", { class: "up-bar" }, el("i")));
  paintTile(box, u);
  return box;
}
function paintTile(box, u) {
  $(".up-bar > i", box).style.width = Math.round(u.pct * 100) + "%";
  $(".up-label", box).textContent = u.pct >= 1 ? "processing…" : Math.round(u.pct * 100) + " %";
}
function paintUpload(u) { for (const box of $$(`[data-upload="${u.id}"]`)) paintTile(box, u); }

// uploadsChanged redraws the views that show placeholders (added or finished uploads)
function uploadsChanged() {
  if ($("#view-library").classList.contains("active")) renderLibrary();
  if (S.me.chat) renderChatFiles();
  if ([...S.uploads.values()].some((u) => u.where.startsWith("slot:")) || $(".slot.uploading")) renderForm();
  for (const fn of [...S.uploadHooks]) fn();
}

// uploadImages uploads files (three at a time) and returns the library items in the order of the files
async function uploadImages(files, set, where = "library") {
  if (!files.length) return [];
  const jobs = files.map((f) => {
    const kind = f.type.startsWith("image/") ? "image" : "audio";
    const u = { id: "up" + ++S.upSeq, name: f.name, kind, url: kind === "image" ? URL.createObjectURL(f) : "", pct: 0, where, file: f, result: null };
    S.uploads.set(u.id, u);
    return u;
  });
  uploadsChanged();
  const errors = [];
  let next = 0;
  await Promise.all([0, 1, 2].map(async () => {
    while (next < jobs.length) {
      const u = jobs[next++];
      try {
        const res = await xhrUpload(u.file, set, (p) => { u.pct = p; paintUpload(u); });
        (res.errors || []).forEach((e) => errors.push(e));
        u.result = (res.added || [])[0] || null;
      } catch (e) { errors.push(`${u.name}: ${e.message}`); }
      u.pct = 1; paintUpload(u);
    }
  }));
  errors.forEach((e) => toast(e, true));
  await loadLibrary(); // the real items are there now – then the placeholders go
  for (const u of jobs) { S.uploads.delete(u.id); if (u.url) setTimeout(() => URL.revokeObjectURL(u.url), 5000); }
  uploadsChanged();
  const added = jobs.map((u) => u.result).filter(Boolean);
  if (added.length > 1) toast(`${added.length} files in the library`);
  return added;
}

function dropZone(zone, onFiles) {
  zone.addEventListener("dragover", (e) => { e.preventDefault(); zone.classList.add("drag"); });
  zone.addEventListener("dragleave", () => zone.classList.remove("drag"));
  zone.addEventListener("drop", (e) => { e.preventDefault(); zone.classList.remove("drag"); onFiles([...e.dataTransfer.files]); });
}
dropZone($("#lib-drop"), (files) => uploadImages(files.filter((f) => fileMatches(f, "image") || fileMatches(f, "audio")), $("#lib-set").value.trim(), "library"));
$("#lib-file").addEventListener("change", (e) => { uploadImages([...e.target.files], $("#lib-set").value.trim(), "library"); e.target.value = ""; });
onPress($("#lib-delete"), async () => {
  const ids = [...S.libSel];
  if (!confirm(`Delete ${ids.length} file(s) from the library? Runs that used them keep their results.`)) return;
  for (const id of ids) { try { await api("DELETE", `/api/library/${id}`); } catch (e) { toast(e.message, true); } }
  S.libSel.clear(); await loadLibrary(); renderLibrary();
});
onPress($("#lib-move"), async () => {
  const set = prompt("Move to which set? (empty = no set)", S.libSet && S.libSet !== "\u0000" ? S.libSet : "");
  if (set === null) return;
  for (const id of S.libSel) { try { await api("PATCH", `/api/library/${id}`, { set: set.trim() }); } catch (e) { toast(e.message, true); } }
  S.libSel.clear(); await loadLibrary(); renderLibrary();
});

// file picker for a form slot (only library items of the slot's kind: image or audio)
function openPicker(slotName, kind, onPick, opts = {}) {
  let set = opts.set !== undefined && S.library.some((i) => i.set === opts.set) ? opts.set : S.libSet;
  const noun = kind === "audio" ? "audio file" : kind === "any" ? "file" : "image";
  const ofKind = (im) => kind === "any" || itemKind(im) === kind;
  const picked = new Set();
  const grid = el("div", { class: "picker-grid" });
  const chips = el("div", { class: "chips" });
  const render = () => {
    chips.replaceChildren(...setChips(set, (v) => { set = v; render(); }));
    const items = libFiltered(set).filter(ofKind);
    grid.replaceChildren(...uploadsFor("picker").map((u) => uploadTile(u, "thumb")), ...items.map((im) => el("button", { class: "thumb" + (picked.has(im.id) ? " sel" : ""), title: im.name,
      onclick: (e) => {
        onPick(im);
        if (!opts.multi) { closeModal(); return; }
        picked.add(im.id); e.currentTarget.classList.add("sel");
      } },
      libVisual(im), el("div", { class: "cap" }, im.name))));
    if (!items.length && !uploadsFor("picker").length) grid.append(el("p", { class: "muted" }, `No ${noun}s here yet – upload some above.`));
  };
  const hook = () => { if (grid.isConnected) render(); else S.uploadHooks.delete(hook); };
  S.uploadHooks.add(hook);
  const done = (added) => {
    const ok = added.filter(ofKind);
    if (opts.multi) { ok.forEach((im) => { onPick(im); picked.add(im.id); }); render(); return; }
    if (ok.length === 1) { onPick(ok[0]); closeModal(); } else render();
  };
  const file = el("input", { type: "file", accept: kind === "audio" ? "audio/*,.flac,.opus,.m4a" : kind === "any" ? "image/*,audio/*,.flac,.opus,.m4a" : "image/*", multiple: true, hidden: true,
    onchange: async (e) => done(await uploadImages([...e.target.files], set, "picker")) });
  const drop = el("div", { class: "drop" }, el("strong", {}, `Drop ${noun}s`), " or ", el("label", { class: "link" }, "upload", file),
    el("span", { class: "muted" }, set && set !== "\u0000" ? ` into set "${set}"` : ""));
  dropZone(drop, async (files) => done(await uploadImages(files.filter((f) => kind === "any" ? fileMatches(f, "image") || fileMatches(f, "audio") : fileMatches(f, kind)), set, "picker")));
  render();
  openModal(opts.multi ? `Attach files to ${slotName}` : `Pick an ${noun} for "${slotName}"`, el("div", {}, drop,
    opts.multi ? el("p", { class: "muted" }, "Click every file you want to attach, then close this window.") : null,
    el("div", { class: "row" }, chips), grid));
}

// ---------- workflows view ----------
function renderWorkflowList() {
  const list = $("#wf-list");
  if (!S.workflows.length) {
    list.replaceChildren(el("p", { class: "empty" }, "No workflows yet. Export one from ComfyUI with \"Export (API)\" and drop it above."));
    return;
  }
  list.replaceChildren(...S.workflows.map((w) => el("div", { class: "wf-card" + (w.disabled ? " off" : "") },
    el("div", { class: "wf-title" }, el("h3", {}, w.name),
      el("label", { class: "wf-active", title: "Untick to hide this workflow from the Generate tab (for everyone) without deleting it" },
        el("input", { type: "checkbox", checked: !w.disabled, onchange: (e) => setWfActive(w, e.target.checked, e.target) }), " active")),
    el("div", { class: "muted" }, `${w.nodes} nodes · ${w.outputs.length} output${w.outputs.length === 1 ? "" : "s"} · changed ${ago(w.modified)}`),
    el("div", { class: "ins" }, w.inputs.length ? w.inputs.map((i) => el("span", { class: "tag", title: i.targets.map((t) => `node ${t.node} ${t.class}.${t.field}`).join("\n") },
      el("b", {}, i.name), " ", i.kind + (i.optional ? "?" : ""))) : el("span", { class: "muted" }, "no inputs yet")),
    w.errors.map((e) => el("div", { class: "note err" }, e)),
    w.warnings.map((e) => el("div", { class: "note warn" }, e)),
    el("div", { class: "actions" },
      w.disabled ? null : el("button", { class: "small", onclick: () => { S.wf = w.name; store.set("wf", w.name); $("#wf-select").value = w.name; renderForm(); showView("generate"); } }, "Open"),
      el("button", { class: "small", onclick: () => editFields(w.name) }, "Edit inputs"),
      el("button", { class: "small", onclick: () => renameWf(w.name) }, "Rename"),
      el("a", { class: "linkbtn", href: `/files/workflows/${encodeURIComponent(w.name)}` }, "download"),
      el("button", { class: "small danger", onclick: () => deleteWf(w.name) }, "Delete")))));
}

async function importWorkflows(fd) {
  try {
    const res = await api("POST", "/api/workflows", fd);
    (res.errors || []).forEach((e) => toast(e, true));
    if (res.added && res.added.length) {
      toast(`Imported ${res.added.map((a) => a.name).join(", ")}`);
      await loadWorkflows();
      const first = res.added[0];
      if (!first.inputs.length && !first.errors.length) editFields(first.name);
    }
  } catch (e) { toast(e.message, true); }
}
dropZone($("#wf-drop"), (files) => { const fd = new FormData(); files.forEach((f) => fd.append("file", f, f.name)); importWorkflows(fd); });
$("#wf-file").addEventListener("change", (e) => { const fd = new FormData(); [...e.target.files].forEach((f) => fd.append("file", f, f.name)); importWorkflows(fd); e.target.value = ""; });
$("#wf-paste").addEventListener("click", () => {
  const name = el("input", { type: "text", placeholder: "name" });
  const text = el("textarea", { rows: 14, placeholder: "{ \"3\": { \"class_type\": \"KSampler\", … } }" });
  openModal("Paste an API-format workflow", el("div", {}, el("label", {}, "Name", name), el("div", { class: "row" }), text,
    el("div", { class: "actions" }, el("button", { class: "primary", onclick: async () => {
      const fd = new FormData(); fd.append("text", text.value); fd.append("name", (name.value || "pasted") + ".json");
      closeModal(); await importWorkflows(fd);
    } }, "Import"))), false);
});
onPress($("#wf-refresh"), async () => { await loadWorkflows(true); toast("Node types reloaded from ComfyUI"); });

async function renameWf(name) {
  const n = prompt("New name", name);
  if (!n || n === name) return;
  try {
    const res = await api("PATCH", `/api/workflows/${encodeURIComponent(name)}`, { name: n });
    if (S.forms[name]) { S.forms[res.name] = S.forms[name]; delete S.forms[name]; saveForms(); }
    if (S.wf === name) { S.wf = res.name; store.set("wf", res.name); }
    await loadWorkflows();
  } catch (e) { toast(e.message, true); }
}
async function setWfActive(w, on, box) {
  try {
    await api("PATCH", `/api/workflows/${encodeURIComponent(w.name)}`, { disabled: !on });
    toast(on ? `"${w.name}" is back in the Generate tab` : `"${w.name}" is hidden from the Generate tab`);
    await loadWorkflows();
  } catch (e) { toast(e.message, true); box.checked = !on; }
}
async function deleteWf(name) {
  if (!confirm(`Delete workflow "${name}"? (It is moved to .trash in the workflow folder; runs keep their results.)`)) return;
  try { await api("DELETE", `/api/workflows/${encodeURIComponent(name)}`); await loadWorkflows(); } catch (e) { toast(e.message, true); }
}

async function editFields(name) {
  let fields;
  try { fields = await api("GET", `/api/workflows/${encodeURIComponent(name)}/fields`); } catch (e) { toast(e.message, true); return; }
  const suggest = (f) => {
    if (f.kind === "image") return "image";
    if (f.kind === "audio") return "audio";
    if (f.kind === "textarea") return /neg/i.test(f.title) ? "negative" : "prompt";
    if (f.kind === "seed") return "seed";
    return f.field;
  };
  let lastNode = null;
  const rows = fields.map((f) => {
    const name = el("input", { type: "text", value: f.expose, placeholder: "—" });
    const opt = el("input", { type: "checkbox", checked: f.optional, title: "Optional image: left empty, the node is removed" });
    opt.disabled = f.kind !== "image";
    const tr = el("tr", { class: (f.node !== lastNode ? "node-first " : "") + (f.expose ? "exposed" : "") },
      el("td", {}, f.node !== lastNode ? el("span", {}, el("b", {}, f.title || f.class), el("div", { class: "muted" }, `#${f.node} ${f.class}`)) : ""),
      el("td", {}, f.field), el("td", { class: "muted" }, f.kind),
      el("td", { class: "val", title: f.value === null || f.value === undefined ? "" : String(f.value) }, f.value === null || f.value === undefined ? "" : fmtVal(f.value)),
      el("td", {}, name, " ", el("button", { type: "button", class: "small ghost", title: "Expose with a suggested name", onclick: () => { if (!name.value) name.value = suggest(f); tr.classList.add("exposed"); } }, "+")),
      el("td", {}, opt));
    name.addEventListener("input", () => tr.classList.toggle("exposed", !!name.value));
    lastNode = f.node;
    tr._get = () => ({ node: f.node, field: f.field, expose: name.value.trim(), optional: opt.checked });
    return tr;
  });
  const table = el("table", { class: "fields-table" },
    el("tr", {}, el("th", {}, "Node"), el("th", {}, "Field"), el("th", {}, "Type"), el("th", {}, "Value"), el("th", {}, "Form name"), el("th", {}, "Opt.")), rows);
  const save = el("button", { class: "primary", onclick: async () => {
    try {
      const res = await api("PUT", `/api/workflows/${encodeURIComponent(name)}/fields`, { fields: rows.map((r) => r._get()) });
      closeModal(); await loadWorkflows();
      toast(`Saved – ${res.inputs.length} input${res.inputs.length === 1 ? "" : "s"}`);
    } catch (e) { toast(e.message, true); }
  } }, "Save");
  openModal(`Inputs of "${name}"`, el("div", {},
    el("p", { class: "muted" }, "Give a form name to every value you want to change per run. The same name on several fields sets them all (e.g. width on two nodes). Names are stored as in:… markers in the node titles."),
    table, el("div", { class: "actions" }, save)));
}

// ---------- prompt chat ----------
// A conversation with a local language model (Ollama) that asks what the user wants and then writes the form values
// for the target workflow in a ```flowbench block; "Use in Generate" puts them into the form.
// live = the answer being written for the open chat (a server-side job; we only follow it), reader = our stream of it
const C = { models: [], list: [], cur: null, files: [], live: null, reader: null, sending: false, openThink: new Set() };

const chatModel = () => C.models.find((m) => m.name === $("#chat-model").value);
const modelHas = (m, cap) => !!m && (m.capabilities || []).includes(cap);

// ---- Ollama status: loaded models and their memory (Ollama reports no GPU totals or load) ----
const gbs = (b) => (b / 1e9).toFixed(1) + " GB";
const shortModel = (n) => n.replace(/^.*\//, "");

async function refreshChatStatus() {
  const pill = $("#chat-status");
  try { C.status = await api("GET", "/api/chat/status"); C.statusErr = ""; } catch (e) { C.status = null; C.statusErr = e.message; }
  if (!C.status) {
    pill.textContent = "Ollama unreachable";
    pill.className = "pill chat-pill bad";
    pill.title = C.statusErr;
  } else {
    const L = C.status.loaded || [];
    const vram = L.reduce((a, m) => a + m.size_vram, 0);
    const cpu = L.reduce((a, m) => a + Math.max(0, m.size - m.size_vram), 0);
    pill.textContent = !L.length ? "Ollama · nothing loaded"
      : `Ollama · ${shortModel(L[0].name)}${L.length > 1 ? ` +${L.length - 1}` : ""} · ${gbs(vram)} VRAM${cpu ? ` · ${gbs(cpu)} on CPU` : ""}`;
    pill.className = "pill chat-pill ok";
    pill.title = "Click for details";
  }
  // mark loaded models in the picker
  const loaded = new Set(((C.status && C.status.loaded) || []).map((m) => m.name));
  for (const o of $("#chat-model").options) {
    const m = C.models.find((x) => x.name === o.value);
    if (m) o.textContent = m.name + (modelHas(m, "vision") ? " · sees images" : "") + (loaded.has(m.name) ? " · loaded" : "");
  }
}

function openChatStatus() {
  const st = C.status;
  const sel = chatModel();
  const until = (t) => {
    const s = (new Date(t) - Date.now()) / 1000;
    return !t || s > 86400 * 365 ? "stays loaded" : s <= 0 ? "unloading" : `unloads in ${fmtSecs(s)}`;
  };
  const body = !st ? el("div", { class: "note err" }, C.statusErr || "unreachable") : el("div", {},
    el("p", { class: "muted" }, `Ollama ${st.version} on the language model server. Models stay in memory for a while after use; loading one that isn't takes a moment (big models longer) before the first answer.`),
    (st.loaded || []).length ? el("table", { class: "users-table" },
      el("tr", {}, ["Model", "Size", "Memory", "Context", ""].map((h) => el("th", {}, h))),
      st.loaded.map((m) => {
        const gpu = m.size ? (100 * m.size_vram) / m.size : 0;
        const mem = el("div", { class: "mem", title: `${gpu.toFixed(0)} % on the GPU` }, el("i"), el("i", { class: "cpu" }));
        mem.children[0].style.width = gpu + "%";
        mem.children[1].style.width = 100 - gpu + "%";
        return el("tr", {},
          el("td", {}, el("div", { class: "u-email" }, m.name)),
          el("td", { class: "num" }, [m.params, m.quant].filter(Boolean).join(" · ")),
          el("td", { class: "num" }, `${gbs(m.size_vram)} VRAM` + (m.size > m.size_vram ? ` + ${gbs(m.size - m.size_vram)} CPU` : ""), mem),
          el("td", { class: "num" }, m.context_length ? m.context_length.toLocaleString() + " tokens" : "–"),
          el("td", { class: "num" }, until(m.expires_at)));
      })) : el("p", {}, "No model is loaded right now."),
    sel && !(st.loaded || []).some((m) => m.name === sel.name)
      ? el("div", { class: "note warn" }, `${sel.name} (selected) isn't loaded – the next answer waits until it is.`) : null,
    (st.loaded || []).some((m) => m.size > m.size_vram)
      ? el("div", { class: "note warn" }, "Part of a model runs on the CPU because it doesn't fit into the GPU – answers are much slower then.") : null,
    el("p", { class: "muted" }, "Ollama doesn't report the GPU's total memory or its load, so only what its models use is shown."));
  openModal("Language model server", body, false);
}
onPress($("#chat-status"), async () => { await refreshChatStatus(); openChatStatus(); });

async function initChat() {
  $('.tabs button[data-view="chat"]').hidden = false;
  $("#chat-think").checked = store.get("chatThink", true);
  $("#chat-gen").checked = store.get("chatGen", true);
  await Promise.all([loadChatModels(), loadChatList()]);
  fillChatWf();
  refreshChatStatus();
  setInterval(() => {
    if (!$("#view-chat").classList.contains("active") || document.hidden) return;
    refreshChatStatus();
    if (C.list.some((c) => c.writing)) loadChatList(); // answers written in the background finish there too
  }, 10000);
  const last = store.get("chat", "");
  if (last && C.list.some((c) => c.id === last)) await openChat(last); else renderChatLog();
}

async function loadChatModels() {
  try { C.models = await api("GET", "/api/chat/models"); } catch (e) { C.models = []; C.modelErr = e.message; }
  const sel = $("#chat-model");
  sel.replaceChildren(...C.models.map((m) => el("option", { value: m.name },
    m.name + (modelHas(m, "vision") ? " · sees images" : ""))));
  if (!C.models.length) sel.append(el("option", { value: "" }, C.modelErr ? "model server unreachable" : "no models installed"));
  const want = store.get("chatModel", "");
  // a model picked in this browser wins; else the configured default; else the largest one that sees images
  const best = C.models.find((m) => m.default) || [...C.models].filter((m) => modelHas(m, "vision")).sort((a, b) => b.size - a.size)[0] || C.models[0];
  sel.value = C.models.some((m) => m.name === want) ? want : best ? best.name : "";
  chatHint();
}

function fillChatWf() {
  const sel = $("#chat-wf");
  const cur = sel.value || (C.cur && C.cur.workflow) || S.wf || "";
  sel.replaceChildren(...activeWfs().map((w) => el("option", { value: w.name }, w.name)));
  if (!sel.options.length) sel.append(el("option", { value: "" }, "no workflows available"));
  if (C.cur && C.cur.workflow && !runnableWf(C.cur.workflow)) sel.append(el("option", { value: C.cur.workflow }, C.cur.workflow + " (not available)"));
  sel.value = [...sel.options].some((o) => o.value === cur) ? cur : sel.options[0].value;
}

function chatHint() {
  const m = chatModel();
  $("#chat-think").parentElement.hidden = !modelHas(m, "thinking");
  const parts = [];
  if (m && !modelHas(m, "vision")) parts.push("this model can't see images");
  if (C.files.some((id) => { const im = libItem(id); return im && itemKind(im) === "audio"; })) parts.push("songs: the model only sees the file name – say what you like about them");
  if (!runnableWf($("#chat-wf").value)) parts.push("pick an available workflow");
  $("#chat-hint").textContent = parts.join(" · ");
  const btn = $("#chat-send"), live = !!C.live;
  btn.classList.toggle("stop", live);
  btn.title = live ? "Stop the answer" : "Send (Enter)";
  btn.setAttribute("aria-label", live ? "Stop" : "Send");
  btn.disabled = !live && (C.sending || !m || !runnableWf($("#chat-wf").value));
}

async function loadChatList() {
  try { C.list = await api("GET", "/api/chats"); } catch (e) { C.list = []; }
  renderChatList();
}

function renderChatList() {
  const box = $("#chat-list");
  if (!C.list.length) { box.replaceChildren(el("p", { class: "muted chat-empty-list" }, "Nothing yet.")); return; }
  box.replaceChildren(...C.list.map((c) => el("div", { class: "chat-item" + (C.cur && C.cur.id === c.id ? " active" : "") + (c.writing ? " writing" : ""), title: "Double-click to rename",
    onclick: () => openChat(c.id), ondblclick: () => renameChat(c) },
    el("div", { class: "t" }, c.title || "New idea"),
    el("div", { class: "s" }, c.writing ? "writing an answer…" : [ago(c.updated), c.workflow].filter(Boolean).join(" · ")),
    el("button", { class: "x ghost small", title: "Delete", onclick: (e) => { e.stopPropagation(); deleteChat(c); } }, "×"))));
}

async function openChat(id) {
  detach();
  try { C.cur = await api("GET", `/api/chats/${id}`); } catch (e) { toast(e.message, true); return; }
  C.openThink.clear();
  C.editing = null;
  store.set("chat", id);
  if (C.cur.model && C.models.some((m) => m.name === C.cur.model)) $("#chat-model").value = C.cur.model;
  $("#chat-wf").value = "";
  fillChatWf();
  $("#chat-wf").value = [...$("#chat-wf").options].some((o) => o.value === C.cur.workflow) ? C.cur.workflow : "";
  if (C.cur.writing) beginLive(id);
  chatHint();
  renderChatList();
  renderChatLog(true);
  if (C.cur.writing) attach(id);
}

async function newChat(workflow, draft, files) {
  detach();
  C.cur = null;
  store.set("chat", "");
  fillChatWf();
  if (workflow && [...$("#chat-wf").options].some((o) => o.value === workflow)) $("#chat-wf").value = workflow;
  chatHint();
  C.files = files || [];
  $("#chat-input").value = draft || "";
  if (C.fitInput) requestAnimationFrame(C.fitInput);
  renderChatFiles();
  renderChatList();
  renderChatLog();
  $("#chat-input").focus();
}

async function renameChat(c) {
  const t = prompt("Name", c.title || "");
  if (t === null || !t.trim() || t.trim() === c.title) return;
  try { await api("PATCH", `/api/chats/${c.id}`, { title: t.trim() }); } catch (e) { toast(e.message, true); return; }
  if (C.cur && C.cur.id === c.id) C.cur.title = t.trim();
  loadChatList();
}

async function deleteChat(c) {
  if (!confirm(`Delete "${c.title || "New idea"}"? Attached files stay in the library.`)) return;
  try { await api("DELETE", `/api/chats/${c.id}`); } catch (e) { toast(e.message, true); return; }
  if (C.cur && C.cur.id === c.id) { detach(); C.cur = null; store.set("chat", ""); chatHint(); renderChatLog(); }
  loadChatList();
}

function renderChatFiles() {
  $("#chat-files").replaceChildren(...C.files.filter((id) => libItem(id)).map((id) => {
    const im = libItem(id);
    if (!im) return null;
    return el("div", { class: "chat-file", title: im.name }, libVisual(im),
      el("button", { type: "button", class: "x", title: "Remove", onclick: () => { C.files = C.files.filter((x) => x !== id); renderChatFiles(); } }, "×"));
  }), ...uploadsFor("chat").map((u) => uploadTile(u, "chat-file")));
  chatHint();
}

function addChatFiles(items) {
  for (const im of items) if (im && !C.files.includes(im.id)) C.files.push(im.id);
  renderChatFiles();
}

// ---- rendering ----
function renderChatLog(scroll) {
  const log = $("#chat-log");
  const msgs = (C.cur && C.cur.messages) || [];
  if (!msgs.length && !C.live) {
    renderTokens();
    log.replaceChildren(el("div", { class: "chat-intro" },
      el("h3", {}, "What do you want to make?"),
      el("p", { class: "muted" }, "Describe your idea in a few words and attach reference images. The assistant asks about anything unclear, then writes detailed values (prompt, lyrics, sizes …) for the workflow picked above – one click puts them into the Generate form. After generating, use \"Refine prompt\" on a result to continue here with the image attached."),
      C.modelErr ? el("div", { class: "note err" }, "The language model server is unreachable: " + C.modelErr) : null));
    return;
  }
  if (scroll) C.follow = true;
  const top = log.scrollTop;
  const nodes = msgs.map((m, i) => msgView(m, i));
  if (C.live) nodes.push(msgView(C.live, -1));
  if (C.cur && C.cur.fork_of) {
    const src = C.list.find((c) => c.id === C.cur.fork_of);
    nodes.unshift(el("div", { class: "fork-note" }, C.cur.fork_at ? `Forked after message ${C.cur.fork_at} of ` : "Forked from the start of ",
      src ? el("button", { type: "button", class: "linkbtn", onclick: () => openChat(src.id) }, src.title || "New idea") : el("span", {}, "a deleted chat")));
  }
  renderTokens();
  C.quiet = true; // our own scrolling below must not count as the user's
  log.replaceChildren(...nodes);
  log.scrollTop = C.follow ? log.scrollHeight : top;
  requestAnimationFrame(() => { C.quiet = false; });
}

// renderTokens shows the chat's total token count – live while an answer is written (streamed pieces ≈ tokens; the
// prompt's tokens are only reported when the answer is done, so the total jumps once then)
const fmtTok = (n) => (n < 1000 ? String(n) : n < 10000 ? (n / 1000).toFixed(1) + "k" : Math.round(n / 1000) + "k");
function renderTokens() {
  const box = $("#chat-tokens");
  const msgs = (C.cur && C.cur.messages) || [];
  const done = msgs.reduce((a, m) => a + (m.tokens || 0), 0);
  const live = C.live ? C.live.pieces || 0 : 0;
  const total = done + live;
  box.hidden = total === 0;
  box.textContent = fmtTok(total) + " tokens";
  box.classList.toggle("live", !!C.live);
  const last = [...msgs].reverse().find((m) => m.context);
  const lm = last && C.status && (C.status.loaded || []).find((x) => x.name === last.model);
  const lines = [`${total.toLocaleString()} tokens in this chat (prompts + answers, as the model counted them)`];
  if (C.live) lines.push(`+ ${live.toLocaleString()} being written now; the prompt's tokens are added when the answer is done`);
  if (last) lines.push(`last answer: ${last.context.toLocaleString()} tokens in context` + (lm && lm.context_length ? ` of ${lm.context_length.toLocaleString()} (${Math.round(100 * last.context / lm.context_length)} %)` : ""));
  box.title = lines.join("\n");
}

// updateLive refreshes only the answer being written – the rest of the conversation, the scroll position and an
// opened (or closed) thinking box stay as they are. The view follows new text only while you are at the bottom.
function updateLive() {
  const log = $("#chat-log");
  const box = $(".msg.live", log);
  if (!box || !C.live) { renderChatLog(); return; }
  const m = C.live;
  let d = $(".thinking", box);
  if (m.thinking) {
    if (!d) { d = thinkingBox(m, "live", true); box.prepend(d); }
    const t = $(".think-text", d);
    const follow = t.scrollHeight - t.scrollTop - t.clientHeight < 4;
    // append only the new part: the existing text (and a selection in it) stays untouched
    const node = t.firstChild;
    if (node && node.nodeType === 3 && m.thinking.startsWith(node.data)) {
      if (m.thinking.length > node.data.length) node.appendData(m.thinking.slice(node.data.length));
    } else t.textContent = m.thinking;
    if (follow) t.scrollTop = t.scrollHeight;
    // touch the label only when it changes: Safari drops a click if the text under the pointer is replaced
    const lbl = $("summary .lbl", d), label = thinkLabel(m, true);
    if (lbl.textContent !== label) lbl.textContent = label;
    if (d.classList.contains("active") === !!m.content) d.classList.toggle("active", !m.content);
  }
  let rev = $(".revising", box);
  if (m.revising && !rev) { rev = el("div", { class: "revising muted", title: m.revising }, "Revising – the values didn't fit the workflow …"); box.prepend(rev); }
  let typing = $(".typing", box);
  if (!typing && !m.thinking && !m.content) { typing = el("div", { class: "muted typing" }); rev ? rev.after(typing) : box.prepend(typing); }
  if (typing && (m.thinking || m.content)) typing.remove();
  else if (typing && typing.textContent !== waitLabel(m)) typing.textContent = waitLabel(m);
  if (m.content) {
    let mdBox = $(".md", box);
    if (!mdBox) { mdBox = el("div", { class: "md" }); box.append(mdBox); }
    mdBox.replaceChildren(...md(m.content, true));
  }
  if (C.follow) { C.quiet = true; log.scrollTop = log.scrollHeight; requestAnimationFrame(() => { C.quiet = false; }); }
  renderTokens();
}

// Following new text: any scroll up (wheel, finger, scrollbar) stops it at once; it resumes only at the very bottom.
{
  const log = $("#chat-log");
  let lastTop = 0;
  C.follow = true;
  log.addEventListener("scroll", () => {
    const fromBottom = log.scrollHeight - log.scrollTop - log.clientHeight;
    if (fromBottom <= 4) C.follow = true;
    else if (!C.quiet && log.scrollTop < lastTop) C.follow = false;
    lastTop = log.scrollTop;
  }, { passive: true });
  log.addEventListener("wheel", (e) => { if (e.deltaY < 0) C.follow = false; }, { passive: true });
  log.addEventListener("touchmove", () => { if (log.scrollHeight - log.scrollTop - log.clientHeight > 4) C.follow = false; }, { passive: true });
}

const secsSince = (t) => Math.max(0, Math.round((Date.now() - t) / 1000));
// waitLabel: before the first token – the model may still be loading on the server
function waitLabel(m) {
  const loaded = C.status && (C.status.loaded || []).some((x) => x.name === m.model);
  return `Waiting for ${shortModel(m.model || "the model")} … ${secsSince(m.started)} s` +
    (C.status && !loaded ? " – it isn't loaded yet, loading can take a minute" : "");
}
function thinkLabel(m, live) {
  if (!live) return "Thought process";
  if (!m.content) return `Thinking … ${secsSince(m.firstAt || m.started)} s`;
  return m.contentAt && m.firstAt ? `Thought for ${Math.max(1, Math.round((m.contentAt - m.firstAt) / 1000))} s` : "Thought process";
}

// thinkingBox is closed unless the user opened it; that choice survives redraws.
function thinkingBox(m, key, live) {
  const d = el("details", { class: "thinking" + (live && !m.content ? " active" : "") },
    el("summary", { title: "Show or hide the model's reasoning" }, el("span", { class: "lbl" }, thinkLabel(m, live))),
    el("div", { class: "think-text" }, m.thinking));
  d.open = C.openThink.has(key);
  d.addEventListener("toggle", () => { if (d.open) C.openThink.add(key); else C.openThink.delete(key); });
  return d;
}

function msgView(m, i) {
  if (m.role === "user" && C.editing === i) return editView(m, i);
  if (m.role === "user") {
    return el("div", { class: "msg user" },
      (m.files || []).length ? el("div", { class: "msg-files" }, m.files.map((id) => {
        const im = libItem(id);
        return im ? el("button", { type: "button", class: "chat-file", title: im.name, onclick: () => openLightbox(im) }, libVisual(im))
          : el("span", { class: "muted" }, "(deleted file)");
      })) : null,
      m.content ? el("div", { class: "bubble" }, m.content) : null,
      msgActions(m, i));
  }
  const live = i === -1;
  const box = el("div", { class: "msg bot" + (live ? " live" : "") });
  if (m.thinking) {
    box.append(thinkingBox(m, live ? "live" : String(i), live));
  } else if (live && !m.content) {
    box.append(el("div", { class: "muted typing" }, waitLabel(m)));
  }
  C.mdMsg = live ? null : { m, i };
  if (m.content) box.append(el("div", { class: "md" }, md(m.content, live)));
  C.mdMsg = null;
  if (m.run_error) box.append(el("div", { class: "note warn" }, "Couldn't start the generation: " + m.run_error));
  if (m.run_skipped && !(m.runs || []).length) box.append(el("div", { class: "muted run-skipped" }, m.run_skipped));
  if ((m.runs || []).length) box.append(el("div", { class: "chat-runs" }, m.runs.map(chatRunCard)));
  if (m.error) box.append(el("div", { class: "note " + (m.error === "stopped" ? "warn" : "err") }, m.error === "stopped" ? "Stopped." : m.error));
  if (!live) box.append(el("div", { class: "msg-foot" }, m.model ? el("span", { class: "msg-meta" }, m.model) : null, msgActions(m, i)));
  return box;
}

// msgActions: copy, edit, retry, rewind, fork – hidden while an answer is being written
function msgActions(m, i) {
  if (C.live || i < 0) return null;
  const n = C.cur.messages.length;
  const isLast = i === n - 1;
  const b = (label, title, fn, cls) => el("button", { type: "button", class: "small ghost" + (cls ? " " + cls : ""), title, onclick: fn }, label);
  const acts = [];
  if (m.content) acts.push(b("Copy", "Copy this message", () => navigator.clipboard.writeText(m.content).then(() => toast("Copied"), () => toast("Copy failed", true))));
  if (m.role === "user") {
    acts.push(b("Edit", isLast ? "Change this message" : "Change this message – everything after it is replaced (use Fork to keep it)", () => { C.editing = i; renderChatLog(); }));
    if (isLast) acts.push(b("Get answer", "Ask the model to answer this message", () => sendChat({ retry: true }), "strong"));
  } else {
    acts.push(b("Retry", isLast ? "Write this answer again" : "Write this answer again – everything after it is replaced (use Fork to keep it)", () => retryAnswer(i)));
  }
  if (!isLast) acts.push(b("Fork", "Continue from here in a new chat; this one stays as it is", () => forkAt(i + 1)));
  return el("div", { class: "msg-actions" }, acts);
}

function editView(m, i) {
  const ta = el("textarea", { rows: 3 });
  ta.value = m.content || "";
  const send = () => editMessage(i, ta.value.trim(), m.files || []);
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(); }
    if (e.key === "Escape") { C.editing = null; renderChatLog(); }
  });
  setTimeout(() => { ta.focus(); ta.setSelectionRange(ta.value.length, ta.value.length); }, 0);
  return el("div", { class: "msg user editing" },
    (m.files || []).length ? el("div", { class: "msg-files" }, m.files.map((id) => { const im = libItem(id); return im ? el("div", { class: "chat-file", title: im.name }, libVisual(im)) : null; }).filter(Boolean)) : null,
    ta,
    el("div", { class: "msg-actions show" },
      el("span", { class: "muted" }, i === C.cur.messages.length - 1 ? "Replaces this message"
        : `Replaces this message and the ${C.cur.messages.length - 1 - i} after it – use Fork first to keep them`),
      el("button", { type: "button", class: "small ghost", onclick: () => { C.editing = null; renderChatLog(); } }, "Cancel"),
      el("button", { type: "button", class: "small primary", onclick: send }, "Send")));
}

async function forkAt(keep, quiet) {
  try {
    const ch = await api("POST", `/api/chats/${C.cur.id}/fork`, { keep });
    await loadChatList();
    await openChat(ch.id);
    if (!quiet) toast("Forked – the original chat is unchanged");
    return ch;
  } catch (e) { toast(e.message, true); return null; }
}

// retryAnswer writes answer i again in this chat; what came after it is replaced
async function retryAnswer(i) {
  try { C.cur = await api("POST", `/api/chats/${C.cur.id}/rewind`, { keep: i }); } catch (e) { toast(e.message, true); return; }
  renderChatLog();
  sendChat({ retry: true });
}

// editMessage replaces message i in this chat (and drops what came after it), then asks again; Fork is separate
async function editMessage(i, content, files) {
  if (!content && !files.length) return;
  C.editing = null;
  try { C.cur = await api("POST", `/api/chats/${C.cur.id}/rewind`, { keep: i }); } catch (e) { toast(e.message, true); renderChatLog(); return; }
  sendChat({ content, files });
}

// md renders a small, safe subset of Markdown (paragraphs, lists, headings, code, bold) without innerHTML.
function md(text, live) {
  const out = [];
  const lines = text.split("\n");
  for (let i = 0; i < lines.length;) {
    const line = lines[i];
    const fence = line.match(/^\s*```\s*([\w-]*)\s*$/);
    if (fence) {
      const body = [];
      i++;
      while (i < lines.length && !/^\s*```\s*$/.test(lines[i])) body.push(lines[i++]);
      const closed = i < lines.length;
      i++;
      out.push(codeBlock(fence[1].toLowerCase(), body.join("\n"), closed || !live));
      continue;
    }
    const h = line.match(/^\s*#{1,6}\s+(.*)$/);
    if (h) { out.push(el("h4", {}, inline(h[1]))); i++; continue; }
    if (/^\s*([-*•]|\d+[.)])\s+/.test(line)) {
      const ordered = /^\s*\d/.test(line);
      const list = el(ordered ? "ol" : "ul");
      while (i < lines.length && /^\s*([-*•]|\d+[.)])\s+/.test(lines[i])) {
        list.append(el("li", {}, inline(lines[i].replace(/^\s*([-*•]|\d+[.)])\s+/, ""))));
        i++;
      }
      out.push(list);
      continue;
    }
    if (!line.trim()) { i++; continue; }
    const para = [];
    while (i < lines.length && lines[i].trim() && !/^\s*```/.test(lines[i]) && !/^\s*#{1,6}\s/.test(lines[i]) && !/^\s*([-*•]|\d+[.)])\s+/.test(lines[i])) para.push(lines[i++]);
    const p = el("p");
    para.forEach((l, k) => { if (k) p.append(el("br")); p.append(...inline(l)); });
    out.push(p);
  }
  return out;
}

function inline(s) {
  return s.split(/(`[^`]+`|\*\*[^*]+\*\*)/g).filter(Boolean).map((part) =>
    part.startsWith("`") && part.endsWith("`") && part.length > 2 ? el("code", {}, part.slice(1, -1))
      : part.startsWith("**") && part.endsWith("**") && part.length > 4 ? el("strong", {}, part.slice(2, -2))
      : document.createTextNode(part));
}

function parseValues(body) {
  for (const t of [body, body.replace(/,\s*([}\]])/g, "$1")]) {
    try { const v = JSON.parse(t); if (v && typeof v === "object" && !Array.isArray(v)) return v; } catch { /* try next */ }
  }
  return null;
}

function codeBlock(lang, body, complete) {
  const values = lang === "flowbench" || lang === "json" ? parseValues(body) : null;
  if (lang === "flowbench" && !complete) return el("div", { class: "values writing" }, el("div", { class: "muted" }, "Writing the values…"), el("pre", {}, body));
  if (values && (lang === "flowbench" || Object.keys(values).some((k) => (runnableWf($("#chat-wf").value) || { inputs: [] }).inputs.some((i) => i.name === k)))) return valuesCard(values);
  return el("pre", {}, el("code", {}, body));
}

// blockWf: the workflow a values block is for – the one the model chose ("_workflow") or the preferred one
const blockWf = (values) => runnableWf(typeof values._workflow === "string" && values._workflow ? values._workflow : $("#chat-wf").value);

function valuesCard(values) {
  const wf = blockWf(values);
  const switched = typeof values._workflow === "string" && values._workflow && values._workflow !== $("#chat-wf").value;
  const rows = Object.entries(values).filter(([k]) => !k.startsWith("_")).map(([k, v]) => {
    const known = !wf || wf.inputs.some((i) => i.name === k && !isFileKind(i.kind));
    const long = typeof v === "string" && v.length > 50;
    return el("tr", { class: known ? "" : "unknown", title: known ? "" : "not a field of this workflow – ignored" },
      el("td", {}, k), el("td", { class: long ? "long" : "" }, typeof v === "string" ? v : JSON.stringify(v)));
  });
  if (Array.isArray(values._images)) rows.unshift(el("tr", {}, el("td", {}, "pictures"), el("td", {}, values._images.map((n) => "image " + n).join(", "))));
  if (values._count > 1) rows.unshift(el("tr", {}, el("td", {}, "variations"), el("td", {}, String(values._count))));
  const at = C.mdMsg; // the answer this card belongs to (null while it is being written)
  const ran = at && (at.m.runs || []).length;
  return el("div", { class: "values" },
    el("div", { class: "values-head" }, el("strong", {}, wf ? `Values for ${wf.name}` : `Workflow "${values._workflow || $("#chat-wf").value}" is not available`),
      switched && wf ? el("span", { class: "tag", title: "The assistant chose this workflow instead of the selected one" }, "chosen by the assistant") : null,
      el("span", { class: "spacer" }),
      at ? el("button", { class: "small" + (ran ? " ghost" : " primary"), disabled: !wf, title: ran ? "Generate once more with these values (new seed)" : "Generate with these values – the result appears here",
        onclick: (e) => generateFrom(at.i, e.currentTarget) }, ran ? "Generate again" : "Generate") : null,
      el("button", { class: "small ghost", onclick: () => { navigator.clipboard.writeText(JSON.stringify(values, null, 2)).then(() => toast("Copied"), () => toast("Copy failed", true)); } }, "Copy"),
      el("button", { class: "small ghost", disabled: !wf, title: wf ? "Fill the Generate form with these values (to edit them there)" : "This workflow isn't available", onclick: () => useValues(values) }, "Use in Generate")),
    el("table", { class: "kv" }, rows));
}

// generateFrom runs the values of answer i (again); the result appears under that answer
async function generateFrom(i, btn) {
  if (!C.cur || C.live) return;
  if (btn) btn.disabled = true;
  const chatId = C.cur.id;
  try {
    const res = await api("POST", `/api/chats/${chatId}/messages/${i}/run`);
    res.runs.forEach(upsertRun);
    if (C.cur && C.cur.id === chatId) { C.cur.messages[i] = res.message; renderChatLog(); }
    renderGallery();
  } catch (e) { toast(e.message, true); if (btn) btn.disabled = false; }
}

// chatRunCard shows a run started from the chat: progress while it runs, then the image/song (click = details)
function chatRunCard(id) {
  const r = S.runs.get(id);
  const box = el("div", { class: "chat-run", dataset: { chatrun: id } });
  if (!r) {
    box.append(el("div", { class: "chat-run-state muted" }, "Loading the result…"));
    if (!C.fetchingRun) C.fetchingRun = new Set();
    if (!C.fetchingRun.has(id)) {
      C.fetchingRun.add(id);
      api("GET", `/api/runs/${id}`).then((run) => { upsertRun(run); updateChatRun(run); })
        .catch(() => { box.replaceChildren(el("div", { class: "chat-run-state muted" }, "This result was deleted.")); })
        .finally(() => C.fetchingRun.delete(id));
    }
    return box;
  }
  box.dataset.sig = cardSig(r);
  const img = imgOutputs(r)[0], aud = audioOutputs(r)[0];
  if (img) {
    const pic = el("img", { src: `/files/runs/${r.id}/${img.thumb || img.file}`, alt: "", loading: "lazy" });
    pic.addEventListener("load", () => { if (C.follow) $("#chat-log").scrollTop = $("#chat-log").scrollHeight; });
    box.append(el("button", { type: "button", class: "chat-run-img", title: "Open (full size, settings, use as input …)", onclick: () => openRun(r.id) }, pic));
  } else if (aud) {
    box.append(el("div", { class: "chat-run-audio" }, waveBars(r.id, 40), audioPlayer(r, aud)));
  } else if (r.status === "running" || r.status === "queued") {
    box.append(el("div", { class: "chat-run-state" }, el("div", { class: "live", dataset: { live: r.id } }),
      el("div", { class: "bar" }, el("i", { dataset: { live: r.id } }))));
  } else {
    box.append(el("div", { class: "chat-run-state" + (r.status === "error" ? " err" : " muted") },
      r.status === "interrupted" ? "Stopped." : r.error || "No result."));
  }
  if (img || aud) {
    box.append(el("div", { class: "chat-run-meta" },
      el("span", { title: r.workflow }, [r.workflow, img ? `${img.width}×${img.height}` : fileExt(aud), dur(r)].filter(Boolean).join(" · ")),
      el("span", { class: "spacer" }),
      el("button", { type: "button", class: "small ghost", onclick: () => openRun(r.id) }, "Details")));
  }
  return box;
}

function updateChatRun(r) {
  for (const box of $$(`.chat-run[data-chatrun="${r.id}"]`)) {
    if (box.dataset.sig !== cardSig(r)) box.replaceWith(chatRunCard(r.id));
  }
  tick();
}

// useValues fills the target workflow's form with the values and the chat's attached files.
// chatImages numbers the conversation's images like the server does for the model ("image N"): with each message of
// the user first the results of the answer before it, then the images attached to it
function chatImages(msgs) {
  const out = [];
  msgs.forEach((m, i) => {
    if (m.role !== "user") return;
    const prev = msgs[i - 1];
    if (prev && prev.role === "assistant") for (const id of prev.runs || []) {
      const r = S.runs.get(id);
      const n = r && r.status === "done" ? (r.outputs || []).findIndex((o) => o.kind === "image") : -1;
      if (n >= 0) out.push({ run: r, n });
    }
    for (const id of m.files || []) { const im = libItem(id); if (im && itemKind(im) === "image") out.push({ lib: id }); }
  });
  return out;
}

async function useValues(values) {
  const wf = blockWf(values);
  if (!wf) { toast("This workflow isn't available", true); return; }
  const fs = formState(wf.name);
  const filled = [], skipped = [];
  for (const inp of wf.inputs) {
    if (isFileKind(inp.kind) || inp.kind === "seed" || !(inp.name in values)) continue;
    let v = values[inp.name];
    if (inp.kind === "int" || inp.kind === "float") {
      v = Number(v);
      if (!isFinite(v)) { skipped.push(inp.name); continue; }
      if (inp.kind === "int") v = Math.round(v);
      if (inp.min !== undefined) v = Math.max(inp.min, v);
      if (inp.max !== undefined) v = Math.min(inp.max, v);
    } else if (inp.kind === "bool") v = v === true || v === "true";
    else if (inp.kind === "select") {
      if (!(inp.options || []).includes(String(v))) { skipped.push(inp.name); continue; }
      v = String(v);
    } else v = typeof v === "string" ? v : JSON.stringify(v);
    fs.values[inp.name] = v;
    filled.push(inp.name);
  }
  // pictures: the ones the assistant chose ("_images"), else the most recent image for each required image input
  const imgs = chatImages((C.cur && C.cur.messages) || []);
  const imageInputs = wf.inputs.filter((i) => i.kind === "image");
  let picks = Array.isArray(values._images) ? values._images.map((n) => imgs[Number(n) - 1]).filter(Boolean)
    : imgs.slice(Math.max(0, imgs.length - imageInputs.filter((i) => !i.optional).length));
  for (const [k, inp] of imageInputs.entries()) {
    const p = picks[k];
    if (!p) continue;
    let id = p.lib;
    if (!id) { const im = await outputToLibrary(p.run, p.n); if (!im) continue; id = im.id; } // a result: into the library first
    fs.images[inp.name] = id;
    filled.push(inp.name);
  }
  // songs: the attached audio files, in order
  const songs = [];
  for (const m of (C.cur && C.cur.messages) || []) for (const id of m.files || []) { const im = libItem(id); if (im && itemKind(im) === "audio" && !songs.includes(id)) songs.push(id); }
  wf.inputs.filter((i) => i.kind === "audio").forEach((inp, k) => { if (songs[k]) { fs.images[inp.name] = songs[k]; filled.push(inp.name); } });
  if (C.cur) fs.chat = C.cur.id; // runs from this form can be refined in the same chat
  saveForms();
  S.wf = wf.name;
  store.set("wf", S.wf);
  $("#wf-select").value = S.wf;
  showView("generate");
  renderForm();
  toast(`Filled ${filled.join(", ") || "nothing"}${skipped.length ? ` · skipped ${skipped.join(", ")} (invalid)` : ""} – review and press Run`, !filled.length);
}

// ---- sending and following ----
// The server writes the answer as a background job: leaving the tab, switching chats or a dropped connection only ends
// our stream of it – coming back re-attaches. Only the Stop button stops it.
function beginLive(chatId) {
  C.live = { role: "assistant", content: "", thinking: "", model: $("#chat-model").value, started: Date.now(), firstAt: 0, contentAt: 0, pieces: 0 };
  C.liveFor = chatId;
  clearInterval(C.liveTimer);
  C.liveTimer = setInterval(() => { if (C.live) updateLive(); }, 1000); // keeps the seconds counting
  chatHint();
}

// detach stops following (not the answer itself) – used when another chat is opened
function detach() {
  if (C.reader) { C.reader.abort(); C.reader = null; }
  C.live = null; C.liveFor = null;
  clearInterval(C.liveTimer); C.liveTimer = null;
  chatHint();
}

// readAnswer reads the job's NDJSON stream into C.live; true when the answer is finished
async function readAnswer(res, ctl) {
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let buf = "", last = Date.now(), finished = false, frame = 0;
  const redraw = () => { if (!frame) frame = requestAnimationFrame(() => { frame = 0; updateLive(); }); };
  // the server pings every 10 s; silence for 25 s means the connection is gone (e.g. a phone in the background)
  const watch = setInterval(() => { if (Date.now() - last > 25000) { ctl.stale = true; ctl.abort(); } }, 5000);
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      last = Date.now();
      buf += dec.decode(value, { stream: true });
      let nl;
      while ((nl = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, nl).trim();
        buf = buf.slice(nl + 1);
        if (!line || !C.live) continue;
        const ev = JSON.parse(line);
        const L = C.live;
        if (ev.type === "snapshot") {
          L.thinking = ev.thinking || ""; L.content = ev.content || ""; L.model = ev.model || L.model; L.revising = ev.revising || ""; L.pieces = ev.pieces || 0;
          if (ev.started) L.started = Date.parse(ev.started);
          L.firstAt = ev.first_at ? Date.parse(ev.first_at) : 0;
          L.contentAt = ev.content_at ? Date.parse(ev.content_at) : 0;
        } else if (ev.type === "thinking") { L.pieces++; L.thinking += ev.text; if (!L.firstAt) L.firstAt = Date.now(); }
        else if (ev.type === "content") { L.pieces++; L.content += ev.text; if (!L.firstAt) L.firstAt = Date.now(); if (!L.contentAt) L.contentAt = Date.now(); }
        else if (ev.type === "reset") { L.thinking = ""; L.content = ""; L.firstAt = 0; L.contentAt = 0; L.revising = ev.text || "checking"; $$(".msg.live .md, .msg.live .thinking").forEach((n) => n.remove()); }
        else if (ev.type === "done") finished = true;
        else if (ev.type === "error") { finished = true; if (ev.error !== "stopped") toast(ev.error, true); }
        redraw();
      }
    }
  } finally { clearInterval(watch); }
  return finished;
}

// attach follows the answer being written for a chat, reconnecting until it is finished
async function attach(chatId) {
  for (let attempt = 0; attempt < 40; attempt++) {
    if (!C.cur || C.cur.id !== chatId || C.reader) return;
    const ctl = new AbortController();
    C.reader = ctl;
    let finished = false;
    try {
      const res = await fetch(`/api/chats/${chatId}/live`, { signal: ctl.signal, headers: { "X-Flowbench": "1" } });
      if (res.status === 204) finished = true;
      else if (res.ok) { if (!C.live) beginLive(chatId); finished = await readAnswer(res, ctl); }
    } catch (e) {
      if (e.name === "AbortError" && !ctl.stale) { if (C.reader === ctl) C.reader = null; return; } // we left this chat
    }
    if (C.reader === ctl) C.reader = null;
    if (finished) break;
    await new Promise((r) => setTimeout(r, Math.min(5000, 500 * (attempt + 1))));
  }
  await finishLive(chatId);
}

// finishLive shows what the server saved (also a partial or failed answer)
async function finishLive(chatId) {
  if (!C.cur || C.cur.id !== chatId) return;
  try { C.cur = await api("GET", `/api/chats/${chatId}`); } catch { /* keep */ }
  if (C.cur.writing) { attach(chatId); return; } // still going (we gave up re-connecting too early)
  C.live = null; C.liveFor = null;
  clearInterval(C.liveTimer); C.liveTimer = null;
  if (C.openThink.delete("live")) C.openThink.add(String(C.cur.messages.length - 1));
  if ((C.cur.messages[C.cur.messages.length - 1] || {}).runs) loadLibrary(); // results used as inputs land in the library
  refreshChatStatus();
  chatHint();
  renderChatLog();
  loadChatList();
}

async function sendChat(opts) {
  if (C.live || C.sending) return;
  const m = chatModel();
  if (!m) { toast("No model available", true); return; }
  const retry = !!(opts && opts.retry);
  const given = opts && opts.content !== undefined;
  const content = retry ? "" : given ? opts.content : $("#chat-input").value.trim();
  const files = retry ? [] : given ? opts.files || [] : [...C.files];
  if (!retry && !content && !files.length) return;
  const workflow = $("#chat-wf").value;
  C.sending = true;
  chatHint();
  if (!C.cur) {
    try { C.cur = await api("POST", "/api/chats", { model: m.name, workflow }); } catch (e) { toast(e.message, true); C.sending = false; chatHint(); return; }
    store.set("chat", C.cur.id);
  }
  const chatId = C.cur.id;
  C.editing = null;
  if (!retry) {
    C.cur.messages.push({ role: "user", content, files });
    if (!given) { $("#chat-input").value = ""; C.fitInput && C.fitInput(); C.files = []; renderChatFiles(); }
  }
  beginLive(chatId);
  renderChatLog(true);
  const ctl = new AbortController();
  C.reader = ctl;
  let finished = false;
  try {
    const res = await fetch(`/api/chats/${chatId}/messages`, {
      method: "POST", signal: ctl.signal,
      headers: { "X-Flowbench": "1", "Content-Type": "application/json" },
      body: JSON.stringify({ content, files, model: m.name, workflow, think: $("#chat-think").checked, generate: $("#chat-gen").checked }),
    });
    if (!res.ok) { let d = null; try { d = await res.json(); } catch { /* */ } throw new Error((d && d.error) || res.statusText); }
    loadChatList();
    finished = await readAnswer(res, ctl);
  } catch (e) {
    if (e.name === "AbortError" && !ctl.stale) { C.sending = false; if (C.reader === ctl) C.reader = null; return; } // we left this chat; the answer goes on
    if (e.name !== "AbortError") toast(e.message, true);
  }
  C.sending = false;
  if (C.reader === ctl) C.reader = null;
  if (finished) await finishLive(chatId); else attach(chatId);
}

$("#chat-send").addEventListener("click", () => {
  if (C.live && C.liveFor) api("POST", `/api/chats/${C.liveFor}/stop`).catch((e) => toast(e.message, true));
  else sendChat();
});
// the input grows with its text (up to a limit), like a chat app
{
  const ta = $("#chat-input");
  // measured only while visible (a hidden tab measures 0); a scrollbar only once the text is taller than the limit
  const fit = () => {
    if (!ta.offsetParent) return;
    ta.style.height = "auto";
    const h = ta.scrollHeight;
    ta.style.height = Math.min(h, 240) + "px";
    ta.style.overflowY = h > 241 ? "auto" : "hidden";
  };
  ta.addEventListener("input", fit);
  C.fitInput = fit;
}
// back from another app/tab: pick up an answer that was written meanwhile
document.addEventListener("visibilitychange", async () => {
  if (document.hidden || !C.cur || !$("#view-chat").classList.contains("active") || C.reader || C.sending) return;
  let ch;
  try { ch = await api("GET", `/api/chats/${C.cur.id}`); } catch { return; }
  if (!C.cur || ch.id !== C.cur.id || C.reader) return;
  if (ch.writing) { if (!C.live) beginLive(ch.id); attach(ch.id); }
  else if (C.live || ch.messages.length !== C.cur.messages.length) finishLive(ch.id);
});
$("#chat-new").addEventListener("click", () => newChat(S.wf || $("#chat-wf").value));
$("#chat-input").addEventListener("keydown", (e) => {
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); sendChat(); }
});
$("#chat-input").addEventListener("paste", async (e) => {
  const files = [...(e.clipboardData && e.clipboardData.files) || []].filter((f) => fileMatches(f, "image"));
  if (!files.length) return;
  e.preventDefault();
  addChatFiles(await uploadImages(files, "chat", "chat"));
});
// the whole conversation (log + input) takes dropped images; a counter keeps the overlay from flickering over children
{
  const zone = $(".chat-main");
  let depth = 0;
  const hasFiles = (e) => [...(e.dataTransfer && e.dataTransfer.types) || []].includes("Files");
  zone.addEventListener("dragenter", (e) => { if (!hasFiles(e)) return; e.preventDefault(); depth++; zone.classList.add("drag"); });
  zone.addEventListener("dragover", (e) => { if (!hasFiles(e)) return; e.preventDefault(); e.dataTransfer.dropEffect = "copy"; });
  zone.addEventListener("dragleave", () => { if (--depth <= 0) { depth = 0; zone.classList.remove("drag"); } });
  zone.addEventListener("drop", async (e) => {
    if (!hasFiles(e)) return;
    e.preventDefault(); depth = 0; zone.classList.remove("drag");
    const all = [...e.dataTransfer.files];
    const imgs = all.filter((f) => fileMatches(f, "image"));
    if (imgs.length < all.length) toast("Only images can be attached here – the models can't hear audio", true);
    if (imgs.length) addChatFiles(await uploadImages(imgs, "chat", "chat"));
  });
}
// a file dropped next to a drop zone must not make the browser leave the page to show it
addEventListener("dragover", (e) => { if ([...(e.dataTransfer && e.dataTransfer.types) || []].includes("Files")) e.preventDefault(); });
addEventListener("drop", (e) => { if (!e.defaultPrevented) e.preventDefault(); });
$("#chat-attach").addEventListener("click", () => openPicker("this idea", "image", (im) => addChatFiles([im]), { multi: true, set: "chat" }));
$("#chat-model").addEventListener("change", () => {
  store.set("chatModel", $("#chat-model").value);
  chatHint();
  if (C.cur && !C.live) api("PATCH", `/api/chats/${C.cur.id}`, { model: $("#chat-model").value }).catch(() => {});
});
$("#chat-wf").addEventListener("change", () => {
  chatHint();
  if (C.cur && !C.live) api("PATCH", `/api/chats/${C.cur.id}`, { workflow: $("#chat-wf").value }).then((c) => { C.cur.workflow = c.workflow; renderChatLog(); loadChatList(); }).catch(() => {});
  else renderChatLog();
});
$("#chat-think").addEventListener("change", () => store.set("chatThink", $("#chat-think").checked));
$("#chat-gen").addEventListener("change", () => store.set("chatGen", $("#chat-gen").checked));

// refineInChat talks about a result with the prompt assistant: in the chat that wrote its values if there is one,
// else in a new chat. A generated image goes along (the models can see images, not hear songs), plus the values used.
async function refineInChat(r, n) {
  const o = (r.outputs || [])[n];
  let im = null;
  if (o && o.kind === "image") {
    try { im = await api("POST", `/api/runs/${r.id}/outputs/${n}/library`, { set: "chat" }); await loadLibrary(); } catch (e) { toast(e.message, true); }
  }
  const vals = Object.entries(r.values || {}).filter(([k]) => !/seed/i.test(k)).map(([k, v]) => `${k}: ${typeof v === "string" ? v : JSON.stringify(v)}`).join("\n");
  const chatId = r.chat || store.get("runChat", {})[r.id];
  closeModal();
  showView("chat");
  if (chatId && C.list.some((c) => c.id === chatId)) {
    await openChat(chatId);
    if (runnableWf(r.workflow)) $("#chat-wf").value = r.workflow;
    C.files = im ? [im.id] : [];
    renderChatFiles();
    $("#chat-input").value = `Here is the result${im ? " (attached)" : ""}. It was made with these values (I may have edited them):\n${vals}\n\nWhat I'd like to change: `;
  } else {
    await newChat(r.workflow, `This is a result of "${r.workflow}"${im ? " (attached)" : ""} made with:\n${vals}\n\nWhat I'd like to change: `, im ? [im.id] : []);
  }
  const ta = $("#chat-input");
  ta.focus();
  ta.setSelectionRange(ta.value.length, ta.value.length);
}

// ---------- live events ----------
function connectEvents() {
  const es = new EventSource("/api/events");
  es.addEventListener("run", (e) => {
    const r = JSON.parse(e.data);
    const prev = S.runs.get(r.id);
    upsertRun(r);
    renderGallery();
    updateChatRun(r);
    if (prev && prev.status !== r.status && (r.status === "done" || r.status === "error")) refreshStatus();
    if (S.modalRun === r.id && prev && (prev.status !== r.status || (prev.outputs || []).length !== (r.outputs || []).length)) openRun(r.id);
  });
  es.addEventListener("run_deleted", (e) => { const { id } = JSON.parse(e.data); S.runs.delete(id); S.sel.delete(id); renderGallery(); });
  es.addEventListener("queue", () => refreshStatus());
  es.addEventListener("open", () => loadRuns());
}

// ---------- start ----------
(async function init() {
  $("#filter-wf").checked = store.get("filterWf", false);
  try {
    S.me = await api("GET", "/api/me");
  } catch (e) {
    toast("Not signed in: " + e.message, true);
    return;
  }
  applyRole();
  const allowed = (v) => v === "generate" || v === "library" || (v === "chat" && S.me.chat) || (S.me.admin && (v === "workflows" || (v === "users" && S.me.multi_user)));
  const first = S.me.chat ? "chat" : "generate"; // Assist is the first tab when it is enabled
  const startView = allowed(store.get("view", first)) ? store.get("view", first) : first;
  showView(startView); // right away, so the remembered tab doesn't flash in late
  await Promise.all([loadLibrary(), loadWorkflows(), loadRuns()]);
  renderForm();
  if (S.me.chat) await initChat();
  showView(startView);
  refreshStatus();
  setInterval(refreshStatus, 15000);
  setInterval(tick, 1000);
  setInterval(() => { $$(".card", $("#gallery")).forEach((c) => { c.dataset.sig = ""; }); renderGallery(); }, 60000); // refresh "x min ago"
  connectEvents();
})();
