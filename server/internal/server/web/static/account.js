// SPDX-License-Identifier: Apache-2.0

// Passkey ceremonies for /account (docs/ACCOUNTS.md). No inline scripts (CSP script-src 'self').
"use strict";
(function () {
  document.documentElement.classList.add("js");
  const main = document.querySelector("main");
  const csrf = main ? main.dataset.csrf : "";

  const b64u = {
    dec(s) {
      s = s.replace(/-/g, "+").replace(/_/g, "/");
      while (s.length % 4) s += "=";
      return Uint8Array.from(atob(s), (c) => c.charCodeAt(0)).buffer;
    },
    enc(buf) {
      let s = "";
      new Uint8Array(buf).forEach((b) => (s += String.fromCharCode(b)));
      return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
    },
  };

  function creationOptions(o) {
    const pk = o.publicKey;
    if (window.PublicKeyCredential && PublicKeyCredential.parseCreationOptionsFromJSON) {
      return { publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(pk) };
    }
    pk.challenge = b64u.dec(pk.challenge);
    pk.user.id = b64u.dec(pk.user.id);
    (pk.excludeCredentials || []).forEach((c) => (c.id = b64u.dec(c.id)));
    return { publicKey: pk };
  }

  function requestOptions(o) {
    const pk = o.publicKey;
    if (window.PublicKeyCredential && PublicKeyCredential.parseRequestOptionsFromJSON) {
      return { publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(pk) };
    }
    pk.challenge = b64u.dec(pk.challenge);
    (pk.allowCredentials || []).forEach((c) => (c.id = b64u.dec(c.id)));
    return { publicKey: pk };
  }

  function credentialJSON(c) {
    if (typeof c.toJSON === "function") return c.toJSON();
    const r = c.response, out = { id: c.id, rawId: b64u.enc(c.rawId), type: c.type, response: { clientDataJSON: b64u.enc(r.clientDataJSON) } };
    if (r.attestationObject) {
      out.response.attestationObject = b64u.enc(r.attestationObject);
      if (r.getTransports) out.response.transports = r.getTransports();
    } else {
      out.response.authenticatorData = b64u.enc(r.authenticatorData);
      out.response.signature = b64u.enc(r.signature);
      if (r.userHandle) out.response.userHandle = b64u.enc(r.userHandle);
    }
    out.clientExtensionResults = c.getClientExtensionResults ? c.getClientExtensionResults() : {};
    return out;
  }

  // The server prefixes validation messages with the field ("name: 3-32 ..."): show the sentence only.
  function plainError(m) {
    if (!m) return m;
    m = String(m.message || m).replace(/^[a-z]+:\s*/, "");
    return m.charAt(0).toUpperCase() + m.slice(1);
  }

  function signIn() {
    window.location.assign("/account/signin?next=" + encodeURIComponent(window.location.pathname + window.location.search));
  }

  async function post(url, body) {
    const res = await fetch(url, {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
      body: JSON.stringify(body || {}),
    });
    let data = {};
    try { data = await res.json(); } catch (e) { /* not JSON */ }
    if (data.signin) { signIn(); return new Promise(() => {}); } // the page is going away
    if (!res.ok) { const e = new Error(plainError(data.error) || "The service answered " + res.status); e.reauth = !!data.reauth; throw e; }
    return data;
  }

  function showError(scope, msg) {
    const el = (scope || document).querySelector('[data-role="error"]') || document.querySelector('[data-role="error"]');
    if (!el) return;
    el.textContent = msg;
    el.hidden = !msg;
  }

  function friendly(e) {
    if (e && e.name === "NotAllowedError") return "The passkey prompt was cancelled or timed out.";
    if (e && e.name === "InvalidStateError") return "This device already has a passkey for this account.";
    return (e && e.message) || "Something went wrong.";
  }

  function supported(scope) {
    if (window.PublicKeyCredential) return true;
    showError(scope, "This browser does not support passkeys.");
    return false;
  }

  async function run(scope, begin, finish, isCreate) {
    showError(scope, "");
    if (!supported(scope)) return;
    const buttons = scope.querySelectorAll("button");
    buttons.forEach((b) => (b.disabled = true));
    try {
      const opts = await begin();
      const cred = isCreate ? await navigator.credentials.create(creationOptions(opts)) : await navigator.credentials.get(requestOptions(opts));
      const done = await post(finish, credentialJSON(cred));
      window.location.assign(done.redirect || "/account");
    } catch (e) {
      showError(scope, friendly(e));
    } finally {
      buttons.forEach((b) => (b.disabled = false));
    }
  }

  document.querySelectorAll('[data-action="signin"]').forEach((b) =>
    b.addEventListener("click", () => run(b.closest("section"), () => post("/account/api/signin/begin"),
      "/account/api/signin/finish" + (b.dataset.next ? "?next=" + encodeURIComponent(b.dataset.next) : ""), false)));

  async function confirmIt() {
    const opts = await post("/account/api/reauth/begin");
    const cred = await navigator.credentials.get(requestOptions(opts));
    await post("/account/api/reauth/finish", credentialJSON(cred));
  }

  document.querySelectorAll('[data-action="reauth"]').forEach((b) =>
    b.addEventListener("click", () => run(b.closest("section"), () => post("/account/api/reauth/begin"), "/account/api/reauth/finish", false)));

  // Adding a passkey needs a fresh confirmation: when the hub asks for one, confirm first, then add.
  document.querySelectorAll('[data-action="addkey"]').forEach((b) =>
    b.addEventListener("click", () => run(b.closest("section"), async () => {
      try { return await post("/account/api/passkeys/begin"); }
      catch (e) { if (!e.reauth) throw e; await confirmIt(); return post("/account/api/passkeys/begin"); }
    }, "/account/api/passkeys/finish", true)));

  // Export: a fresh passkey assertion (also for a disabled account) grants one download of the account's file.
  document.querySelectorAll('[data-action="export"]').forEach((b) =>
    b.addEventListener("click", () => run(b.closest("section") || b.closest("details"), () => post("/account/api/export/begin"), "/account/api/export/finish", false)));

  // Enrolment of an imported account: the one-time code from the operator registers the first passkey.
  document.querySelectorAll('[data-action="enrol"]').forEach((b) =>
    b.addEventListener("click", () => run(b.closest("section"), () => post("/account/api/enrol/begin", { code: b.dataset.code }), "/account/api/enrol/finish", true)));

  document.querySelectorAll('form[data-action="register"]').forEach((f) =>
    f.addEventListener("submit", (ev) => {
      ev.preventDefault();
      const fd = new FormData(f);
      run(f, () => post("/account/api/register/begin", { handle: fd.get("handle"), displayName: fd.get("displayName"), invite: fd.get("invite") }),
        "/account/api/register/finish", true);
    }));

  // Credits: a share switch saves as soon as it is flipped, without leaving the page, and the change is announced.
  // Without scripts the Save button stays and the form submits normally.
  document.querySelectorAll("input[data-autosubmit]").forEach((i) =>
    i.addEventListener("change", async () => {
      const form = i.form;
      if (!form) return;
      const status = document.getElementById("share-status");
      const state = form.querySelector("[data-state]");
      const was = !i.checked;
      const body = new URLSearchParams(new FormData(form)); // before disabling: a disabled control is left out
      i.disabled = true;
      try {
        const res = await fetch(form.action, {
          method: "POST", credentials: "same-origin", redirect: "follow",
          headers: { "Content-Type": "application/x-www-form-urlencoded" },
          body,
        });
        // Saved means: back on the credits page. Signed out ends on the sign-in page, a refusal on a page that says why.
        const at = new URL(res.url).pathname;
        if (at === "/account/signin") { signIn(); return; }
        if (!res.ok || at !== "/account/credits") {
          const page = new DOMParser().parseFromString(await res.text(), "text/html");
          const why = page.querySelector("main .error:not([hidden])");
          throw new Error(why ? why.textContent : "");
        }
        showError(form.closest("section"), "");
        if (state) state.textContent = i.checked ? state.dataset.shared : "Private";
        form.closest("li")?.querySelector("[data-paused]")?.remove(); // what the switch saves ends a pause
        if (i.checked) document.querySelector("[data-stopped]")?.remove(); // it says that nothing is offered
        const all = document.getElementById("stop-all");
        if (all) all.hidden = !document.querySelector("input[data-autosubmit]:checked, [data-stands]");
        if (status) status.textContent = i.getAttribute("aria-label") + ": " + (i.checked ? "on" : "off");
      } catch (e) {
        i.checked = was;
        showError(form.closest("section"), (e instanceof TypeError ? "" : e.message) || "Could not change this share. Try again.");
      } finally {
        i.disabled = false;
        i.focus();
      }
    }));

  // Recovery codes: copy, download and an "I have saved them" check before Continue.
  document.querySelectorAll("[data-needs-js]").forEach((el) => (el.hidden = false));
  document.querySelectorAll("[data-copy]").forEach((b) =>
    b.addEventListener("click", async () => {
      const src = document.querySelector(b.dataset.copy);
      if (!src) return;
      const label = b.textContent;
      try { await navigator.clipboard.writeText(src.textContent); b.textContent = "Copied"; }
      catch (e) { b.textContent = "Select the codes and copy them"; }
      setTimeout(() => (b.textContent = label), 2500);
    }));
  document.querySelectorAll("[data-download]").forEach((b) =>
    b.addEventListener("click", () => {
      const src = document.querySelector(b.dataset.download);
      if (!src) return;
      const url = URL.createObjectURL(new Blob([src.textContent], { type: "text/plain" }));
      const a = document.createElement("a");
      a.href = url; a.download = b.dataset.filename || "download.txt";
      document.body.appendChild(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    }));
  document.querySelectorAll("[data-gate]").forEach((box) => {
    const target = document.querySelector(box.dataset.gate);
    if (!target) return;
    const sync = () => { target.setAttribute("aria-disabled", box.checked ? "false" : "true"); target.classList.toggle("disabled", !box.checked); };
    target.addEventListener("click", (ev) => { if (!box.checked) ev.preventDefault(); });
    box.addEventListener("change", sync);
    sync();
  });
})();
