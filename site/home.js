// The names on this page live in grid.json. Each industry's text is one small file in parts/, fetched when it is first asked for.
const $ = (id) => document.getElementById(id), scene = $("scene"), parts = new Map();
const still = matchMedia("(prefers-reduced-motion: reduce)").matches, wide = matchMedia("(min-width: 1001px)");
const esc = (s) => String(s).replace(/[&<>"]/g, (c) => `&#${c.charCodeAt(0)};`);
const get = async (url) => { const r = await fetch(url); if (!r.ok) throw new Error(url); return r.json(); };
const BLADE = "M10-9C38-24 56-50 53-86 72-76 86-58 91-34 64-38 36-24 16 5z";
const JET = "M46 0C36-6 20-8 6-8L-20-36H-32L-20-8-36-7-46-18H-54L-48 0-54 18H-46L-36 7-20 8-32 36H-20L6 8C20 8 36 6 46 0z";
let grid, here, flight = 0, paused = false;

// Where things stand. Every industry stands on one raised platform, which is PropelGrid, and no industry feeds another.
// Depth 0 is the back of the platform and 1 is the front. The patterns repeat, so industries can be added or removed.
const DEPTH = [0.3, 0.95, 0.05, 0.7, 0.2, 1], RISE = [34, 0, 58, 12, 26, 4], SHIFT = [0, 6, -8, 10, 0, -4];
function layout(fans, tiles) {
  const big = wide.matches, spread = (n, a, b) => Array.from({ length: n }, (_, i) => (n > 1 ? a + (i * (b - a)) / (n - 1) : (a + b) / 2));
  const place = (cols, x, y, w, h, gap) => Array.from({ length: tiles }, (_, i) => ({ x: x + (i % cols) * (w + gap), y: y + Math.floor(i / cols) * (h + gap), w, h, gap, low: i >= cols }));
  const cols = big ? Math.ceil(tiles / 2) : 2, rows = Math.ceil(tiles / cols);
  const L = big
    ? { box: [1440, 860], fit: "xMidYMax meet", fs: 18, k: 1, x: [36, 1404], inset: 84, back: 584, edge: 672, foot: 806, lip: 14, title: [84, 734], tiles: place(cols, 460, 694, (900 - 14 * (cols - 1)) / cols, 42, 12), jets: [[1130, 150], [905, 105], [960, 285], [1255, 300]] }
    : { box: [390, 566 + rows * 46 + 88], fit: "xMidYMid meet", fs: 14, k: 0.62, x: [6, 384], inset: 24, back: 462, edge: 540, foot: 552 + rows * 46 + 58, lip: 8, title: [20, 552 + rows * 46 + 24], tiles: place(2, 18, 554, 171, 34, 12), jets: [[215, 62], [80, 110], [312, 136], [150, 184]] };
  L.fans = spread(fans, big ? 540 : 56, big ? 1310 : 330).map((x, i) => {
    const d = big ? DEPTH[i % 6] : i % 2, r = big ? 52 + d * 14 : 28 + d * 5, rise = big ? RISE[i % 6] : [94, 6, 70, 0, 86, 12][i % 6];
    const base = L.back + (big ? 16 : 14) + d * (L.edge - L.back - (big ? 30 : 26));
    return { x: x + (big ? SHIFT[i % 6] : 0), base, r, y: base - r - L.fs * 2.3 - rise - 8 };
  });
  return L;
}

const fan = (r, n = 11) => `<circle class="rim" r="${r}"/><g class="turn"><g class="blades" transform="scale(${(r - 6) / 98})">${Array.from({ length: n }, (_, i) => `<path d="${BLADE}" transform="rotate(${(i * 360) / n})"/>`).join("")}</g><circle class="nose" r="${r * 0.24}"/><path d="M0 0C${r * 0.02} ${-r * 0.12} ${r * 0.16} ${-r * 0.1} ${r * 0.15} ${r * 0.03}S${-r * 0.02} ${r * 0.2} ${-r * 0.13} ${r * 0.1}" fill="none" stroke="#15162b" stroke-width="${r * 0.05}" stroke-linecap="round"/></g>`;

const sign = (name, { r, fs }) => { const w = name.length * fs * 0.52 + fs * 1.2; return `<rect x="${-w / 2}" y="${r + fs * 0.7}" width="${w}" height="${fs * 1.6}" rx="4" fill="#15162b"/><text y="${r + fs * 1.85}" text-anchor="middle">${esc(name)}</text>`; };

function draw() {
  const fields = Object.entries(grid.industries), comps = Object.entries(grid.components), L = layout(fields.length, comps.length);
  const { x: hx, y: hy, r: hr, base } = L.fans[fields.findIndex(([k]) => k === here)], uses = (parts.get(here)?.uses ?? []).map((u) => u.component), bus = L.edge + (wide.matches ? 11 : 7);
  const way = (x) => (x < hx - 20 ? -1 : 1); // jets left of the fan bank left
  const feed = comps.map(([k], i) => { const t = L.tiles[i]; if (!uses.includes(k)) return ""; return `M${t.low ? `${t.x + t.w} ${t.y + t.h / 2}h${t.gap / 2}` : `${t.x + t.w / 2} ${t.y}`}V${bus}H${hx}V${hy + hr}`; }).join("");
  const names = [grid.industries[here].app, ...uses.slice(0, L.jets.length - 1).map((k) => grid.components[k].name)];
  scene.setAttribute("viewBox", `0 0 ${L.box.join(" ")}`);
  scene.setAttribute("preserveAspectRatio", L.fit);
  scene.style.setProperty("--fs", L.fs + "px");
  scene.innerHTML = `
    ${wide.matches ? `<path fill="#fff" fill-opacity=".55" d="M660 250c8-30 48-34 64-10 24-16 58-2 56 24h-140c0-10 8-16 20-14zM1290 130c8-30 48-34 64-10 24-16 58-2 56 24h-140c0-10 8-16 20-14z"/>` : ""}
    <path d="M${L.x[0] - 26 * L.k} ${L.foot + 26 * L.k}L${L.x[0] + 30 * L.k} ${L.foot - 20 * L.k}H${L.x[1] - 30 * L.k}L${L.x[1] + 26 * L.k} ${L.foot + 26 * L.k}z" fill="#c98f00"/>
    <path d="M${L.x[0]} ${L.edge}L${L.x[0] + L.inset} ${L.back}H${L.x[1] - L.inset}L${L.x[1]} ${L.edge}z" fill="#565a86"/>
    <path d="${[0.34, 0.68].map((q) => `M${L.x[0] + L.inset * (1 - q)} ${L.back + (L.edge - L.back) * q}H${L.x[1] - L.inset * (1 - q)}`).join("")}${Array.from({ length: 9 }, (_, i) => { const q = (i + 1) / 10, w = L.x[1] - L.x[0]; return `M${L.x[0] + w * q} ${L.edge}L${L.x[0] + L.inset + (w - 2 * L.inset) * q} ${L.back}`; }).join("")}" stroke="#6d719f" stroke-width="${2 * L.k}"/>
    <path d="M${L.x[0]} ${L.edge}H${L.x[1]}V${L.foot}H${L.x[0]}z" fill="#15162b"/><path d="M${L.x[0]} ${L.edge}H${L.x[1]}v${4 * L.k}H${L.x[0]}z" fill="#8a8fc0"/><path d="M${L.x[0]} ${L.foot - L.lip}H${L.x[1]}v${L.lip}H${L.x[0]}z" fill="#090a17"/>
    <path id="feed" d="${feed}" stroke-width="${wide.matches ? 5 : 3.5}"/>
    <text class="deck" x="${L.title[0]}" y="${L.title[1]}">PropelGrid</text><text x="${L.title[0]}" y="${L.title[1] + L.fs * 1.6}">The platform every app draws on</text>
    ${comps.map(([k, c], i) => { const t = L.tiles[i]; return `<g class="tile${uses.includes(k) ? " used" : ""}"><rect class="under" x="${t.x}" y="${t.y + 5 * L.k}" width="${t.w}" height="${t.h}" rx="5"/><g><rect x="${t.x}" y="${t.y}" width="${t.w}" height="${t.h}" rx="5"/><text x="${t.x + t.w / 2}" y="${t.y + t.h / 2 + L.fs * 0.35}" text-anchor="middle">${esc(c.name)}</text></g></g>`; }).join("")}
    <g id="trails" fill="none" stroke="#fff" stroke-linecap="round">${L.jets.map(([x, y], i) => `<path stroke-width="${(i ? 9 : 17) * L.k}" d="M${hx} ${hy}C${hx + (x - hx) * 0.28} ${hy - (hy - y) * 0.5} ${x - way(x) * 190 * L.k} ${y + 74 * L.k} ${x - way(x) * 20 * L.k} ${y}"/>`).join("")}</g>
    ${[...L.fans].sort((p, q) => p.base - q.base).map(({ x, y, r, base }) => `<g transform="translate(${x} ${y})"><ellipse cx="${r * 0.3}" cy="${base - y + 2}" rx="${r * 0.75}" ry="${r * 0.15}" fill="#3b3e63"/><ellipse cy="${base - y}" rx="${r * 0.34}" ry="${r * 0.1}" fill="#15162b"/><path d="M0 0V${base - y}" stroke="#15162b" stroke-width="${r * 0.24}"/></g>`).join("")}
    <path class="lit" d="M${hx} ${hy}V${base}" stroke-width="${hr * 0.08}"/>
    ${fields.map(([k, f], i) => { const { x, y, r } = L.fans[i]; return `<g class="fan${k === here ? " here" : ""}" data-k="${esc(k)}" tabindex="0" role="button" aria-pressed="${k === here}" aria-label="${esc(f.name)}" transform="translate(${x} ${y})"><circle class="ring" r="${r + 9 * Math.sqrt(L.k)}"/>${fan(r)}${sign(f.name, { r, fs: L.fs })}</g>`; }).join("")}
    <g id="jets" pointer-events="none">${names.map((n, i) => `<g class="jet${i ? "" : " lead"}"><path d="${JET}" fill="${i ? "#15162b" : "#e2231a"}"/><text text-anchor="middle" y="${(i ? 42 : 76) * L.k + (wide.matches ? 6 : 8)}">${esc(n)}</text></g>`).join("")}</g>`;
  fly(L);
}

function fly(L) {
  const mine = ++flight, trails = [...$("trails").children], jets = [...$("jets").children], start = performance.now(), len = trails.map((t) => t.getTotalLength());
  for (const t of trails) t.style.opacity = 0;
  const frame = (now) => {
    if (mine !== flight) return;
    const t = still ? 9e3 : now - start;
    jets.forEach((g, i) => {
      const u = Math.min(1, Math.max(0, (t - 350 - i * 170) / 1700)), e = 1 - (1 - u) ** 3, s = len[i] * e;
      const a = trails[i].getPointAtLength(s), b = trails[i].getPointAtLength(Math.max(0, s - 3)), bob = still ? 0 : Math.sin(now / 900 + i * 1.7) * 4 * L.k * e;
      const turn = u ? (Math.atan2(a.y - b.y, a.x - b.x) * 180) / Math.PI : -90, size = (i ? 0.62 : 1.25) * L.k * (0.35 + 0.65 * e);
      trails[i].style.strokeDasharray = `${s} ${len[i]}`; trails[i].style.opacity = u ? 0.95 : 0;
      g.setAttribute("transform", `translate(${a.x} ${a.y + bob})`); g.style.opacity = u ? 1 : 0;
      g.firstChild.setAttribute("transform", `rotate(${turn}) scale(${size})`); g.lastChild.style.opacity = Math.max(0, e * 4 - 3);
    });
    if (!still && !(paused && t > 2600)) requestAnimationFrame(frame);
  };
  requestAnimationFrame(frame);
}

async function pick(k, focus) {
  here = k;
  try { if (!parts.has(k)) parts.set(k, await get(`/parts/${k}.json`)); }
  catch { if (here === k) $("plan").textContent = "This part did not load. Pick it again to retry."; return; }
  if (here !== k) return;
  const f = grid.industries[k], p = parts.get(k);
  $("plan").innerHTML = `<div><small>Example for ${esc(f.name.toLowerCase())}</small><h2>${esc(f.app)}</h2><p>${esc(p.grounded)}</p></div><ul>${p.uses.map((u) => { const c = grid.components[u.component]; return `<li><b>${esc(c.name)}</b><small>${esc(c.state)}</small><p>${esc(u.how)}</p></li>`; }).join("")}</ul>`;
  draw();
  if (focus) scene.querySelector(`[data-k="${k}"]`).focus();
}

scene.onclick = (e) => { const f = e.target.closest(".fan"); if (f) pick(f.dataset.k); };
scene.onkeydown = (e) => { const f = e.target.closest(".fan"); if (f && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); pick(f.dataset.k, true); } };
$("pause").onclick = (e) => { paused = !paused; e.target.setAttribute("aria-pressed", paused); document.body.classList.toggle("paused", paused); if (!paused && grid) draw(); };
get("/grid.json").then((g) => { grid = g; wide.onchange = draw; return pick(Object.keys(g.industries)[0]); }).catch(() => { $("plan").textContent = "The picture did not load. Reload the page to try again."; });
