// SPDX-License-Identifier: Apache-2.0

// The page /account/try: one form for each kind of model. sealed.js seals each request to one of the person's devices, and a
// question also to somebody else's when the person switches that on.
import { choose, chooseOther, open, pin, seal, sealedSize, unbase64 } from "./sealed.js";

// A phone writes about 6 tokens a second, and some proxies give up after 100 s: an answer of 500 tokens still arrives.
const MAX_TOKENS = 500, MAX_SIDE = 1024, WORDS = 5;
const page = document.querySelector(".try"), csrf = document.querySelector("main").dataset.csrf;
const OTHER = "Somebody else's device";
const utf8 = (s) => new TextEncoder().encode(s);
const shortName = (node) => node.startsWith(page.dataset.prefix) ? node.slice(page.dataset.prefix.length) : node;
const shortKey = (print) => print.slice(0, 20).replace(/.{4}(?=.)/g, "$& "); // as the devices show it

function add(parent, tag, text = "", className = "") {
  const e = document.createElement(tag);
  e.textContent = text;
  e.className = className;
  parent.append(e);
  return e;
}

// ---- what went wrong, in words ----

const inCredits = (n) => `${n} credit${n === 1 ? "" : "s"}`;
const withCost = (text, n) => `${text.replace(/[^.!?]$/, "$&.")} It cost ${n ? inCredits(n) : "no credits"}.`;
const gone = ["model_not_found", "job_key_unknown", "unavailable", "peer_unavailable"];

// after says when the hub takes requests again; seconds is its Retry-After.
export function after(seconds, now = new Date()) {
  if (!(seconds > 0)) return "in a moment";
  if (seconds < 90) return `in ${seconds} second${seconds === 1 ? "" : "s"}`;
  const at = new Date(now.getTime() + seconds * 1000), time = { hour: "2-digit", minute: "2-digit" };
  const today = at.toDateString() === now.toDateString();
  return "after " + at.toLocaleString("en-GB", today ? time : { day: "numeric", month: "long", ...time });
}

// explain turns a refusal of the hub into a sentence; device is the one that was asked, if one was.
export function explain({ status, code, message, wait }, device) {
  if (status === 401 || code === "signed_out") return "You are signed out. Reload this page to sign in.";
  if (status === 403) return "This page is out of date. Reload it, then try again.";
  if (code === "quota_exceeded") return `Your account has used up its limit. Try again ${after(wait)}.`;
  if (code === "insufficient_credits") return "You do not have enough credits for this. Your own devices answer for free.";
  if (code === "max_price_exceeded" && device) return "The price has gone up. Ask again to see the new one.";
  if (code === "max_price_exceeded") return "This model costs more than the suggested price now, and this page pays no more than that.";
  if (/^every device /.test(message)) return `All devices with this model are busy. Try again ${after(wait)}.`; // other people's (credits_market.go)
  if (/^no device takes /.test(message)) return `No device takes your questions to this model now. Try again ${after(wait)}.`; // (market_rest.go)
  if (code === "busy" && device === OTHER) return `${OTHER} is busy. Try again in a moment.`;
  if (code === "busy") return "Another request is still running. Try again in a moment.";
  if (status === 429) return `That was a lot in a short time. Try again ${after(wait)}.`;
  if (status === 413) return "That is too much to send at once. Make it shorter.";
  if (code === "timeout" || status === 504 || status === 524) return `${device ?? "Your device"} took too long, so there is no answer. Try again, or ask for less.`;
  if (device === OTHER && gone.includes(code)) return `${OTHER} gave no answer. Try again.`;
  if (device && gone.includes(code)) return `${device} went away before it answered. Check that it is on and connected, then try again.`;
  return `It did not work${message ? ": " + message.replace(/[;,.]? try again\.?$/, "") : ""}. Try again.`;
}

// ---- one request ----

// what the device itself answers when it cannot do it; both apps say "paused" first (node.go, GatewayCore.java)
export function refusal(name, message, code) {
  const paused = /^(node )?paused/.test(message);
  if (name === OTHER && (paused || code === "busy")) return explain({ code: "busy" }, name);
  return paused ? `${name} has just paused. Reload this page to see what it waits for.` : `${name} could not do it: ${message}`;
}

async function call(path, init, device) {
  const res = await fetch("/account/api/try/" + path, init).catch(() => { throw new Error("There is no connection. Check your internet, then try again."); });
  const answer = await res.json().catch(() => ({}));
  if (answer.sealed || res.ok && answer.keys) return answer;
  const { code, message } = answer.signin ? { code: "signed_out" } : answer.error ?? {};
  if (!device && code === "model_not_found") return { keys: [] }; // choose says it
  const text = explain({ status: res.status, code, message, wait: Number(res.headers.get("Retry-After")) }, device);
  throw new Error(code && device === OTHER ? withCost(text, 0) : text);
}

// sizeOf is the size that the price goes by (docs/CREDITS.md, "Size classes and prices").
export const sizeOf = (bytes) => bytes <= 64 << 10 ? "S" : bytes <= 1 << 20 ? "M" : "L";

// ask seals body to one of the person's devices and returns the opened answer; asked(name) says which one works on it, and
// paid(credits) what its answer cost. With agree also to somebody else's device, when no own one can answer: agree(price) ends
// when the person wants to pay that.
async function ask(model, type, body, asked, paid, agree) {
  const q = "model=" + encodeURIComponent(model) + (agree ? "&others=1" : ""), { keys } = await call("keys?" + q + "&bytes=" + sealedSize(type, body));
  const own = keys.filter((k) => !k.price?.credits), other = agree && !own.length;
  const device = await (other ? chooseOther(keys.filter((k) => k.task === "chat")) : choose(own));
  const name = other ? OTHER : shortName(device.node), cost = other && device.prices[sizeOf(sealedSize(type, body))];
  if (other) await agree(cost);
  asked(name);
  const request = await seal(device.key, device.node, model, type, body);
  const sent = { method: "POST", headers: { "Content-Type": "application/aigw-sealed", "X-CSRF-Token": csrf, ...other && { "X-Max-Price": cost } }, body: request.envelope };
  const answer = await call("run?" + q, sent, name);
  paid(answer.charged ?? 0); // before it is opened: that can fail
  const opened = JSON.parse(new TextDecoder().decode((await open(request, unbase64(answer.sealed))).body));
  if (!other) {
    pin(device.node, device.fingerprint); // it opened the request, so it holds the key
    showKey(document.getElementById("try-key"), name, device.fingerprint);
  }
  if (opened.error) {
    const text = refusal(name, opened.error.message, opened.error.code);
    throw new Error(other && !answer.charged ? withCost(text, 0) : text);
  }
  return { name, answer: opened };
}

function showKey(box, name, print) {
  box.querySelector("[data-name]").textContent = name;
  box.querySelector("[data-key]").textContent = shortKey(print);
  box.hidden = false;
}

// ---- pictures ----

// smallPicture turns a photo upright, makes it smaller and returns it as the address of a JPEG.
export async function smallPicture(file) {
  const picture = new Image();
  picture.src = await new Promise((done) => {
    const r = new FileReader();
    r.onload = () => done(r.result);
    r.onerror = () => done("");
    r.readAsDataURL(file);
  });
  await picture.decode().catch(() => { throw new Error("This browser cannot open that picture. Try a JPEG or PNG."); });
  const { naturalWidth: w, naturalHeight: h } = picture, scale = Math.min(1, MAX_SIDE / Math.max(w, h)), canvas = document.createElement("canvas");
  canvas.width = Math.max(1, Math.round(w * scale));
  canvas.height = Math.max(1, Math.round(h * scale));
  const draw = canvas.getContext("2d");
  draw.fillStyle = "white"; // a JPEG has no transparency: it would turn black
  draw.fillRect(0, 0, canvas.width, canvas.height);
  draw.drawImage(picture, 0, 0, canvas.width, canvas.height);
  return canvas.toDataURL("image/jpeg", 0.9);
}

const chosen = new WeakMap(); // the box of a picture → the promise of its address

function pickPicture(box, file) {
  const picture = smallPicture(file), img = box.querySelector("img"), status = box.querySelector("[role=status]");
  status.textContent = "";
  chosen.set(box, picture);
  picture.then((url) => url, () => "").then((url) => {
    if (chosen.get(box) !== picture) return; // another one was chosen meanwhile
    img.hidden = !url;
    img.src = url;
    img.alt = url && box.getAttribute("aria-label");
    status.textContent = url && `${box.getAttribute("aria-label")} chosen.`; // the field is emptied, so a screen reader says "no file"
  });
  return picture;
}

async function pictures(form) {
  const urls = [];
  for (const box of form.querySelectorAll(".picture")) {
    if (!chosen.has(box)) throw new Error(`The ${box.getAttribute("aria-label").toLowerCase()} is missing. Choose one.`);
    urls.push(await chosen.get(box));
  }
  return urls.map((url) => unbase64(url.slice(url.indexOf(",") + 1)));
}

// ---- the kinds of model: each sends what its form holds and shows the answer in out ----

// alike is the cosine of two vectors as 0 to 100; the models do not all scale theirs to length 1.
export function alike(a, b) {
  const dot = (x, y) => x.reduce((sum, v, i) => sum + v * y[i], 0), same = a && a.length === b?.length;
  const cosine = same ? dot(a, b) / Math.sqrt(dot(a, a) * dot(b, b)) : NaN;
  if (!Number.isFinite(cosine)) throw new Error("The model gave no numbers that can be compared.");
  return Math.round(100 * Math.max(0, cosine));
}

function bar(parent, value, max) {
  const b = add(parent, "progress");
  b.max = max;
  b.value = value;
  b.setAttribute("aria-hidden", "true"); // the number beside it says the same
}

export function showLabels(out, labels) {
  const list = add(out, "ol", "", "names");
  const shares = labels.every((l) => l.score >= 0 && l.score <= 1); // else raw scores (docs/MODEL_PACKAGE.md, softmax): only their order says something
  for (const l of labels.slice(0, WORDS).filter((l, i) => i === 0 || !shares || l.score >= 0.005)) { // some models fill the five with zeros
    const item = add(list, "li");
    add(item, "span", l.label);
    if (!shares) continue;
    add(item, "span", `${Math.round(l.score * 100)} %`, "percent");
    bar(item, l.score, 1);
  }
}

// Models write Markdown also when they are asked not to. Its usual marks become elements and everything else stays text, so an
// answer can bring no tag, link or picture onto the page. The bounds keep the search short in a long line without an end.
// The first two kinds stay text: 2**10 and 2*3 are numbers, and lost signs would show others. Only ASCII counts beside **,
// because Japanese and Chinese write bold words without spaces.
const MARKS = /[A-Za-z\d)]\*\*(?=[\w(+-])|[\p{L}\p{N})]\*(?!\*)|(``?)([^`](?:.{0,998}?[^`])??)\1|\*\*(\S(?:.{0,998}?\S)??)\*\*(?!\*)|\*([^\s*](?:[^*]{0,998}?[^\s*])?)\*/gu;

function addInline(parent, text) {
  let at = 0;
  for (const m of text.matchAll(MARKS)) {
    const [all, , code, bold, italic] = m;
    if (!(code ?? bold ?? italic)) continue;
    parent.append(text.slice(at, m.index));
    if (code) add(parent, "code", code);
    else addInline(add(parent, bold ? "strong" : "em"), bold ?? italic);
    at = m.index + all.length;
  }
  parent.append(text.slice(at));
}

export function showText(out, text) {
  let block; // what the next line may belong to: a paragraph (p), a list (ul, ol) or code (pre)
  for (const line of text.split(/\r?\n/)) {
    const kind = block?.localName, list = kind === "ul" || kind === "ol";
    if (kind === "pre") {
      if (/^\s*```\s*$/.test(line)) block = null;
      else block.append(line + "\n");
      continue;
    }
    const [, indent, mark, item] = line.match(/^(\s*)([-*+•]|\d{1,9}[.)])\s+(.*)/) ?? [], [, heading] = line.match(/^\s*#{1,6}\s+(.*)/) ?? [];
    if (/^\s*```[^`]*$/.test(line)) block = add(out, "pre");
    else if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) block = null; // a line across the page
    else if (heading) {
      addInline(add(add(out, "p", "", "text"), "strong"), heading);
      block = null;
    } else if (mark) {
      const tag = /\d/.test(mark) ? "ol" : "ul";
      if (kind !== tag) block = add(out, tag, "", "text");
      const li = add(block, "li", "", indent.length > 1 ? "deep" : "");
      if (tag === "ol") li.value = parseInt(mark);
      addInline(li, item);
    } else if (!line.trim()) block = list ? block : null;
    else if (list && /^\s/.test(line)) {
      block.lastChild.append("\n");
      addInline(block.lastChild, line.trim());
    } else {
      if (kind === "p") block.append("\n");
      else block = add(out, "p", "", "text");
      addInline(block, line);
    }
  }
}

export function showChat(out, { message, finish_reason: end }, tokens = MAX_TOKENS) { // the device may have a lower limit of its own
  const text = message.content?.trim();
  if (text) showText(out, text);
  if (end === "length") add(out, "p", text ? `The answer stops here because it reached ${tokens} tokens.` : `It used its ${tokens} tokens before it came to an answer. Some models think for long first, also when they are asked not to. Try another model.`, "muted small");
  else if (!text) add(out, "p", "The model gave no text.");
}

// chatBody asks for an answer that fits: no thinking first (a model that cannot switch it ignores that), and the wish in the
// person's own message, because the chat templates of some models refuse a system message.
export const chatBody = (question) => ({
  messages: [{ role: "user", content: "Answer in the language of the question, in plain text without Markdown, in at most 200 words.\n\n" + question }],
  max_tokens: MAX_TOKENS,
  chat_template_kwargs: { enable_thinking: false },
});

const kinds = {
  async labels(form, send, out) {
    const [picture] = await pictures(form), labels = (await send("image/jpeg", picture, "is looking at it")).output?.labels;
    if (!labels?.length) throw new Error("The model found no name for this picture.");
    return () => showLabels(out, labels);
  },
  async embedding(form, send, out) {
    const vectors = [];
    for (const picture of await pictures(form)) {
      vectors.push((await send("image/jpeg", picture, `is looking at picture ${vectors.length + 1} of 2`)).output?.embedding);
    }
    const n = alike(...vectors);
    return () => {
      add(out, "p", `They are ${n} of 100 alike.`, "verdict");
      bar(out, n, 100);
      add(out, "p", "The same picture gives 100. Two quite different pictures often still give 50 to 80. Each model counts in its own way, so compare only numbers of the same model.", "muted small");
    };
  },
  async chat(form, send, out) {
    if (!form.querySelector("[data-model]").value) throw new Error("None of your own devices can answer now. Turn on the switch to ask somebody else's device.");
    const text = form.querySelector("textarea").value.trim();
    if (!text) throw new Error("Write a question first.");
    const { choices, usage } = await send("application/json", utf8(JSON.stringify(chatBody(text))), "is writing the answer");
    if (!choices?.[0]?.message) throw new Error("The model gave no text.");
    return () => showChat(out, choices[0], usage?.completion_tokens);
  },
};

// ---- the forms ----

async function submit(form) {
  const out = form.parentElement.querySelector(".answer"), fields = form.querySelector("fieldset");
  const model = form.querySelector("[data-model]").value, devices = new Set();
  let credits = 0, started = performance.now();
  out.replaceChildren();
  const working = add(out, "p", "", "working"), what = add(working, "span", "Looking for a device"), clock = add(working, "span");
  clock.setAttribute("aria-hidden", "true"); // a screen reader would read every second
  const tick = setInterval(() => { clock.textContent = `, ${Math.round((performance.now() - started) / 1000)} s`; }, 1000);
  const agree = async (cost) => {
    await agreed(out, cost);
    out.replaceChildren(working);
    started = performance.now();
  };
  const send = async (type, body, doing) => {
    const r = await ask(model, type, body, (name) => { what.textContent = `${name} ${doing}`; }, (n) => { credits += n; }, form.querySelector("input[data-others]")?.checked && agree);
    devices.add(r.name === OTHER ? "somebody else's device" : r.name);
    return r.answer;
  };
  fields.disabled = true; // the answer belongs to what the form held when it was sent
  try {
    const show = await kinds[form.dataset.kind](form, send, out), seconds = (performance.now() - started) / 1000;
    out.replaceChildren();
    show();
    add(out, "p", `Answered by ${[...devices].join(" and ")} in ${seconds.toFixed(seconds < 10 ? 1 : 0)} seconds. ${inCredits(credits)}.`, "foot");
  } catch (e) {
    out.replaceChildren();
    if (e.code === "device_changed") showChanged(out, form, e.device);
    else add(out, "p", credits ? withCost(e.message, credits) : e.message, e.code === "not_sent" ? "muted" : "error");
  }
  clearInterval(tick);
  fields.disabled = false;
  if (document.activeElement === document.body) form.querySelector("button[type=submit]").focus({ preventScroll: true }); // it had the focus
  out.scrollIntoView({ block: "nearest" });
}

// agreed shows the price of a message in out and ends when the person sends it; it fails when they do not.
function agreed(out, cost) {
  out.replaceChildren(document.getElementById("try-price").content.cloneNode(true));
  out.querySelectorAll("[data-cost]").forEach((e) => { e.textContent = inCredits(cost); });
  out.firstElementChild.focus({ preventScroll: true }); // not a button: a second Enter must not buy
  out.scrollIntoView({ block: "nearest" });
  return new Promise((yes, no) => {
    out.querySelector("[data-yes]").addEventListener("click", yes);
    out.querySelector("[data-no]").addEventListener("click", () => no(Object.assign(new Error("Nothing was sent, and it cost no credits."), { code: "not_sent" })));
  });
}

// switchOthers lets the person choose the models of other people's devices, or only their own.
function switchOthers(form, on) {
  const select = form.querySelector("select"), options = [...select.options];
  for (const o of options) o.disabled = on ? !o.value : "others" in o.dataset;
  if (select.selectedOptions[0]?.disabled) options.find((o) => !o.disabled).selected = true;
  form.querySelector("ul[data-others]").hidden = !on;
}

function showChanged(out, form, device) {
  out.append(document.getElementById("try-changed").content.cloneNode(true));
  showKey(out.firstElementChild, shortName(device.node), device.fingerprint);
  out.querySelector("button").addEventListener("click", () => { pin(device.node, device.fingerprint); submit(form); });
}

function start(form) {
  const out = form.parentElement.querySelector(".answer");
  form.addEventListener("submit", (e) => { e.preventDefault(); submit(form); });
  form.addEventListener("change", (e) => {
    const [file] = e.target.files ?? [];
    if (e.target.matches("input[data-others]")) switchOthers(form, e.target.checked);
    else if (!file && !e.target.matches("select")) return;
    out.replaceChildren(); // the answer was about another picture, or from another model
    if (!file) return;
    pickPicture(e.target.closest(".picture"), file).catch((err) => { out.replaceChildren(); add(out, "p", err.message, "error"); });
    e.target.value = ""; // so that the same one can be chosen again
  });
  const others = form.querySelector("input[data-others]");
  if (others) switchOthers(form, others.checked); // a browser may keep the switch over a reload
  form.querySelector("fieldset").disabled = false;
}

// X25519 or Ed25519 may be missing: say so now, not after the person wrote something
async function fit() {
  await crypto.subtle.generateKey({ name: "X25519" }, false, ["deriveBits"]);
  await crypto.subtle.generateKey({ name: "Ed25519" }, false, ["sign", "verify"]);
}

fit().then(() => page.querySelectorAll("form").forEach(start), () => {
  document.getElementById("try-unfit").hidden = false;
  page.hidden = true;
});
