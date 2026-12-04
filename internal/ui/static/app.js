// Waha Pool dashboard. Plain JavaScript, no dependencies.
// Security: every dynamic value goes in through textContent or attributes via
// h(); HTML is never parsed from strings. Mutating requests carry the CSRF token.
"use strict";
(() => {
  const csrf = document.querySelector('meta[name="csrf-token"]').content;
  const $main = document.getElementById("main");
  const $nav = document.getElementById("nav");
  const $live = document.getElementById("live");
  const lang = document.documentElement.lang || "en";
  let T = {};
  let refreshTimer = null;

  // ---------- helpers ----------
  const t = (key, ...args) => {
    let s = T[key] ?? key;
    args.forEach((v, i) => { s = s.split("{" + i + "}").join(String(v)); });
    return s;
  };

  function h(tag, attrs, ...children) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === null || v === undefined || v === false) continue;
      if (k === "class") el.className = v;
      else if (k === "text") el.textContent = v;
      else if (k === "style") el.style.cssText = v; // CSSOM is allowed by the CSP; style attributes are not
      else if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2), v);
      else if (k === "href" && !/^(https:|#|\/)/.test(String(v))) continue; // only safe links
      else el.setAttribute(k, v === true ? "" : String(v));
    }
    for (const c of children.flat(Infinity)) {
      if (c === null || c === undefined || c === false) continue;
      el.append(c instanceof Node ? c : document.createTextNode(String(c)));
    }
    return el;
  }

  function announce(msg) { $live.textContent = ""; setTimeout(() => { $live.textContent = msg; }, 30); }

  class APIError extends Error {
    constructor(msg, status, confirm) { super(msg); this.status = status; this.confirm = confirm; }
  }

  async function api(method, path, body) {
    const opts = { method, headers: {}, credentials: "same-origin" };
    if (method !== "GET") opts.headers["X-CSRF-Token"] = csrf;
    if (body !== undefined) {
      if (body instanceof Blob) opts.body = body;
      else { opts.body = JSON.stringify(body); opts.headers["Content-Type"] = "application/json"; }
    }
    const res = await fetch(path, opts);
    let data = null;
    const type = res.headers.get("Content-Type") || "";
    if (type.includes("application/json")) data = await res.json();
    if (!res.ok) {
      throw new APIError((data && data.error) || res.statusText, res.status, data && data.confirm);
    }
    return data;
  }

  // Sizes are wrapped in Unicode isolates (LRI…PDI) so "2.9 GiB" keeps its
  // order inside Arabic (RTL) text.
  const ltr = (s) => "\u2066" + s + "\u2069";
  function human(n) {
    n = Number(n) || 0;
    if (n < 1024) return ltr(n + " B");
    const units = ["KiB", "MiB", "GiB", "TiB", "PiB"];
    let i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
    return ltr(n.toFixed(1) + " " + units[i]);
  }

  const fmt = new Intl.DateTimeFormat(lang, { dateStyle: "medium", timeStyle: "short" });
  function when(iso) {
    if (!iso || iso.startsWith("0001")) return t("common.never");
    const d = new Date(iso);
    return isNaN(d) ? t("common.never") : fmt.format(d);
  }

  function errorBox(err) {
    return h("div", { class: "notice error", role: "alert" }, h("strong", { text: t("common.error") + ": " }), err.message || String(err));
  }

  function page(title, ...content) {
    $main.replaceChildren(h("h1", { text: title, tabindex: "-1" }), ...content.flat(Infinity).filter((c) => c !== null && c !== undefined && c !== false));
    const h1 = $main.querySelector("h1");
    if (h1) h1.focus({ preventScroll: true });
  }

  function stateBadge(health) {
    if (health.AuthProblem) return h("span", { class: "badge bad" }, "✗ ", t("providers.reconnect"));
    const map = { healthy: ["ok", "✓"], degraded: ["warn", "!"], "read-only": ["warn", "!"], dead: ["bad", "✗"] };
    const [cls, sym] = map[health.State] || ["info", "?"];
    return h("span", { class: "badge " + cls }, sym + " ", t("state." + health.State));
  }

  function sevBadge(sev) {
    const cls = { critical: "bad", warning: "warn", info: "info" }[sev] || "info";
    return h("span", { class: "badge " + cls, text: t("sev." + sev) });
  }

  function meter(used, total) {
    const pct = total > 0 ? Math.min(100, Math.round((used / total) * 100)) : 0;
    const cls = pct >= 90 ? "meter bad" : pct >= 75 ? "meter warn" : "meter";
    return h("div", { class: cls, role: "meter", "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": pct, "aria-label": pct + "%" },
      h("span", { style: "inline-size:" + pct + "%" }));
  }

  // ---------- theme and language ----------
  function setupChrome() {
    const themeBtn = document.getElementById("theme");
    let theme = null;
    try { theme = localStorage.getItem("waha_theme"); } catch (_) { /* storage blocked */ }
    if (theme) document.documentElement.dataset.theme = theme;
    themeBtn.addEventListener("click", () => {
      const cur = document.documentElement.dataset.theme ||
        (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
      const next = cur === "dark" ? "light" : "dark";
      document.documentElement.dataset.theme = next;
      try { localStorage.setItem("waha_theme", next); } catch (_) { /* ignore */ }
    });
    const langBtn = document.getElementById("lang");
    langBtn.textContent = t("nav.language");
    langBtn.setAttribute("lang", lang === "ar" ? "en" : "ar");
    langBtn.addEventListener("click", async () => {
      const next = lang === "ar" ? "en" : "ar";
      document.cookie = "waha_lang=" + next + "; path=/; SameSite=Strict; max-age=31536000";
      try {
        const s = await api("GET", "/api/v1/settings");
        if (s && s.profile) { s.language = next; await api("PUT", "/api/v1/settings", s); }
      } catch (_) { /* not set up yet: the cookie is enough */ }
      location.reload();
    });
  }

  function renderNav(show) {
    $nav.hidden = !show;
    if (!show) return;
    const cur = (location.hash.split("?")[0] || "#/overview").slice(2) || "overview";
    $nav.replaceChildren(...["overview", "providers", "files", "activity", "settings"].map((v) =>
      h("a", { href: "#/" + v, "aria-current": v === cur ? "page" : null, text: t("nav." + v) })));
  }

  // ---------- router ----------
  async function render() {
    clearInterval(refreshTimer);
    let st;
    try { st = await api("GET", "/api/v1/state"); } catch (err) { page(t("common.error"), errorBox(err)); return; }
    const route = (location.hash.split("?")[0] || "").slice(2);
    if (st.state === "uninitialized" || st.state === "setup") {
      renderNav(false);
      return route === "recover" ? viewRecover() : viewSetup(st.state);
    }
    if (st.state === "locked") { renderNav(false); return viewUnlock(); }
    if (wizard.step === "done") { renderNav(false); return setupDone(); }
    renderNav(true);
    const views = { overview: viewOverview, providers: viewProviders, files: viewFiles, activity: viewActivity, settings: viewSettings };
    // Only the router's own views: never look up an arbitrary name from the URL.
    return (Object.hasOwn(views, route) ? views[route] : viewOverview)();
  }

  // ---------- unlock ----------
  function viewUnlock() {
    const input = h("input", { type: "password", id: "secret", autocomplete: "current-password", required: true });
    const msg = h("div");
    const form = h("form", { class: "card stack", onsubmit: async (e) => {
      e.preventDefault();
      msg.replaceChildren(h("p", { class: "muted", text: t("common.loading") }));
      try { await api("POST", "/api/v1/unlock", { Secret: input.value }); location.hash = "#/overview"; render(); }
      catch (err) { msg.replaceChildren(errorBox(err)); input.select(); }
    } },
      h("p", { text: t("unlock.help") }),
      h("label", { for: "secret", text: t("unlock.field") }), input,
      h("div", { class: "actions" }, h("button", { type: "submit", text: t("unlock.button") })), msg);
    page(t("unlock.title"), form);
    input.focus();
  }

  // ---------- setup wizard ----------
  const wizard = { step: "pass", rk: "" };

  function steps(cur) {
    const order = ["pass", "rk", "providers", "profile", "done"];
    return h("ol", { class: "steps", "aria-label": t("setup.title") }, order.map((s, i) =>
      h("li", { "aria-current": s === cur ? "step" : null, class: order.indexOf(cur) > i ? "done" : null, text: t("setup.step" + (i + 1)) })));
  }

  function viewSetup(serverState) {
    if (serverState === "setup" && wizard.step === "pass") wizard.step = "providers";
    ({ pass: setupPass, rk: setupRK, providers: setupProviders, profile: setupProfile, done: setupDone })[wizard.step]();
  }

  function setupPass() {
    const p1 = h("input", { type: "password", id: "p1", autocomplete: "new-password", minlength: 12, required: true });
    const p2 = h("input", { type: "password", id: "p2", autocomplete: "new-password", minlength: 12, required: true });
    const msg = h("div");
    const form = h("form", { class: "card stack", onsubmit: async (e) => {
      e.preventDefault();
      if ([...p1.value].length < 12) { msg.replaceChildren(errorBox(new Error(t("setup.pass.short")))); return; }
      if (p1.value !== p2.value) { msg.replaceChildren(errorBox(new Error(t("setup.pass.mismatch")))); return; }
      try {
        const r = await api("POST", "/api/v1/setup/begin", { Passphrase: p1.value });
        p1.value = p2.value = "";
        wizard.rk = r.recovery_key; wizard.step = "rk"; render();
      } catch (err) { msg.replaceChildren(errorBox(err)); }
    } },
      h("p", { text: t("setup.pass.help") }),
      h("label", { for: "p1", text: t("setup.pass.field") }), p1,
      h("label", { for: "p2", text: t("setup.pass.again") }), p2,
      h("div", { class: "actions" }, h("button", { type: "submit", text: t("common.continue") })), msg);
    page(t("setup.title"), h("p", { class: "muted", text: t("setup.intro") }), steps("pass"), form,
      h("p", null, h("a", { href: "#/recover", text: t("setup.recover") })));
  }

  function setupRK() {
    const saved = h("input", { type: "checkbox", id: "saved" });
    const next = h("button", { type: "button", disabled: true, text: t("common.continue"), onclick: () => {
      wizard.rk = ""; wizard.step = "providers"; render();
    } });
    saved.addEventListener("change", () => { next.disabled = !saved.checked; });
    const copy = h("button", { type: "button", class: "secondary", text: t("setup.rk.copy"), onclick: async () => {
      try { await navigator.clipboard.writeText(wizard.rk); announce(t("common.done")); } catch (_) { /* select manually */ }
    } });
    page(t("setup.rk.title"), steps("rk"),
      h("div", { class: "card stack" },
        h("p", { text: t("setup.rk.help") }),
        h("div", { class: "rk", dir: "ltr" }, wizard.rk),
        h("div", { class: "actions" }, copy),
        h("label", { class: "inline", for: "saved" }, saved, t("setup.rk.saved")),
        h("div", { class: "actions" }, next)));
  }

  async function setupProviders() {
    let connected = [];
    try { connected = await api("GET", "/api/v1/setup/providers") || []; } catch (err) { page(t("setup.title"), errorBox(err)); return; }
    const list = connected.length
      ? h("ul", null, connected.map((p) => h("li", null, h("strong", { text: p.id }), " ", h("span", { class: "muted", text: "(" + p.type + ")" }), " ",
        h("button", { type: "button", class: "ghost", "aria-label": t("providers.remove") + " " + p.id, text: "✕", onclick: async () => {
          await api("DELETE", "/api/v1/setup/providers/" + encodeURIComponent(p.id)); render();
        } }))))
      : h("p", { class: "muted", text: t("setup.providers.none") });
    page(t("setup.title"), steps("providers"),
      h("p", { text: t("setup.providers.help") }),
      h("h2", { text: t("setup.providers.connected") }), list,
      h("h2", { text: t("setup.providers.add") }), await catalog((type) => connectDialog(type, { mode: "setup" })),
      h("div", { class: "actions" }, h("button", { type: "button", disabled: connected.length === 0, text: t("common.continue"),
        onclick: () => { wizard.step = "profile"; render(); } })));
  }

  async function catalog(onPick) {
    const types = await api("GET", "/api/v1/provider-types");
    return h("div", { class: "grid" }, types.filter((ty) => ty.available).map((ty) =>
      h("button", { type: "button", class: "card click", onclick: () => onPick(ty) },
        h("h3", null, ty.name, ty.experimental ? h("span", { class: "badge warn", text: " " + t("providers.experimental") }) : null),
        h("span", { class: "muted", text: ty.free_tier }))));
  }

  async function profileChooser(current) {
    const previews = await api("GET", "/api/v1/preview");
    const name = "profile";
    return h("div", { class: "grid", role: "radiogroup", "aria-label": t("settings.profile") }, previews.map((p) => {
      const id = "pr-" + p.profile;
      return h("label", { class: "choice", for: id },
        h("input", { type: "radio", name, id, value: p.profile, checked: p.profile === current }),
        h("span", { class: "card" },
          h("h3", { text: t("profile." + p.profile) }),
          h("p", { class: "muted", text: t("profile." + p.profile + ".desc") }),
          h("p", null, h("strong", { text: t("profile.usable", human(p.usable)) })),
          h("p", { class: "muted", text: t("profile.layout", p.data_shards, p.parity_shards) }),
          p.warning ? h("p", { class: "badge warn", text: p.warning }) : null));
    }));
  }

  async function setupProfile() {
    page(t("setup.title"), steps("profile"), h("p", { class: "muted", text: t("common.loading") }));
    let chooser;
    try { chooser = await profileChooser("balanced"); } catch (err) { $main.append(errorBox(err)); return; }
    const service = h("input", { type: "checkbox", id: "svc", checked: true });
    const msg = h("div");
    const finish = h("button", { type: "submit", text: t("setup.finish.button") });
    const form = h("form", { class: "stack", onsubmit: async (e) => {
      e.preventDefault();
      finish.disabled = true;
      msg.replaceChildren(h("p", { class: "muted", text: t("common.loading") }));
      const profile = form.querySelector('input[name="profile"]:checked').value;
      try {
        const r = await api("POST", "/api/v1/setup/finish", { Profile: profile, install_service: service.checked });
        wizard.note = r.note; wizard.step = "done"; render();
      } catch (err) { finish.disabled = false; msg.replaceChildren(errorBox(err)); }
    } }, h("p", { text: t("setup.profile.help") }), chooser,
      h("label", { class: "inline", for: "svc" }, service, t("setup.finish.service")),
      h("div", { class: "actions" }, finish), msg);
    page(t("setup.title"), steps("profile"), form);
  }

  function setupDone() {
    page(t("setup.finish.done"), steps("done"),
      h("div", { class: "card stack" },
        wizard.note ? h("p", { style: "white-space:pre-wrap", text: wizard.note }) : null,
        h("div", { class: "actions" }, h("button", { type: "button", text: t("nav.overview"), onclick: () => { wizard.step = "pass"; location.hash = "#/overview"; render(); } }))));
  }

  async function viewRecover() {
    try { await api("POST", "/api/v1/setup/recovery/begin", {}); } catch (_) { /* already in recovery */ }
    let connected = [];
    try { connected = await api("GET", "/api/v1/setup/providers") || []; } catch (_) { /* none */ }
    const secret = h("input", { type: "password", id: "rsecret", required: true });
    const msg = h("div");
    const form = h("form", { class: "card stack", onsubmit: async (e) => {
      e.preventDefault();
      msg.replaceChildren(h("p", { class: "muted", text: t("common.loading") }));
      try { await api("POST", "/api/v1/setup/recovery/finish", { Secret: secret.value }); location.hash = "#/overview"; render(); }
      catch (err) { msg.replaceChildren(errorBox(err)); }
    } }, h("label", { for: "rsecret", text: t("unlock.field") }), secret,
      h("div", { class: "actions" }, h("button", { type: "submit", disabled: connected.length === 0, text: t("setup.recover.button") })), msg);
    page(t("setup.recover"), h("p", { text: t("setup.recover.help") }),
      h("ul", null, connected.map((p) => h("li", { text: p.id + " (" + p.type + ")" }))),
      await catalog((type) => connectDialog(type, { mode: "setup", after: () => viewRecover() })), form);
  }

  // ---------- connect dialog (setup, add, reconnect) ----------
  function connectDialog(type, opt) {
    const dlg = h("dialog", { "aria-labelledby": "cd-title" });
    const fields = {};
    const inputs = (type.fields || []).map((f) => {
      const id = "f-" + f.name;
      const input = h("input", { type: f.secret ? "password" : "text", id, name: f.name, required: f.required,
        placeholder: f.example || null, autocomplete: f.secret ? "new-password" : "off", spellcheck: "false" });
      fields[f.name] = input;
      return [h("label", { for: id, text: t("field." + f.name) }), input];
    });
    const msg = h("div", { "aria-live": "polite" });
    const submit = h("button", { type: "submit", text: t("connect.button") });
    let confirmPhrase = "";

    async function run() {
      submit.disabled = true;
      msg.replaceChildren(h("p", { class: "muted", text: t("connect.testing") }));
      const values = Object.fromEntries(Object.entries(fields).map(([k, el]) => [k, el.value.trim()]));
      try {
        const path = opt.mode === "reconnect" ? "/api/v1/providers/" + encodeURIComponent(opt.id) + "/reconnect" : "/api/v1/connect";
        const body = opt.mode === "reconnect" ? { Fields: values } : { kind: type.kind, fields: values, confirm: confirmPhrase };
        const { job } = await api("POST", path, body);
        let shown = "";
        for (;;) {
          const st = await api("GET", "/api/v1/connect/" + job);
          if (st.auth_url && st.auth_url !== shown) {
            shown = st.auth_url;
            window.open(st.auth_url, "_blank", "noopener");
            msg.replaceChildren(h("p", null, t("connect.signin"), " ", h("a", { href: st.auth_url, target: "_blank", rel: "noopener noreferrer", text: t("connect.signin.link") })));
          }
          if (st.status === "done") {
            msg.replaceChildren(h("p", { class: "badge ok", text: "✓ " + t("connect.ok") }));
            announce(t("connect.ok"));
            setTimeout(() => { dlg.close(); (opt.after || render)(); }, 700);
            return;
          }
          if (st.status === "error") throw new Error(st.error);
          if (st.status === "confirm") { askConfirm(st.warning); return; }
          await new Promise((r) => setTimeout(r, 800));
        }
      } catch (err) {
        if (err.confirm) { askConfirm(err.confirm); return; }
        submit.disabled = false;
        msg.replaceChildren(errorBox(err));
      }
    }

    function askConfirm(warning) {
      const typed = h("input", { type: "text", id: "confirm", autocomplete: "off" });
      const go = h("button", { type: "button", class: "danger", text: t("common.continue"), onclick: () => {
        if (typed.value.trim() !== "I UNDERSTAND") { typed.focus(); return; }
        confirmPhrase = "I UNDERSTAND"; run();
      } });
      msg.replaceChildren(h("h3", { text: t("connect.confirm.title") }), h("div", { class: "warnbox", text: warning }),
        h("label", { for: "confirm", text: t("connect.confirm.type") }), typed, h("div", { class: "actions" }, go));
      submit.disabled = false;
      typed.focus();
    }

    const guide = h("div", { class: "guide" },
      h("h3", { text: t("connect.guide") }),
      h("ol", null, Array.from({ length: type.steps || 0 }, (_, i) => h("li", { text: t("guide." + type.kind + "." + (i + 1)) }))),
      (type.links || []).length ? h("p", null, h("strong", { text: t("connect.links") + ": " }),
        (type.links || []).map((l, i) => [i ? " · " : "", h("a", { href: l.url, target: "_blank", rel: "noopener noreferrer", text: l.label })])) : null);
    dlg.append(
      h("div", { class: "row spread" }, h("h2", { id: "cd-title", text: t("connect.title", type.name) }),
        h("button", { type: "button", class: "ghost", "aria-label": t("common.close"), text: "✕", onclick: () => dlg.close() })),
      guide,
      h("form", { onsubmit: (e) => { e.preventDefault(); run(); } }, inputs, h("div", { class: "actions" }, submit)),
      msg);
    dlg.addEventListener("close", () => dlg.remove());
    document.body.append(dlg);
    dlg.showModal();
    const first = dlg.querySelector("input");
    if (first) first.focus();
  }

  // ---------- overview ----------
  async function viewOverview() {
    page(t("nav.overview"), h("p", { class: "muted", text: t("common.loading") }));
    let ov;
    try { ov = await api("GET", "/api/v1/overview?refresh=1"); } catch (err) { page(t("nav.overview"), errorBox(err)); return; }
    const s = ov.status;
    const stat = (label, value, hint, help) => h("div", { class: "card stat" },
      h("span", { class: "label", text: label, title: help || null }), h("span", { class: "value", text: value }), hint ? h("span", { class: "hint", text: hint }) : null);
    const estimate = s.compression_ratio > 0 && s.compression_ratio < 1 ? t("overview.free.estimate", human(s.estimated_free_with_compression)) : null;
    page(t("nav.overview"),
      h("div", { class: "grid" },
        stat(t("overview.raw"), human(s.raw_total), t("overview.raw.help")),
        stat(t("overview.usable"), human(s.usable_total), t("overview.usable.help")),
        stat(t("overview.free"), human(s.usable_free), estimate),
        stat(t("overview.saved"), human(s.compression_saved + s.dedup_saved)),
        stat(t("overview.files"), String(s.files), t("overview.stored") + ": " + human(s.logical_bytes)),
        stat(t("overview.profile"), t("profile." + s.profile), t("profile.layout", s.data_shards, s.parity_shards)),
        stat(t("overview.repairs"), String(s.repair_queue)),
        stat(t("overview.snapshot"), when(s.last_snapshot))),
      s.warning ? h("p", { class: "alert warning", text: s.warning }) : null,
      h("h2", { text: t("overview.alerts") }), alertList(ov.alerts || [], true),
      h("h2", { text: t("nav.providers") }),
      h("div", { class: "grid" }, (ov.health || []).map((p) => h("a", { class: "card", href: "#/providers", style: "text-decoration:none;color:inherit" },
        h("div", { class: "row spread" }, h("strong", { text: p.ID }), stateBadge(p)),
        meter(p.QuotaUsed, p.QuotaTotal),
        h("span", { class: "muted", text: t("providers.quota", human(p.QuotaUsed), p.QuotaUnlimited ? "∞" : human(p.QuotaTotal)) })))));
    refreshTimer = setInterval(() => { if (!document.querySelector("dialog[open]")) viewOverview(); }, 60000);
  }

  function explain(key) {
    const prefix = key.split(":")[0];
    const s = t("explain." + prefix);
    return s === "explain." + prefix ? null : s;
  }

  function alertList(alerts, active) {
    if (!alerts.length) return h("p", { class: "muted", text: active ? t("overview.noalerts") : t("activity.none") });
    return h("div", { class: "stack" }, alerts.map((a) => {
      const exp = explain(a.Key);
      return h("div", { class: "alert " + a.Severity, role: a.Severity === "critical" ? "alert" : null },
        h("div", { class: "row spread" }, h("strong", { text: a.Title }), h("span", { class: "row" },
          sevBadge(a.Severity), a.ResolvedAt && !a.ResolvedAt.startsWith("0001") ? h("span", { class: "badge ok", text: t("activity.resolved") }) : null)),
        h("p", { text: a.Message }),
        exp ? h("p", { class: "explain" }, h("strong", { text: t("activity.explain") + ": " }), exp) : null,
        h("p", { class: "muted", text: when(a.LastAt) }));
    }));
  }

  // ---------- providers ----------
  async function viewProviders() {
    let ov, types;
    try { [ov, types] = await Promise.all([api("GET", "/api/v1/overview?refresh=1"), api("GET", "/api/v1/provider-types")]); }
    catch (err) { page(t("nav.providers"), errorBox(err)); return; }
    const typeOf = Object.fromEntries((ov.providers || []).map((p) => [p.id, p.type]));
    const typeInfo = Object.fromEntries(types.map((ty) => [ty.kind, ty]));
    const nextScrub = Object.fromEntries((ov.jobs || []).filter((j) => j.Name.startsWith("scrub:")).map((j) => [j.Name.slice(6), j.NextAt]));
    const stored = Object.fromEntries((ov.status.providers || []).map((p) => [p.id, p.stored_by_waha]));
    const policy = (caps) => t("providers.activity." + ((caps && caps.Activity) || "unknown"));
    const cards = (ov.health || []).map((p) => {
      const ty = typeInfo[typeOf[p.ID]];
      return h("div", { class: "card stack" },
        h("div", { class: "row spread" }, h("h3", null, p.ID, " ", h("span", { class: "muted", text: ty ? ty.name : p.Kind })), stateBadge(p)),
        meter(p.QuotaUsed, p.QuotaTotal),
        h("p", { class: "muted", text: t("providers.quota", human(p.QuotaUsed), p.QuotaUnlimited ? "∞" : human(p.QuotaTotal)) }),
        h("p", { text: t("providers.stored", human(stored[p.ID] || 0)) }),
        h("p", { class: "muted", text: t("providers.lastok", when(p.LastSuccess)) }),
        h("p", { class: "muted", text: t("providers.nextscrub", when(nextScrub[p.ID])) }),
        h("p", { class: "field-help", text: policy(p.Capabilities) }),
        p.LastError ? h("p", { class: "field-help mono", text: p.LastError }) : null,
        h("div", { class: "actions" },
          p.Capabilities && p.Capabilities.Activity === "login-required" ? h("button", { type: "button", class: "secondary", text: t("providers.confirmlogin"), onclick: async () => {
            await api("POST", "/api/v1/providers/" + encodeURIComponent(p.ID) + "/confirm-login", {}); announce(t("common.saved")); viewProviders();
          } }) : null,
          ty ? h("button", { type: "button", class: "secondary", text: t("providers.reconnect"), onclick: () => connectDialog(ty, { mode: "reconnect", id: p.ID, after: viewProviders }) }) : null,
          h("button", { type: "button", class: "danger", text: t("providers.remove"), onclick: async (e) => {
            if (!confirm(t("providers.remove.confirm", p.ID))) return;
            e.target.disabled = true;
            try { await api("DELETE", "/api/v1/providers/" + encodeURIComponent(p.ID)); viewProviders(); }
            catch (err) { e.target.disabled = false; e.target.after(errorBox(err)); }
          } })));
    });
    const unbuilt = Object.entries(ov.unavailable_providers || {}).map(([id, err]) => {
      const ty = typeInfo[typeOf[id]];
      return h("div", { class: "alert warning" }, h("strong", { text: id }), h("p", { text: t("providers.unavailable", err) }),
        ty ? h("button", { type: "button", text: t("providers.reconnect"), onclick: () => connectDialog(ty, { mode: "reconnect", id, after: viewProviders }) }) : null);
    });
    page(t("nav.providers"), ...unbuilt, h("div", { class: "grid wide" }, cards),
      h("h2", { text: t("providers.add") }), await catalog((ty) => connectDialog(ty, { mode: "add", after: viewProviders })));
  }

  // ---------- files ----------
  function currentDir() {
    const q = new URLSearchParams(location.hash.split("?")[1] || "");
    return q.get("dir") || "/";
  }

  function goDir(dir) { location.hash = "#/files?dir=" + encodeURIComponent(dir); }

  async function viewFiles() {
    const dir = currentDir();
    let entries;
    try { entries = await api("GET", "/api/v1/files?dir=" + encodeURIComponent(dir)); } catch (err) { page(t("nav.files"), errorBox(err)); return; }
    const parts = dir.split("/").filter(Boolean);
    const crumbs = h("nav", { class: "crumbs", "aria-label": "Breadcrumb" },
      h("button", { type: "button", class: "ghost", text: t("files.root"), onclick: () => goDir("/") }),
      parts.map((p, i) => ["/", h("button", { type: "button", class: "ghost", text: p, "aria-current": i === parts.length - 1 ? "page" : null,
        onclick: () => goDir("/" + parts.slice(0, i + 1).join("/")) })]));
    const join = (name) => (dir === "/" ? "" : dir) + "/" + name;
    const status = h("div", { "aria-live": "polite" });

    async function upload(files) {
      for (const f of files) {
        status.replaceChildren(h("p", { class: "muted", text: t("files.uploading", f.name) }));
        try { await api("POST", "/api/v1/files/upload?path=" + encodeURIComponent(join(f.name)) + "&mtime=" + f.lastModified, f); }
        catch (err) { status.replaceChildren(errorBox(err)); return; }
      }
      announce(t("common.done"));
      viewFiles();
    }

    const fileInput = h("input", { type: "file", multiple: true, class: "sr-only", id: "upload", onchange: (e) => upload([...e.target.files]) });
    const drop = h("div", { class: "drop", text: t("files.upload.drop") });
    drop.addEventListener("dragover", (e) => { e.preventDefault(); drop.classList.add("over"); });
    drop.addEventListener("dragleave", () => drop.classList.remove("over"));
    drop.addEventListener("drop", (e) => { e.preventDefault(); drop.classList.remove("over"); upload([...e.dataTransfer.files]); });

    const search = h("input", { type: "text", id: "search", placeholder: t("files.search"), "aria-label": t("files.search") });
    search.addEventListener("keydown", async (e) => {
      if (e.key !== "Enter") return;
      const q = search.value.trim();
      if (!q) { viewFiles(); return; }
      const found = await api("GET", "/api/v1/files/search?q=" + encodeURIComponent(q));
      table.replaceWith(table = fileTable(found || [], true));
    });

    function fileTable(list, flat) {
      if (!list.length) return h("p", { class: "muted", text: t("files.empty") });
      return h("table", null,
        h("thead", null, h("tr", null, h("th", { text: t("files.name") }), h("th", { class: "hide-sm", text: t("files.size") }),
          h("th", { class: "hide-sm", text: t("files.modified") }), h("th", null, h("span", { class: "sr-only", text: "Actions" })))),
        h("tbody", null, list.map((e) => h("tr", null,
          h("td", null, e.is_dir
            ? h("button", { type: "button", class: "linkish", text: "📁 " + e.name, onclick: () => goDir(e.path) })
            : h("span", { text: flat ? e.path : e.name })),
          h("td", { class: "num hide-sm", text: human(e.size) }),
          h("td", { class: "num hide-sm", text: when(e.mod_time) }),
          h("td", null, h("div", { class: "row" },
            e.is_dir ? null : h("a", { class: "button secondary", href: "/api/v1/files/download?path=" + encodeURIComponent(e.path), download: e.name, text: t("files.download") }),
            h("button", { type: "button", class: "ghost", text: t("files.rename"), onclick: async () => {
              const name = prompt(t("files.rename.prompt"), e.name);
              if (!name || name === e.name || name.includes("/")) return;
              try { await api("POST", "/api/v1/files/rename", { From: e.path, To: e.path.slice(0, e.path.length - e.name.length) + name }); viewFiles(); }
              catch (err) { status.replaceChildren(errorBox(err)); }
            } }),
            h("button", { type: "button", class: "ghost", "aria-label": t("files.delete") + " " + e.name, text: "🗑", onclick: async () => {
              if (!confirm(t("files.delete.confirm", e.name))) return;
              try { await api("DELETE", "/api/v1/files?path=" + encodeURIComponent(e.path) + "&recursive=" + (e.is_dir ? 1 : 0)); viewFiles(); }
              catch (err) { status.replaceChildren(errorBox(err)); }
            } })))))));
    }
    let table = fileTable(entries || [], false);
    page(t("nav.files"), crumbs,
      h("div", { class: "row" }, h("label", { class: "button", for: "upload", text: t("files.upload") }), fileInput,
        h("button", { type: "button", class: "secondary", text: t("files.newfolder"), onclick: async () => {
          const name = prompt(t("files.newfolder.prompt"));
          if (!name || name.includes("/")) return;
          try { await api("POST", "/api/v1/files/mkdir", { Path: join(name) }); viewFiles(); } catch (err) { status.replaceChildren(errorBox(err)); }
        } }), search),
      drop, status, table);
  }

  // ---------- activity ----------
  async function viewActivity() {
    let hist, ov;
    try { [hist, ov] = await Promise.all([api("GET", "/api/v1/history"), api("GET", "/api/v1/overview")]); }
    catch (err) { page(t("nav.activity"), errorBox(err)); return; }
    const out = h("div", { "aria-live": "polite" });
    const runBtn = (label, path) => h("button", { type: "button", class: "secondary", text: label, onclick: async (e) => {
      e.target.disabled = true;
      out.replaceChildren(h("p", { class: "muted", text: t("common.loading") }));
      try { const r = await api("POST", path, {}); out.replaceChildren(h("pre", { class: "card mono", text: JSON.stringify(r, null, 2) })); }
      catch (err) { out.replaceChildren(errorBox(err)); }
      e.target.disabled = false;
    } });
    page(t("nav.activity"),
      h("div", { class: "actions" }, runBtn(t("activity.scrub"), "/api/v1/scrub"), runBtn(t("activity.repair"), "/api/v1/repair")), out,
      h("h2", { text: t("activity.alerts") }), alertList(hist.alerts || [], false),
      h("h2", { text: t("activity.jobs") }),
      !(ov.jobs || []).length ? h("p", { class: "muted", text: t("activity.nojobs") }) :
      h("table", null, h("tbody", null, ov.jobs.map((j) => h("tr", null,
        h("td", { class: "mono", text: j.Name }), h("td", null, j.LastOK ? h("span", { class: "badge ok", text: "✓" }) : h("span", { class: "badge info", text: "–" })),
        h("td", { class: "muted", text: t("activity.job.last", when(j.LastEnd)) }), h("td", { text: t("activity.job.next", when(j.NextAt)) }))))),
      h("h2", { text: t("activity.events") }),
      (hist.events || []).length ? h("table", null, h("tbody", null, hist.events.map((ev) => h("tr", null,
        h("td", { class: "num", text: when(ev.At) }), h("td", { text: ev.ProviderID || "—" }), h("td", { class: "mono", text: ev.Kind }),
        h("td", null, h("span", { class: "badge " + (ev.OK ? "ok" : "warn"), text: ev.OK ? "✓" : "!" })), h("td", { text: ev.Detail })))))
        : h("p", { class: "muted", text: t("activity.none") }));
  }

  // ---------- settings ----------
  async function viewSettings() {
    let s;
    try { s = await api("GET", "/api/v1/settings"); } catch (err) { page(t("nav.settings"), errorBox(err)); return; }
    const field = (id, label, input) => [h("label", { for: id, text: label }), input];
    const num = (id, v, min, max, step) => h("input", { type: "number", id, value: v, min, max, step: step || 1 });
    const chk = (id, v) => h("input", { type: "checkbox", id, checked: v });
    const sel = (id, v, opts) => h("select", { id }, opts.map(([val, label]) => h("option", { value: val, selected: val === v, text: label })));
    const inputs = {
      level: num("level", s.compression_level, 1, 19), mode: sel("mode", s.compression_mode,
        [["adaptive", t("settings.compression.adaptive")], ["always", t("settings.compression.always")], ["never", t("settings.compression.never")]]),
      light: num("light", s.light_check_hours, 1, 168), scrub: num("scrub", s.scrub_days, 1, 365), pct: num("pct", s.scrub_percent, 0.1, 100, 0.1),
      desktop: chk("desktop", s.desktop_notifications), webhook: h("input", { type: "url", id: "webhook", value: s.webhook_url || "", placeholder: "https://" }),
      smtp: chk("smtp", s.smtp_enabled), host: h("input", { type: "text", id: "host", value: s.smtp_host || "" }),
      port: num("port", s.smtp_port || 587, 1, 65535), user: h("input", { type: "text", id: "user", value: s.smtp_username || "", autocomplete: "off" }),
      pass: h("input", { type: "password", id: "pass", autocomplete: "new-password", placeholder: s.smtp_password_set ? "••••••••" : "" }),
      from: h("input", { type: "email", id: "from", value: s.smtp_from || "" }), to: h("input", { type: "text", id: "to", value: (s.smtp_to || []).join(", ") }),
      language: sel("language", s.language, [["en", "English"], ["ar", "العربية"]]),
    };
    let chooser;
    try { chooser = await profileChooser(s.profile); } catch (err) { chooser = errorBox(err); }
    const msg = h("div", { "aria-live": "polite" });
    const form = h("form", { class: "stack", onsubmit: async (e) => {
      e.preventDefault();
      const picked = form.querySelector('input[name="profile"]:checked');
      const body = {
        profile: picked ? picked.value : s.profile,
        compression_level: Number(inputs.level.value), compression_mode: inputs.mode.value,
        light_check_hours: Number(inputs.light.value), scrub_days: Number(inputs.scrub.value), scrub_percent: Number(inputs.pct.value),
        desktop_notifications: inputs.desktop.checked, webhook_url: inputs.webhook.value.trim(),
        smtp_enabled: inputs.smtp.checked, smtp_host: inputs.host.value.trim(), smtp_port: Number(inputs.port.value),
        smtp_username: inputs.user.value.trim(), smtp_from: inputs.from.value.trim(),
        smtp_to: inputs.to.value.split(",").map((x) => x.trim()).filter(Boolean), smtp_password: inputs.pass.value,
        smtp_password_set: s.smtp_password_set, language: inputs.language.value,
      };
      try {
        await api("PUT", "/api/v1/settings", body);
        inputs.pass.value = "";
        msg.replaceChildren(h("p", { class: "badge ok", text: "✓ " + t("common.saved") }));
        announce(t("common.saved"));
        if (body.language !== lang) {
          document.cookie = "waha_lang=" + body.language + "; path=/; SameSite=Strict; max-age=31536000";
          location.reload();
        }
      } catch (err) { msg.replaceChildren(errorBox(err)); }
    } },
      h("section", { class: "card" }, h("h2", { text: t("settings.profile") }), chooser),
      h("section", { class: "card" }, h("h2", { text: t("settings.compression") }),
        field("level", t("settings.compression.level"), inputs.level), field("mode", t("settings.compression.mode"), inputs.mode)),
      h("section", { class: "card" }, h("h2", { text: t("settings.schedule") }),
        field("light", t("settings.schedule.light"), inputs.light), field("scrub", t("settings.schedule.scrub"), inputs.scrub),
        field("pct", t("settings.schedule.percent"), inputs.pct)),
      h("section", { class: "card" }, h("h2", { text: t("settings.notifications") }),
        h("label", { class: "inline", for: "desktop" }, inputs.desktop, t("settings.desktop")),
        field("webhook", t("settings.webhook"), inputs.webhook),
        h("h3", { text: t("settings.smtp") }), h("label", { class: "inline", for: "smtp" }, inputs.smtp, t("settings.smtp")),
        field("host", t("settings.smtp.host"), inputs.host), field("port", t("settings.smtp.port"), inputs.port),
        field("user", t("settings.smtp.user"), inputs.user), field("pass", t("settings.smtp.password"), inputs.pass),
        s.smtp_password_set ? h("p", { class: "field-help", text: t("settings.smtp.password.set") }) : null,
        field("from", t("settings.smtp.from"), inputs.from), field("to", t("settings.smtp.to"), inputs.to)),
      h("section", { class: "card" }, h("h2", { text: t("settings.language") }), field("language", t("settings.language"), inputs.language)),
      h("p", { class: "muted", text: t("settings.restart") }),
      h("div", { class: "actions" }, h("button", { type: "submit", text: t("common.save") })), msg);
    page(t("nav.settings"), form, securityCard());
  }

  // Passphrase change and new recovery key. Both need the current secret.
  function securityCard() {
    const pending = (res) => res && res.pending && Object.keys(res.pending).length
      ? h("p", { class: "alert warning", text: t("keys.pending", Object.keys(res.pending).sort().join(", ")) }) : null;
    const pw = (id, label, auto) => [h("label", { for: id, text: label }),
      h("input", { type: "password", id, autocomplete: auto, required: true })];

    const passMsg = h("div", { "aria-live": "polite" });
    const passForm = h("form", { class: "stack", onsubmit: async (e) => {
      e.preventDefault();
      const [cur, p1, p2] = ["k-cur", "k-new", "k-new2"].map((id) => passForm.querySelector("#" + id));
      if ([...p1.value].length < 12) { passMsg.replaceChildren(errorBox(new Error(t("setup.pass.short")))); return; }
      if (p1.value !== p2.value) { passMsg.replaceChildren(errorBox(new Error(t("setup.pass.mismatch")))); return; }
      try {
        const res = await api("POST", "/api/v1/keys/passphrase", { Current: cur.value, New: p1.value });
        cur.value = p1.value = p2.value = "";
        passMsg.replaceChildren(h("p", { class: "badge ok", text: "✓ " + t("keys.changed") }), pending(res));
        announce(t("keys.changed"));
      } catch (err) { passMsg.replaceChildren(errorBox(err)); }
    } }, pw("k-cur", t("keys.current"), "current-password"), pw("k-new", t("keys.newpass"), "new-password"),
      pw("k-new2", t("keys.newpass.again"), "new-password"),
      h("div", { class: "actions" }, h("button", { type: "submit", text: t("keys.change") })), passMsg);

    const rkMsg = h("div", { "aria-live": "polite" });
    const rkForm = h("form", { class: "stack", onsubmit: async (e) => {
      e.preventDefault();
      const cur = rkForm.querySelector("#k-rcur");
      try {
        const res = await api("POST", "/api/v1/keys/recovery", { Current: cur.value });
        cur.value = "";
        rkMsg.replaceChildren(h("p", { text: t("keys.newrk.done") }), h("div", { class: "rk", dir: "ltr" }, res.recovery_key),
          h("div", { class: "actions" }, h("button", { type: "button", class: "secondary", text: t("setup.rk.copy"), onclick: async () => {
            try { await navigator.clipboard.writeText(res.recovery_key); announce(t("common.done")); } catch (_) { /* select manually */ }
          } })), pending(res));
      } catch (err) { rkMsg.replaceChildren(errorBox(err)); }
    } }, h("p", { class: "field-help", text: t("keys.newrk.help") }), pw("k-rcur", t("keys.current"), "current-password"),
      h("div", { class: "actions" }, h("button", { type: "submit", class: "danger", text: t("keys.newrk") })), rkMsg);

    return h("section", { class: "card stack", "aria-labelledby": "sec-title" },
      h("h2", { id: "sec-title", text: t("settings.security") }), h("p", { class: "muted", text: t("settings.security.help") }),
      h("h3", { text: t("keys.change") }), passForm, h("h3", { text: t("keys.newrk") }), rkForm);
  }

  // ---------- start ----------
  async function start() {
    try { T = await (await fetch("/i18n.json", { credentials: "same-origin" })).json(); } catch (_) { T = {}; }
    setupChrome();
    window.addEventListener("hashchange", render);
    render();
  }
  start();
})();
