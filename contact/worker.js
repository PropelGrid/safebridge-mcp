// POST propelgrid.io/api/contact emails the contact form to CONTACT_TO, a secret, so the address is never in this repository.
const FILE = 5 * 1024 * 1024;
const FIELDS = { name: 100, email: 200, subject: 150, message: 5000 };

const reply = (status, body, headers) => Response.json(body, { status, headers: { "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", ...headers } });
const fail = (status, error, headers) => reply(status, { error }, headers);
const oneLine = (s) => s.replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]+/gu, " ").trim();

export default {
  async fetch(request, env) {
    if (request.method !== "POST") return fail(405, "Use the contact form to send a message.", { Allow: "POST" });
    if (request.headers.get("Origin") !== new URL(request.url).origin) return fail(403, "Please send this from the contact page on propelgrid.io.");
    const size = Number(request.headers.get("Content-Length"));
    if (!size) return fail(400, "The message arrived empty. Please try again.");
    if (size > FILE + 64 * 1024) return fail(413, "The attachment is over 5 MB. Please send a smaller one.");
    for (const key of [request.headers.get("CF-Connecting-IP") ?? "unknown", "everyone"]) {
      const limit = key === "everyone" ? env.ALL_LIMIT : env.ONE_LIMIT;
      if (!(await limit.limit({ key })).success) return fail(429, "Too many messages just now. Please try again in a minute.");
    }

    let form;
    try { form = await request.formData(); } catch { return fail(400, "The form could not be read. Please try again."); }
    if (form.get("website")) return reply(200, { ok: true }); // only a bot fills in the hidden field

    const v = {};
    for (const [field, max] of Object.entries(FIELDS)) {
      const raw = form.get(field);
      v[field] = typeof raw === "string" ? (field === "message" ? raw.replace(/\r\n?/g, "\n").trim() : oneLine(raw)) : "";
      if (!v[field]) return fail(400, `Please fill in your ${field}.`);
      if (v[field].length > max) return fail(400, `Please keep your ${field} under ${max} characters.`);
    }
    if (!/^[^\s@<>()[\]\\,;:"]+@[^\s@<>()[\]\\,;:"]+\.[^\s@<>()[\]\\,;:".]+$/.test(v.email)) return fail(400, "Please check your email address.");

    const files = form.getAll("attachment").filter((f) => typeof f !== "string" && (f.size || f.name));
    if (files.length > 1) return fail(400, "Please attach one file only.");
    const [file] = files;
    if (file?.size > FILE) return fail(413, "The attachment is over 5 MB. Please send a smaller one.");
    const filename = file && (oneLine(file.name).replace(/[/\\:*?"<>|]+/g, "_").slice(-100) || "attachment");

    try {
      await env.EMAIL.send({
        to: env.CONTACT_TO,
        from: { email: "contact@propelgrid.io", name: "PropelGrid contact form" },
        replyTo: { email: v.email, name: v.name },
        subject: `[PropelGrid] ${v.subject}`,
        text: `From: ${v.name} <${v.email}>\nThe sender typed this address, so it is not verified.${file ? `\nAttached: ${filename}, from a stranger. Open it with care.` : ""}\n\n${v.message}\n`,
        // One fixed type, so a mail program offers the file as a download and never opens it by itself.
        attachments: file ? [{ content: await file.arrayBuffer(), filename, type: "application/octet-stream", disposition: "attachment" }] : [],
      });
    } catch (e) {
      console.error("contact email failed", e.code ?? e.name); // no visitor details in the log
      return fail(502, "Your message could not be sent. Please try again later.");
    }
    return reply(200, { ok: true });
  },
};
