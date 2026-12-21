(() => {
  "use strict";
  const d = document, root = d.documentElement, $ = (id) => d.getElementById(id);
  const refresh = +root.dataset.refresh || 0, weight = +root.dataset.weight || 0.3;
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const fAbs = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const fDay = new Intl.DateTimeFormat(undefined, { weekday: "short", month: "short", day: "numeric", timeZone: "UTC" });
  const fTime = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const words = { operational: "operational", degraded: "degraded", partial_outage: "partial outage", major_outage: "major outage", maintenance: "maintenance", paused: "paused" };

  const span = (s) => {
    const m = Math.round(s / 60);
    if (m < 1) return s > 0 ? "under a minute" : "0 min";
    if (m < 60) return m + " min";
    const h = Math.floor(m / 60), r = m % 60;
    return h < 24 ? h + " h" + (r ? " " + r + " min" : "") : Math.floor(h / 24) + " d" + (h % 24 ? " " + (h % 24) + " h" : "");
  };
  const ago = (t) => {
    const s = (Date.now() - t) / 1000;
    return s < 60 ? "just now" : s < 86400 ? span(s) + " ago" : fAbs.format(t);
  };

  // Times in the visitor's zone; the server's text (page zone) stays without JS.
  function times(scope) {
    for (const el of scope.querySelectorAll("time[data-f]")) {
      const t = Date.parse(el.dateTime);
      if (isNaN(t)) continue;
      el.textContent = el.dataset.f === "ago" ? ago(t) : el.dataset.f === "time" ? fTime.format(t) : fAbs.format(t);
      el.title = new Date(t).toString();
    }
  }
  times(d);
  // A promise of the next update disappears once it has passed.
  const lapse = () => d.querySelectorAll("[data-until]").forEach((el) => { el.hidden = Date.parse(el.dataset.until) < Date.now(); });
  lapse();

  // Subscribe: absolute addresses, copy with a confirmation.
  for (const i of d.querySelectorAll("input[data-abs]")) {
    const pre = i.dataset.abs, rest = i.value.slice(pre.length);
    i.value = pre + location.origin + rest;
  }
  d.addEventListener("click", async (e) => {
    const b = e.target.closest && e.target.closest(".copy");
    if (!b) return;
    const input = b.parentElement.querySelector("input");
    try { await navigator.clipboard.writeText(input.value); } catch { input.select(); d.execCommand("copy"); }
    b.textContent = "Copied";
    b.classList.remove("done"); void b.offsetWidth; b.classList.add("done");
    setTimeout(() => { b.textContent = "Copy"; b.classList.remove("done"); }, 1600);
  });
  if ($("zone")) $("zone").textContent = "Times in " + zone;

  // Theme: Auto follows the system; a choice is remembered on this device.
  const theme = d.querySelector(".theme");
  if (theme) {
    const thumb = theme.querySelector(".thumb");
    const set = (t, save) => {
      root.dataset.theme = t;
      for (const b of theme.querySelectorAll("button")) {
        const on = b.dataset.t === t;
        b.setAttribute("aria-pressed", on);
        if (on) {
          thumb.style.width = b.offsetWidth + "px";
          thumb.style.transform = "translateX(" + b.offsetLeft + "px)";
        }
      }
      if (save) try { localStorage.setItem("kild-status-theme", t); } catch { /* private mode */ }
    };
    let saved = "auto";
    try { saved = localStorage.getItem("kild-status-theme") || "auto"; } catch { /* private mode */ }
    set(saved, false);
    theme.addEventListener("click", (e) => { const b = e.target.closest("button"); if (b) set(b.dataset.t, true); });
  }

  // Load animation: rows rise, bars draw from oldest to newest. Once; refreshes never replay it.
  const motion = root.dataset.motion !== "off" && !matchMedia("(prefers-reduced-motion: reduce)").matches;
  if (motion) {
    d.querySelectorAll(".row").forEach((r, i) => r.style.setProperty("--n", i));
    d.querySelectorAll(".strip").forEach((s) => [...s.children].forEach((b, i) => b.style.setProperty("--b", i)));
    root.classList.add("load");
    setTimeout(() => root.classList.remove("load"), 1200);
  }

  // ---- "Checked" ring and in-place refresh ----
  const ring = d.querySelector(".ring"), fg = ring && ring.querySelector(".fg"), checked = $("checked");
  let last = Date.now(), failed = 0, timer = 0, busy = false;
  // A published copy (D286) says how old it is, and warns past data-stale seconds.
  const copyStale = +root.dataset.stale || 0;
  let made = checked ? Date.parse(checked.dataset.at) : 0;
  function tick() {
    if (!checked) return;
    const s = Math.max(0, (Date.now() - last) / 1000);
    if (failed) {
      checked.textContent = "Offline. Retrying in " + Math.max(0, Math.ceil((next - Date.now()) / 1000)) + " s";
    } else if (copyStale && made) {
      const age = Math.max(0, (Date.now() - made) / 1000);
      checked.textContent = "Copy made " + (age < 60 ? "just now" : span(age) + " ago") + (age > copyStale ? ", may be out of date" : "");
    } else {
      checked.textContent = "Checked " + (s < 5 ? "just now" : s < 60 ? Math.floor(s) + " s ago" : span(s) + " ago");
    }
    checked.classList.toggle("late", copyStale ? Date.now() - made > copyStale * 1000 : refresh > 0 && s > refresh * 3);
    if (fg && refresh) fg.style.strokeDasharray = Math.min(100, (s / refresh) * 100) + " 100";
    lapse();
    d.querySelectorAll('time[data-f="ago"]').forEach((el) => { const t = Date.parse(el.dateTime); if (!isNaN(t)) el.textContent = ago(t); });
  }
  let next = 0;
  setInterval(tick, 1000);
  tick();

  function schedule(ms) {
    clearTimeout(timer);
    next = Date.now() + ms;
    if (!d.hidden) timer = setTimeout(pull, ms);
  }
  async function pull() {
    if (busy) return;
    busy = true;
    const spin = setTimeout(() => ring && ring.classList.add("busy"), 300);
    try {
      const r = await fetch(location.pathname + location.search, { cache: "no-cache", headers: { Accept: "text/html" } });
      if (!r.ok && r.status !== 304) throw new Error(r.status);
      const doc = new DOMParser().parseFromString(await r.text(), "text/html");
      apply(doc);
      const c = doc.getElementById("checked");
      if (c) made = Date.parse(c.dataset.at);
      failed = 0;
      last = Date.now();
      ring && ring.classList.remove("off");
      schedule(refresh * 1000);
    } catch {
      failed++;
      ring && ring.classList.add("off");
      schedule(failed <= 4 ? 5000 * 2 ** (failed - 1) : refresh * 1000);
    } finally {
      clearTimeout(spin);
      ring && ring.classList.remove("busy");
      busy = false;
      tick();
    }
  }
  if (refresh > 0) {
    schedule(refresh * 1000);
    d.addEventListener("visibilitychange", () => {
      if (d.hidden) clearTimeout(timer);
      else if (Date.now() - last > refresh * 1000) pull();
      else schedule(refresh * 1000 - (Date.now() - last));
    });
  }

  // Replace only the blocks whose data-rev changed; keep open <details> and focus.
  function adopt(old, fresh) {
    for (const det of fresh.querySelectorAll("details[id]")) {
      const was = $(det.id);
      if (was) det.open = was.open;
    }
    if (fresh.matches("details[id]") && old.matches("details")) fresh.open = old.open;
    const node = d.importNode(fresh, true);
    old.replaceWith(node);
    times(node);
    return node;
  }
  function apply(doc) {
    const said = [];
    const nb = doc.getElementById("banner"), ob = $("banner");
    if (nb && ob && nb.dataset.rev !== ob.dataset.rev) {
      const changed = nb.dataset.h !== ob.dataset.h;
      const n = adopt(ob, nb);
      if (changed) { n.classList.add("chg"); said.push("Status changed to " + words[n.dataset.h] + "."); }
    }
    for (const id of ["active", "upcoming", "past"]) {
      const nn = doc.getElementById(id), on = $(id);
      if (!nn || !on || nn.dataset.rev === on.dataset.rev) continue;
      const before = new Map([...on.querySelectorAll("[id^=inc-]")].map((e) => [e.id, e.dataset.rev]));
      const n = adopt(on, nn);
      for (const inc of n.querySelectorAll("article[id^=inc-]")) {
        if (!before.has(inc.id)) { inc.classList.add("new"); said.push("New incident: " + inc.dataset.title + "."); }
        else if (before.get(inc.id) !== inc.dataset.rev) said.push("New update on " + inc.dataset.title + ".");
      }
    }
    const ns = doc.getElementById("services"), os = $("services");
    if (ns && os && ns.dataset.rev !== os.dataset.rev) {
      const ids = (s) => [...s.querySelectorAll(":scope > details")].map((g) => g.id + ":" + [...g.querySelectorAll(".row")].map((r) => r.id).join()).join("|");
      if (ids(ns) !== ids(os)) adopt(os, ns); // a service came or went: redraw the list, no animation
      else {
        os.dataset.rev = ns.dataset.rev;
        for (const g of ns.querySelectorAll(":scope > details")) {
          const og = $(g.id);
          if (!og || og.dataset.rev === g.dataset.rev) continue;
          og.dataset.rev = g.dataset.rev;
          og.querySelector("summary").replaceWith(d.importNode(g.querySelector("summary"), true));
          for (const r of g.querySelectorAll(".row")) {
            const or = $(r.id);
            if (!or || or.dataset.rev === r.dataset.rev) continue;
            const n = adopt(or, r);
            if (or.dataset.h !== r.dataset.h) {
              n.classList.add("chg");
              said.push(n.querySelector(".name").textContent + " is now " + words[r.dataset.h] + ".");
            }
          }
        }
      }
    }
    d.title = doc.title;
    const fi = doc.getElementById("favicon");
    if (fi) $("favicon").href = fi.href;
    const live = $("live");
    if (said.length && live) live.textContent = said.slice(0, 3).join(" ");
  }

  // ---- bar tooltip: pointer, touch scrub and keyboard ----
  const tip = $("tip");
  const cls = { o: "s-operational", d: "s-degraded", p: "s-partial_outage", x: "s-major_outage", u: "s-paused", n: "" };
  const sym = { o: "i-ok", d: "i-deg", p: "i-part", x: "i-maj", u: "i-pau" };
  const word = { o: "No disruption", d: "Minor disruption", p: "Partial outage", x: "Major outage", u: "Paused", n: "No data" };
  let strip = null, idx = -1, hideT = 0;
  const bars = (s) => [...s.children].filter((b) => b.offsetWidth > 0);
  const esc = (s) => s.replace(/[&<>"]/g, (c) => "&#" + c.charCodeAt(0) + ";");
  function show(s, i, slide) {
    const list = bars(s);
    if (!list.length) return;
    i = Math.max(0, Math.min(list.length - 1, i));
    const bar = list[i], all = [...s.children], at = all.indexOf(bar);
    const day = new Date(Date.parse(s.dataset.start + "T00:00:00Z") + at * 864e5);
    const code = bar.className.replace(/\bon\b/, "").trim() || "o";
    const isToday = at === all.length - 1;
    let h = '<div class="th"><span>' + fDay.format(day) + "</span><span>" + (isToday ? "Today so far" : "") + "</span></div>";
    h += '<div class="ts ' + cls[code] + '">' + (sym[code] ? '<svg class="ic sm"><use href="#' + sym[code] + '"/></svg>' : "") + word[code] + "</div>";
    if (bar.dataset.s) {
      const [deg, part, maj, mnt, pau, obs] = bar.dataset.s.split(",").map(Number);
      const row = (k, v) => (v >= 60 ? '<div class="tr"><span>' + k + "</span><span>" + span(v) + "</span></div>" : "");
      h += row("Major outage", maj) + row("Partial outage", part) + row("Degraded", deg) + row("Maintenance", mnt) + row("Paused", pau);
      if (obs > 0) h += '<div class="tr"><span>Uptime that day</span><span>' + (Math.floor(10000 * (1 - (maj + weight * part) / obs)) / 100).toFixed(2) + "%</span></div>";
    } else if (code === "n") {
      const first = all.findIndex((b) => !b.classList.contains("n"));
      h += '<div class="tr"><span>No data recorded.' + (first > at ? " Tracking started " + fDay.format(new Date(Date.parse(s.dataset.start + "T00:00:00Z") + first * 864e5)) + "." : "") + "</span></div>";
    } else h += '<div class="tr"><span>No downtime recorded.</span></div>';
    const from = day.getTime(), to = from + 864e5, incs = [];
    for (const el of d.querySelectorAll("[id^=inc-][data-from]")) {
      const a = Date.parse(el.dataset.from), b = el.dataset.to ? Date.parse(el.dataset.to) : Date.now();
      if (a < to && b >= from) incs.push('<a href="#' + el.id + '">' + esc(el.dataset.title || "Incident") + "</a>");
    }
    if (incs.length) h += "<hr>" + incs.slice(0, 4).join("");
    tip.innerHTML = h;
    if (strip && strip !== s) strip.querySelectorAll(".on").forEach((b) => b.classList.remove("on"));
    s.querySelectorAll(".on").forEach((b) => b.classList.remove("on"));
    if (d.activeElement === s) bar.classList.add("on");
    strip = s; idx = i;
    const r = bar.getBoundingClientRect(), sr = s.getBoundingClientRect(), w = tip.offsetWidth, th = tip.offsetHeight;
    const x = Math.max(8, Math.min(innerWidth - w - 8, r.left + r.width / 2 - w / 2));
    const y = sr.top - th - 8 >= 8 ? sr.top - th - 8 : sr.bottom + 8;
    tip.classList.toggle("slide", !!slide && tip.classList.contains("on"));
    tip.style.setProperty("--x", x + "px");
    tip.style.setProperty("--y", y + "px");
    tip.classList.add("on");
    clearTimeout(hideT);
  }
  function hide(now) {
    clearTimeout(hideT);
    hideT = setTimeout(() => {
      tip.classList.remove("on", "slide");
      if (strip) strip.querySelectorAll(".on").forEach((b) => b.classList.remove("on"));
      strip = null;
    }, now ? 0 : 80);
  }
  const barAt = (s, x) => { const r = s.getBoundingClientRect(), n = bars(s).length; return Math.floor(((x - r.left) / r.width) * n); };
  d.addEventListener("pointermove", (e) => {
    const s = e.target.closest && e.target.closest(".strip");
    if (s) { const i = barAt(s, e.clientX); if (s !== strip || i !== idx) show(s, i, s === strip); }
    else if (strip && !e.target.closest(".tip")) hide();
  });
  d.addEventListener("pointerdown", (e) => {
    const s = e.target.closest(".strip");
    if (s) show(s, barAt(s, e.clientX));
    else if (!e.target.closest(".tip")) hide(true);
  });
  tip.addEventListener("pointerenter", () => clearTimeout(hideT));
  tip.addEventListener("pointerleave", () => hide());
  d.addEventListener("focusin", (e) => { if (e.target.classList && e.target.classList.contains("strip")) show(e.target, bars(e.target).length - 1); });
  d.addEventListener("focusout", (e) => { if (e.target === strip) hide(true); });
  d.addEventListener("keydown", (e) => {
    const s = e.target;
    if (!s.classList || !s.classList.contains("strip")) return;
    const n = bars(s).length, k = e.key;
    const to = k === "ArrowLeft" ? idx - 1 : k === "ArrowRight" ? idx + 1 : k === "Home" ? 0 : k === "End" ? n - 1 : null;
    if (k === "Escape") { hide(true); return; }
    if (to === null) return;
    e.preventDefault();
    show(s, to, true);
  });
  addEventListener("scroll", () => strip && hide(true), { passive: true });
})();
