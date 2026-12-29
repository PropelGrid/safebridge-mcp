// Sends the contact form to /api/contact on this site. The site's security policy blocks ordinary form posts, so this is the only way it is sent.
// The reply is JSON: {"ok":true}, or {"error":"a sentence to show"} with 400, 413, 429 or 502.
const form = document.getElementById("write"), said = document.getElementById("said"), send = form.querySelector("button"), file = form.elements.attachment;
const LIMIT = 5 * 1024 * 1024, TEXT = ["name", "email", "subject", "message"];
const FAILED = { 413: "The attachment is too large. The limit is 5 MB.", 429: "Too many messages came from here. Wait a few minutes and try again." };
let busy = false;

const say = (text, bad = false) => { said.textContent = text; said.classList.toggle("bad", bad); said.hidden = !text; };
const working = (on) => { busy = on; send.setAttribute("aria-disabled", on); send.textContent = on ? "Sending…" : "Send message"; };
const weigh = () => file.setCustomValidity(file.files[0]?.size > LIMIT ? "This file is larger than 5 MB. Choose a smaller one." : "");

file.addEventListener("change", () => { weigh(); file.reportValidity(); });

form.addEventListener("submit", async (e) => {
  e.preventDefault();
  if (busy) return;
  for (const k of TEXT) form.elements[k].value = form.elements[k].value.trim();
  weigh();
  if (!form.reportValidity()) return;
  const body = new FormData(form);
  if (!file.files.length) body.delete("attachment");
  working(true);
  say("");
  try {
    const res = await fetch("/api/contact", { method: "POST", body, signal: AbortSignal.timeout(90000) });
    const reply = await res.json().catch(() => null);
    if (res.ok && reply?.ok) {
      form.reset();
      say("Thank you. Your message was sent, and we will reply by email.");
      said.focus();
    } else {
      // What the person typed stays in the form, so they can try again.
      say((typeof reply?.error === "string" && reply.error) || FAILED[res.status] || "The message could not be sent. Try again in a few minutes.", true);
    }
  } catch {
    say("The message could not be sent. Check your connection and try again.", true);
  } finally {
    working(false);
  }
});
