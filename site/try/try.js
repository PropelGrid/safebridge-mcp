// Everything this page needs is fetched when it opens. A file you choose is only handed to a worker in this tab.
const $ = (id) => document.getElementById(id);
const MAX = 40 * 1024 * 1024, ROWS = 1000;
const status = $("status"), READY = "Ready. Your file is read in this tab and never uploaded. Turn off your Wi-Fi first if you want proof.";
const BROKEN = "The checker did not load. Check your connection and reload the page.";
let worker, clock, shown = [], filter = "", opened = 0;

const text = async (url) => { const r = await fetch(url); if (!r.ok) throw new Error(url); return r.text(); };
const loaded = (async () => {
  const [exec, run, wasm] = await Promise.all([text("/try/wasm_exec.js"), text("/try/worker.js"), fetch("/try/try.wasm")]);
  if (!wasm.ok) throw new Error("try.wasm");
  const samples = {};
  for (const name of ["billing-swagger2.json", "claims.wsdl"]) samples[name] = await text("/try/" + name);
  return { module: await WebAssembly.compile(await wasm.arrayBuffer()), code: URL.createObjectURL(new Blob([exec, "\n", run], { type: "text/javascript" })), samples };
})();
loaded.then(() => { if (!opened) say(READY, true); }, () => say(BROKEN));

function say(message, ready = false) { status.textContent = message; status.classList.toggle("ready", ready); }

// One file at a time: opening another stops the one before.
async function check(name, size, read) {
  const turn = ++opened;
  worker?.terminate();
  clearTimeout(clock);
  $("result").hidden = $("problem").hidden = true;
  if (size > MAX) return problem("This file is over 40 MB, which is more than this page can read. The command-line version has no such limit.");
  say(`Reading ${name}.`);
  let kit, bytes;
  try { kit = await loaded; } catch { if (turn === opened) say(BROKEN); return; }
  try { bytes = await read(); } catch { if (turn === opened) problem("Your browser could not read this. Choose a single file, not a folder."); return; }
  if (turn !== opened) return;
  worker = new Worker(kit.code);
  const failed = () => { if (turn === opened) { clearTimeout(clock); worker.terminate(); problem("The checker gave up on this file. It may be too large or too deeply nested for a browser tab."); } };
  clock = setTimeout(failed, 180_000);
  worker.onerror = failed;
  worker.onmessage = ({ data }) => {
    if (turn !== opened) return;
    if (data.crashed) return failed();
    if (data.ready) return worker.postMessage({ name, bytes }, [bytes]);
    clearTimeout(clock);
    worker.terminate();
    data.result.error ? problem(data.result.error) : show(name, data.result);
  };
  worker.postMessage({ module: kit.module });
}

function problem(message) {
  say(READY, true);
  $("problem").querySelector("pre").textContent = message;
  reveal($("problem"));
}

function reveal(section) {
  section.hidden = false;
  section.focus({ preventScroll: true });
  section.scrollIntoView({ block: "start", behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });
}

const kind = (t) => (t.read ? "read" : t.rollback ? "back" : "stuck");
const LABEL = { read: "only read", back: "can change data, with a draft way back", stuck: "can change data, no way back found" };
const el = (tag, content, cls) => { const e = document.createElement(tag); if (cls) e.className = cls; e.append(...[content].flat()); return e; };
const plural = (n, one, many = one + "s") => `${n.toLocaleString("en")} ${n === 1 ? one : many}`;

function show(name, r) {
  say(READY, true);
  const count = { read: 0, back: 0, stuck: 0 };
  shown = r.tools.map((t) => {
    const k = kind(t);
    count[k]++;
    return { k, t, find: `${t.name} ${t.op}`.toLowerCase() };
  });
  const writes = count.back + count.stuck;
  $("name").textContent = name;
  $("sum").textContent = `${r.format}. ${plural(r.tools.length, "operation")}: ${count.read.toLocaleString("en")} only read and ${writes.toLocaleString("en")} can change data.`;
  $("split").replaceChildren(...Object.keys(count).filter((k) => count[k]).map((k) => {
    const b = el("button", [el("b", count[k].toLocaleString("en")), LABEL[k]], k);
    b.type = "button";
    b.style.setProperty("--n", count[k]);
    b.setAttribute("aria-pressed", "false");
    b.onclick = () => { filter = filter === k ? "" : k; for (const o of $("split").children) o.setAttribute("aria-pressed", String(o === b && !!filter)); list(); };
    return b;
  }));
  const order = { stuck: 0, back: 1, read: 2 };
  shown.sort((a, b) => order[a.k] - order[b.k]);
  filter = $("find").value = "";
  list();
  fill("left", r.leftOut, (n) => n);
  if (r.leftOut) $("left").firstElementChild.textContent = `${plural(r.leftOut.length, "note")} on what was left out, and why`;
  fill("keys", r.credentials, (c) => `${c.name}, sent in the ${c.in === "query" ? "address" : "headers"}`);
  $("cname").textContent = /^[\w.-]+$/.test(name) && !name.startsWith("-") ? name : "your-api.json";
  reveal($("result"));
}

function row({ k, t }) {
  const plan = el("div", []);
  if (!t.read) plan.append(el("dl", [el("dt", "Look first"), el("dd", t.snapshot || "No matching read found"), el("dt", "Way back"), el("dd", t.rollback || "None found")]));
  for (const w of t.warnings ?? []) plan.append(el("small", w));
  return el("li", [el("div", [el("code", t.op), el("small", t.name)]), plan], k);
}

function fill(id, items, line) {
  $(id).hidden = !items?.length;
  $(id).open = false;
  $(id).querySelector("ul").replaceChildren(...(items ?? []).slice(0, ROWS).map((i) => el("li", line(i))));
}

function list() {
  const q = $("find").value.trim().toLowerCase();
  const match = shown.filter((s) => (!filter || s.k === filter) && s.find.includes(q));
  $("tools").replaceChildren(...match.slice(0, ROWS).map(row));
  $("none").hidden = match.length > 0 && match.length <= ROWS;
  $("none").textContent = match.length ? `Showing the first ${ROWS.toLocaleString("en")} of ${match.length.toLocaleString("en")}. Search to find the rest.` : "No operation matches.";
}

const open = (file) => { if (file) check(file.name, file.size, () => file.arrayBuffer()); };
const openText = (name, s) => { const b = new TextEncoder().encode(s).buffer; check(name, b.byteLength, () => b); };

$("find").oninput = list;
$("file").onchange = (e) => { open(e.target.files[0]); e.target.value = ""; };
for (const b of document.querySelectorAll("[data-sample]")) b.onclick = async () => { try { openText(b.dataset.sample, (await loaded).samples[b.dataset.sample]); } catch { /* the status line already says why */ } };
for (const b of document.querySelectorAll("[data-copy]")) b.onclick = async () => {
  try { await navigator.clipboard.writeText($(b.dataset.copy).textContent); b.textContent = "Copied"; }
  catch { getSelection().selectAllChildren($(b.dataset.copy)); b.textContent = "Selected"; }
  setTimeout(() => { b.textContent = "Copy"; }, 2000);
};
addEventListener("dragover", (e) => { e.preventDefault(); $("drop").classList.add("over"); });
addEventListener("dragleave", (e) => { if (!e.relatedTarget) $("drop").classList.remove("over"); });
const take = (data) => { const s = data.getData("text/plain"); if (data.files[0]) open(data.files[0]); else if (s.trim()) openText("pasted-api", s); };
addEventListener("drop", (e) => { $("drop").classList.remove("over"); if (e.target === $("find") && !e.dataTransfer.files.length) return; e.preventDefault(); take(e.dataTransfer); });
addEventListener("paste", (e) => {
  if (e.target.closest?.("input[type=search]")) return;
  take(e.clipboardData);
});
