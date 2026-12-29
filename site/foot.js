// Keeps the year in the footer current. The year written in the page is what shows if this never runs.
for (const el of document.querySelectorAll("[data-year]")) el.textContent = new Date().getFullYear();

// The social links live in social.json. One appears when its "show" is true and its "url" starts with https://.
const ICON = {
  linkedin: '<path d="M5 3.4a2.2 2.2 0 1 1 0 4.4 2.2 2.2 0 0 1 0-4.4zM3.1 9.4h3.8V21H3.1zM9.3 9.4h3.6V11h.1c.5-1 1.8-1.9 3.6-1.9 3.8 0 4.5 2.4 4.5 5.6V21h-3.8v-5.6c0-1.3 0-2.9-1.8-2.9s-2.1 1.4-2.1 2.8V21H9.3z"/>',
  x: '<path d="M17.7 3h3.1l-6.8 7.7L22 21h-6.2l-4.9-6.3L5.4 21H2.3l7.2-8.3L2 3h6.4l4.4 5.8zm-1.1 16.2h1.7L7.4 4.7H5.6z"/>',
  youtube: '<path fill-rule="evenodd" d="M21.6 7.2a2.5 2.5 0 0 0-1.8-1.8C18.2 5 12 5 12 5s-6.2 0-7.8.4a2.5 2.5 0 0 0-1.8 1.8A26 26 0 0 0 2 12a26 26 0 0 0 .4 4.8 2.5 2.5 0 0 0 1.8 1.8c1.6.4 7.8.4 7.8.4s6.2 0 7.8-.4a2.5 2.5 0 0 0 1.8-1.8A26 26 0 0 0 22 12a26 26 0 0 0-.4-4.8zM10 15V9l5.2 3z"/>',
  instagram: '<rect x="3.5" y="3.5" width="17" height="17" rx="5" fill="none" stroke="currentColor" stroke-width="2"/><circle cx="12" cy="12" r="3.9" fill="none" stroke="currentColor" stroke-width="2"/><circle cx="17" cy="7" r="1.2"/>',
  reddit: '<path fill-rule="evenodd" d="M12 8.3c2.2 0 4.2.6 5.7 1.5a2 2 0 1 1 2.4 3.1l.1.9c0 3-3.7 5.4-8.2 5.4s-8.2-2.4-8.2-5.4l.1-.9a2 2 0 1 1 2.4-3.1c1.5-.9 3.5-1.5 5.7-1.5zM7.6 13a1.4 1.4 0 1 0 2.8 0 1.4 1.4 0 0 0-2.8 0zm6 0a1.4 1.4 0 1 0 2.8 0 1.4 1.4 0 0 0-2.8 0zm-4.8 2.9c.7.9 1.9 1.3 3.2 1.3s2.5-.4 3.2-1.3l-.8-.6c-.5.6-1.4.9-2.4.9s-1.9-.3-2.4-.9z"/><path d="M11.5 8.5l1-4.7 3.6.8a1.6 1.6 0 1 0 .2-1l-4.6-1-1.2 5.7z"/>',
};
const spot = document.querySelector(".foot .social");
if (spot) fetch("/social.json").then((r) => (r.ok ? r.json() : {})).then((all) => {
  for (const [k, s] of Object.entries(all)) {
    if (!s?.show || !ICON[k] || !/^https:\/\//.test(s.url ?? "")) continue;
    const a = document.createElement("a");
    a.href = s.url;
    a.rel = "noopener";
    a.title = s.name;
    a.setAttribute("aria-label", `PropelGrid on ${s.name}`);
    a.innerHTML = `<svg viewBox="0 0 24 24" aria-hidden="true">${ICON[k]}</svg>`;
    spot.append(a);
  }
}).catch(() => {});
