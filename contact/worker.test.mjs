import assert from "node:assert/strict";
import test from "node:test";
import worker from "./worker.js";

const good = { name: "Ada", email: "ada@example.com", subject: "Hello", message: "Line one\nLine two" };
async function send(fields, { origin = "https://propelgrid.io", file, files = file ? [file] : [], over = false, sendFails = false, length } = {}) {
  const form = new FormData(), sent = [];
  for (const [k, v] of Object.entries(fields)) form.append(k, v);
  for (const f of files) form.append("attachment", f);
  const packed = new Request("https://propelgrid.io/api/contact", { method: "POST", body: form });
  const body = await packed.arrayBuffer();
  const request = new Request(packed.url, { method: "POST", body, headers: { "Content-Type": packed.headers.get("Content-Type"), "Content-Length": String(length ?? body.byteLength), ...(origin && { Origin: origin }) } });
  const limit = { limit: async () => ({ success: !over }) };
  const env = { CONTACT_TO: "owner@example.com", ONE_LIMIT: limit, ALL_LIMIT: limit, EMAIL: { send: async (m) => { if (sendFails) throw new Error("private detail"); sent.push(m); } } };
  const response = await worker.fetch(request, env);
  return { status: response.status, body: await response.json(), sent };
}

test("sends the message to the owner, with replies going to the visitor", async () => {
  const { status, body, sent } = await send(good);
  assert.deepEqual([status, body, sent.length], [200, { ok: true }, 1]);
  assert.equal(sent[0].to, "owner@example.com");
  assert.equal(sent[0].replyTo.email, "ada@example.com");
  assert.match(sent[0].text, /Line one\nLine two/);
});
test("passes one attachment through unchanged", async () => {
  const bytes = crypto.getRandomValues(new Uint8Array(50_000));
  const { sent } = await send(good, { file: new File([bytes], "../../a\r\nb.yaml", { type: "text/html" }) });
  const [a] = sent[0].attachments;
  assert.deepEqual(new Uint8Array(a.content), bytes);
  assert.doesNotMatch(a.filename, /[\r\n/\\]/);
  assert.equal(a.type, "application/octet-stream");
});
test("an empty file field is not an attachment", async () => {
  assert.equal((await send(good, { file: new File([], "") })).sent[0].attachments.length, 0);
});
test("line breaks cannot add email headers", async () => {
  const { sent } = await send({ ...good, name: "Ada\r\nBcc: x@example.com", subject: "Hi\r\nBcc: x@example.com" });
  assert.doesNotMatch(sent[0].subject + sent[0].replyTo.name, /[\r\n]/);
});
for (const [what, fields, options, status] of [
  ["missing field", { ...good, message: " " }, {}, 400],
  ["long subject", { ...good, subject: "x".repeat(151) }, {}, 400],
  ["bad email", { ...good, email: "a@b" }, {}, 400],
  ["two emails", { ...good, email: "a@example.com,b@example.com" }, {}, 400],
  ["file over 5 MB", good, { file: new File([new Uint8Array(5 * 1024 * 1024 + 1)], "a.json") }, 413],
  ["body over the limit", good, { length: 6e6 }, 413],
  ["two files", good, { files: [new File(["a"], "a"), new File(["b"], "b")] }, 400],
  ["another site", good, { origin: "https://example.com" }, 403],
  ["no origin", good, { origin: "" }, 403],
  ["too many", good, { over: true }, 429],
  ["mail failure", good, { sendFails: true }, 502],
]) test(`refuses: ${what}`, async () => {
  const r = await send(fields, options);
  assert.equal(r.status, status);
  assert.equal(r.sent.length, 0);
  assert.equal(typeof r.body.error, "string");
  assert.doesNotMatch(r.body.error, /private/);
});
test("a filled hidden field looks accepted but sends nothing", async () => {
  const r = await send({ ...good, website: "x" });
  assert.deepEqual([r.status, r.sent.length], [200, 0]);
});
