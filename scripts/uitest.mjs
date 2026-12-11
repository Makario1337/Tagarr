// Browser test of the web UI over raw CDP (Node 22+, no dependencies). It creates the admin account, so run it
// against a fresh, throwaway instance, never one you use:
//   docker run -d --rm --name tagarr-uitest -p 127.0.0.1:8690:8689 tagarr:local
//   docker run -d --rm --name tagarr-chrome --network host chromedp/headless-shell
//   mkdir -p /tmp/shots && node scripts/uitest.mjs /tmp/shots      (BASE=http://... to change the target)
import { writeFileSync } from "node:fs";

const BASE = process.env.BASE || "http://localhost:8690";
const OUT = process.argv[2] || ".";
const results = [];
const check = (name, ok, extra = "") => { results.push({ name, ok, extra }); console.log(`${ok ? "PASS" : "FAIL"}  ${name}${extra ? "  — " + extra : ""}`); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const target = await (await fetch("http://127.0.0.1:9222/json/new?about:blank", { method: "PUT" })).json();
const ws = new WebSocket(target.webSocketDebuggerUrl);
await new Promise((r) => ws.addEventListener("open", r, { once: true }));
let seq = 0;
const pending = new Map();
const events = [];
const errors = [];
ws.addEventListener("message", (m) => {
  const msg = JSON.parse(m.data);
  if (msg.id && pending.has(msg.id)) {
    const { res, rej } = pending.get(msg.id);
    pending.delete(msg.id);
    msg.error ? rej(new Error(JSON.stringify(msg.error))) : res(msg.result);
  } else if (msg.method) {
    events.push(msg);
    if ((msg.method === "Log.entryAdded" && msg.params.entry.level === "error") ||
        (msg.method === "Runtime.consoleAPICalled" && msg.params.type === "error") || msg.method === "Runtime.exceptionThrown") errors.push(msg);
  }
});
const send = (method, params = {}) => new Promise((res, rej) => { const id = ++seq; pending.set(id, { res, rej }); ws.send(JSON.stringify({ id, method, params })); });
const ev = async (expr) => {
  const r = await send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true });
  if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
  return r.result.value;
};
const waitFor = async (expr, ms = 10000) => {
  const end = Date.now() + ms;
  while (Date.now() < end) { try { if (await ev(expr)) return true; } catch {} await sleep(100); }
  return false;
};
const loaded = () => new Promise((r) => { const t = setInterval(() => { const i = events.findIndex((e) => e.method === "Page.loadEventFired"); if (i >= 0) { events.splice(i, 1); clearInterval(t); r(); } }, 50); });
const nav = async (url) => { events.splice(0); const l = loaded(); await send("Page.navigate", { url }); await l; await sleep(300); };
const clickAndLoad = async (expr) => { const l = loaded(); await ev(expr); await l; await sleep(300); };
const shot = async (name) => { const r = await send("Page.captureScreenshot", { format: "png", captureBeyondViewport: true }); writeFileSync(`${OUT}/${name}.png`, Buffer.from(r.data, "base64")); };
const order = () => ev(`[...document.querySelectorAll("#provider-list > li")].map(li => li.dataset.name).join(",")`);

await send("Page.enable"); await send("Runtime.enable"); await send("Log.enable"); await send("Network.enable");
await send("Emulation.setDeviceMetricsOverride", { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
// CSP violations reach the page as events; record them (CDP-injected code isn't subject to the page's CSP).
await send("Page.addScriptToEvaluateOnNewDocument", { source: `window.__csp=[];document.addEventListener("securitypolicyviolation",e=>window.__csp.push(e.violatedDirective+" "+e.blockedURI+" "+(e.sourceFile||"")+":"+e.lineNumber));` });
const allCSP = [];
const collectCSP = async () => { try { allCSP.push(...(await ev("window.__csp || []"))); } catch {} };

// 1. First-run setup.
await nav(BASE + "/");
check("unauthenticated visit lands on setup", (await ev("location.pathname")) === "/setup");
await collectCSP();
await clickAndLoad(`(() => { const f = document.querySelector("form[action='/setup']");
  f.username.value = "admin"; f.password.value = "browser-pass-1"; f.confirm.value = "browser-pass-1"; f.requestSubmit(); })()`);
check("setup creates admin and opens dashboard", (await ev("location.pathname")) === "/" && (await ev(`document.querySelector("h1").textContent`)) === "Dashboard");
check("htmx loaded with eval disabled", await ev(`!!window.htmx && htmx.config.allowEval === false && htmx.config.includeIndicatorStyles === false`), await ev(`window.htmx ? htmx.version : "missing"`));

// 2. Dashboard polling.
const polls = () => events.filter((e) => e.method === "Network.requestWillBeSent" && e.params.request.url.endsWith("/partials/requests")).length;
const p0 = polls();
await sleep(11000);
check("dashboard polls recent requests every 10 s", polls() > p0, `${polls() - p0} poll(s) in 11 s`);
check("poll carries CSRF header", events.some((e) => e.method === "Network.requestWillBeSent" && e.params.request.url.endsWith("/partials/requests") && e.params.request.headers["X-CSRF-Token"]));
await collectCSP();
await shot("dashboard-light");

// 3. Sources: arrows.
await nav(BASE + "/sources");
const o0 = await order();
console.log("initial order:", o0);
await ev(`document.querySelector("#provider-musicbrainz button[title='Move down']").click()`);
const ok1 = await waitFor(`[...document.querySelectorAll("#provider-list > li")][1]?.dataset.name === "musicbrainz"`);
check("down arrow swaps the list in place", ok1, await order());
await ev(`document.querySelector("#provider-musicbrainz button[title='Move up']").click()`);
check("up arrow restores the order", await waitFor(`document.querySelector("#provider-list > li").dataset.name === "musicbrainz"`), await order());
check("first card's up arrow is disabled", await ev(`document.querySelector("#provider-list > li button[title='Move up']").disabled`));

// 4. Save in place.
await ev(`(() => { const f = document.querySelector("#provider-musicbrainz form"); f.contact.value = "tagarr-browser-test"; f.querySelector("button[type=submit]").click(); })()`);
check("Save shows 'Saved.' in the card", await waitFor(`document.querySelector("#provider-musicbrainz")?.textContent.includes("Saved.")`), "");
check("Save stayed on the page (HTMX swap, no navigation)", (await ev("location.pathname")) === "/sources");

// 5. Test connection.
await ev(`document.querySelector("#provider-musicbrainz button[hx-post$='/test']").click()`);
const tested = await waitFor(`document.querySelector("#test-musicbrainz")?.textContent.trim().length > 0`, 25000);
check("Test connection shows a result", tested, tested ? await ev(`document.querySelector("#test-musicbrainz").textContent.trim()`) : "no result");
await ev(`document.querySelector("#provider-spotify button[hx-post$='/test']").click()`);
await waitFor(`document.querySelector("#test-spotify")?.textContent.trim().length > 0`);
check("Test without credentials explains itself", (await ev(`document.querySelector("#test-spotify").textContent`)).includes("client secret are required"));

// 6. Drag and drop with real mouse events: deezer's handle onto the top card.
const box = (sel) => ev(`(() => { const r = document.querySelector(${JSON.stringify(sel)}).getBoundingClientRect(); return {x: r.x + r.width/2, y: r.y + r.height/2, top: r.y}; })()`);
await ev(`document.querySelector("#provider-deezer").scrollIntoView({block: "center"})`);
await sleep(200);
let h = await box("#provider-deezer .handle");
const mouse = (type, x, y) => send("Input.dispatchMouseEvent", { type, x, y, button: "left", buttons: type === "mouseReleased" ? 0 : 1, clickCount: 1 });
await send("Input.setInterceptDrags", { enabled: false }).catch(() => {});
await mouse("mousePressed", h.x, h.y);
for (let i = 1; i <= 5; i++) await mouse("mouseMoved", h.x, h.y - i * 10);
await ev(`window.scrollTo(0, 0)`);
await sleep(100);
const topCard = await box("#provider-list > li:first-child");
for (let i = 0; i <= 10; i++) await mouse("mouseMoved", topCard.x, topCard.top + 10 + i);
await mouse("mouseReleased", topCard.x, topCard.top + 12);
let dragged = await waitFor(`document.querySelector("#provider-list > li").dataset.name === "deezer"`, 4000);
let how = "real mouse drag";
if (!dragged) {
  // Headless Chrome may not start native drags from synthesized input; fall back to synthetic drag events,
  // which still exercise app.js's handlers and the htmx.ajax POST.
  how = "synthetic DragEvents (native drag not started by headless input)";
  await ev(`(() => {
    const li = document.querySelector("#provider-deezer"), top = document.querySelector("#provider-list > li");
    const dt = new DataTransfer(), r = top.getBoundingClientRect();
    li.querySelector(".handle").dispatchEvent(new MouseEvent("mousedown", {bubbles: true}));
    li.dispatchEvent(new DragEvent("dragstart", {bubbles: true, dataTransfer: dt}));
    top.dispatchEvent(new DragEvent("dragover", {bubbles: true, cancelable: true, dataTransfer: dt, clientY: r.top + 2}));
    li.dispatchEvent(new DragEvent("drop", {bubbles: true, cancelable: true, dataTransfer: dt}));
    li.dispatchEvent(new DragEvent("dragend", {bubbles: true, dataTransfer: dt}));
  })()`);
  dragged = await waitFor(`document.querySelector("#provider-list > li").dataset.name === "deezer"`, 4000);
}
await sleep(1000);
const afterDrag = await order();
await nav(BASE + "/sources");
const afterReload = await order();
check("drag reorder persists across reload", dragged && afterReload.startsWith("deezer,") && afterReload === afterDrag, `${how}; after reload: ${afterReload}`);
check("dragging doesn't leave draggable on cards", !(await ev(`!!document.querySelector(".provider[draggable]")`)));

// Restore the original order (as the drag handler does: POST the full order).
await ev(`htmx.ajax("POST", "/sources/order", {target: "#provider-list", swap: "outerHTML", values: {names: ${JSON.stringify(o0.split(","))}}})`);
check("order restored", await waitFor(`[...document.querySelectorAll("#provider-list > li")].map(li => li.dataset.name).join(",") === ${JSON.stringify(o0)}`), await order());
await collectCSP();
await shot("sources-light");

// 6a. Matching: enable Deezer (no credentials needed), fetch Portishead as Lidarr would, watch Deezer get matched.
await nav(BASE + "/sources");
await ev(`(() => { const f = document.querySelector("#provider-deezer form"); f.enabled.checked = true; f.querySelector("button[type=submit]").click(); })()`);
check("Deezer can be enabled", await waitFor(`document.querySelector("#provider-deezer")?.textContent.includes("Saved.")`), "");
const portishead = "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11";
await ev(`fetch("/api/v0.4/artist/${portishead}").then(r => r.status)`);
let matched = false;
for (let i = 0; i < 20 && !matched; i++) {
  await nav(BASE + "/artists/" + portishead);
  matched = await ev(`[...document.querySelectorAll("#providers tr")].some(r => r.textContent.includes("Deezer") && r.textContent.includes("linked in MusicBrainz"))`);
  if (!matched) await sleep(1500);
}
check("Deezer is matched through the MusicBrainz link", matched);
check("origin row is marked as the source", await ev(`[...document.querySelectorAll("#providers tr")].some(r => r.textContent.includes("MusicBrainz") && r.querySelector(".badge.src"))`));
// Albums are matched right after the artist link (same job): reload until they show.
let badges = 0;
for (let i = 0; i < 10 && badges <= 3; i++) {
  await nav(BASE + "/artists/" + portishead);
  badges = await ev(`document.querySelectorAll("#discography .badge.muted").length`);
  if (badges <= 3) await sleep(1000);
}
check("discography shows Deezer badges", badges > 3, String(badges));
await collectCSP();
await shot("artist-providers");

// 6b. Artist editor (manual artist: no upstream needed).
await nav(BASE + "/artists/new");
await clickAndLoad(`(() => { const f = document.querySelector("form[action='/artists/new']"); f.name.value = "UI Test Band"; f.type.value = "Group"; f.requestSubmit(); })()`);
const artistPath = await ev("location.pathname");
check("manual artist created, editor opens", /^\/artists\/[0-9a-f-]{36}$/.test(artistPath), artistPath);
check("editor shows provenance badges", await ev(`document.querySelectorAll("#field-name .badge.edit").length === 1`));

// Field save swaps the row in place.
await ev(`(() => { const f = document.querySelector("#field-overview form"); f.value.value = "Written in the browser test."; f.querySelector("button[type=submit]").click(); })()`);
check("field save swaps the row (saved badge)", await waitFor(`document.querySelector("#field-overview .badge.ok")?.textContent === "saved"`));
check("field save stayed on the page", (await ev("location.pathname")) === artistPath);
// Invalid value: inline error.
await ev(`(() => { const f = document.querySelector("#field-links form"); f.value.value = "javascript:alert(1)"; f.querySelector("button[type=submit]").click(); })()`);
check("invalid link shows an inline error", await waitFor(`document.querySelector("#field-links .flash.bad")?.textContent.includes("http(s) URL")`));
// Reset (overview had no upstream → reset button exists because overview is optional).
await ev(`document.querySelector("#field-overview button[hx-post$='/reset']").click()`);
check("reset swaps the row back", await waitFor(`!document.querySelector("#field-overview textarea").value && !document.querySelector("#field-overview button[hx-post$='/reset']")`));

// Image live preview (loaded by the browser straight from the URL; an unreachable URL is flagged).
const imgInput = `document.querySelector("#field-images input[name=image_url]")`;
await ev(`(() => { const i = ${imgInput}; i.value = "https://tagarr-test.invalid/cover.jpg"; i.dispatchEvent(new Event("input", {bubbles: true})); })()`);
check("image preview follows the URL", await waitFor(`document.getElementById(${imgInput}.dataset.preview).getAttribute("src") === "https://tagarr-test.invalid/cover.jpg"`));
check("unreachable image is flagged", await waitFor(`document.getElementById(${imgInput}.dataset.preview).classList.contains("broken")`, 8000));
await ev(`(() => { const i = ${imgInput}; i.value = "not a url"; i.dispatchEvent(new Event("input", {bubbles: true})); })()`);
check("invalid URL clears the preview", await waitFor(`!document.getElementById(${imgInput}.dataset.preview).getAttribute("src")`));
await collectCSP();

// Manual album with tracks, then the track editor.
await clickAndLoad(`(() => { const f = document.querySelector("form[action$='/albums']"); f.title.value = "Browser EP";
  f.tracks.value = "Track one | 3:00\\nTrack two"; f.requestSubmit(); })()`);
const albumPath = await ev("location.pathname");
check("manual album created, album editor opens", albumPath.startsWith("/albums/"), albumPath);
check("track rows rendered", (await ev(`document.querySelectorAll(".release tbody tr").length`)) === 5);
await ev(`(() => { const sec = document.querySelector(".release"); const t = sec.querySelectorAll("input[name=title]");
  t[0].value = "Track one (edit)"; t[2].value = "Track three"; sec.querySelector("button[type=submit]").click(); })()`);
check("track editor saves in place", await waitFor(`document.querySelector(".release .badge.ok")?.textContent === "saved"`));
check("track list updated", await ev(`[...document.querySelectorAll(".release input[name=title]")].slice(0,3).map(i => i.value).join("|") === "Track one (edit)|Track two|Track three"`),
  await ev(`[...document.querySelectorAll(".release input[name=title]")].slice(0,3).map(i => i.value).join("|")`));

// Hide it on the artist page (discography swap).
await nav(BASE + artistPath);
await ev(`document.querySelector("#discography button[hx-post*='hidden=1']").click()`);
check("hide swaps the discography", await waitFor(`document.querySelector("#discography .badge.warn")?.textContent === "hidden"`));
await ev(`document.querySelector("#discography button[hx-post*='hidden=0']").click()`);
check("show restores it", await waitFor(`document.querySelector("#discography .badge.ok")?.textContent === "served"`));
await collectCSP();
await shot("artist-editor");

// Delete asks for confirmation (accept it), then goes back to the list.
const dialog = new Promise((r) => { const t = setInterval(() => { const e = events.find((x) => x.method === "Page.javascriptDialogOpening");
  if (e) { clearInterval(t); send("Page.handleJavaScriptDialog", { accept: true }).then(r); } }, 50); });
const left = loaded();
await ev(`setTimeout(() => document.querySelector(".danger-zone button[type=submit]").click(), 0)`);
await dialog;
await left;
await sleep(300);
check("delete confirms and returns to the artist list", (await ev("location.pathname")) === "/artists");

// 7. Jobs page: live polling, settings, pause/resume, refresh all.
await nav(BASE + "/jobs");
check("jobs page in the sidebar nav", await ev(`!!document.querySelector('.nav a[href="/jobs"][aria-current=page]')`));
let jobPolls = 0;
const jobPollStart = events.length;
await sleep(7000);
jobPolls = events.slice(jobPollStart).filter((e) => e.method === "Network.requestWillBeSent" && e.params.request.url.endsWith("/partials/jobs")).length;
check("jobs list polls every 3 s", jobPolls >= 2, `${jobPolls} poll(s) in 7 s`);
await shot("jobs");
// The browser blocks an out-of-range number itself; skip that to check the server's validation too.
await ev(`document.querySelector("form[action='/jobs/settings']").noValidate = true; document.querySelector("input[name=interval_hours]").value = "0"`);
await clickAndLoad(`document.querySelector("form[action='/jobs/settings'] button[type=submit]").click()`);
check("invalid interval is refused with a message", await ev(`document.querySelector(".flash.bad")?.textContent.includes("refresh interval")`));
await ev(`document.querySelector("input[name=interval_hours]").value = "12"`);
await ev(`document.querySelector("input[name=concurrency]").value = "3"`);
await clickAndLoad(`document.querySelector("form[action='/jobs/settings'] button[type=submit]").click()`);
check("refresh settings saved", await ev(`document.querySelector(".flash.ok")?.textContent.includes("saved") && document.querySelector("input[name=interval_hours]").value === "12"`));
await clickAndLoad(`document.querySelector("form[action='/jobs/pause'] button").click()`);
check("pause shows the paused state", await ev(`document.querySelector(".nav .pill.warn")?.textContent.trim() === "paused" && !!document.querySelector("form[action='/jobs/pause'] button.primary")`));
await shot("jobs-paused");
await clickAndLoad(`document.querySelector("form[action='/jobs/pause'] button").click()`);
check("resume clears it", await ev(`!document.querySelector(".nav .pill.warn")`));
{
  const dialog = new Promise((r) => { const h = (m) => { const msg = JSON.parse(m.data); if (msg.method === "Page.javascriptDialogOpening") { ws.removeEventListener("message", h); send("Page.handleJavaScriptDialog", { accept: true }).then(r); } }; ws.addEventListener("message", h); });
  await clickAndLoad(`setTimeout(() => document.querySelector("form[action='/jobs/refresh-all'] button").click(), 0)`);
  await dialog;
  await sleep(500);
  check("refresh all confirms and reports", await ev(`/Queued \\d+ refresh jobs/.test(document.querySelector(".flash.ok")?.textContent || "")`), await ev(`document.querySelector(".flash")?.textContent || ""`));
}
await nav(BASE + "/");
check("dashboard shows the jobs tile", await ev(`!!document.querySelector('a.stat[href="/jobs"]')`));
await shot("dashboard");

// 8. Dark mode.
await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: "dark" }] });
await sleep(300);
// (body.app's background is a gradient built from --bg, so check the theme variable.)
check("dark mode applies dark background", await ev(`getComputedStyle(document.documentElement).getPropertyValue("--bg").trim() === "#0f1316"`),
  await ev(`getComputedStyle(document.documentElement).getPropertyValue("--bg")`));
await shot("sources-dark");
await nav(BASE + "/settings");
await shot("settings-dark");
await nav(BASE + "/");
await shot("dashboard-dark");
await nav(BASE + artistPath.replace(/.*/, "/artists"));
await shot("artists-dark");
await nav(BASE + "/jobs");
await shot("jobs-dark");
await collectCSP();

// 9. Logout.
await clickAndLoad(`document.querySelector("form.who button").click()`);
check("logout returns to login", (await ev("location.pathname")) === "/login");
await nav(BASE + "/settings");
check("after logout, pages require login again", (await ev("location.pathname")) === "/login");
await collectCSP();
await shot("login-dark");

// Console/CSP.
// The deliberately unreachable preview image is expected to fail.
// So is the 422 of the deliberately invalid refresh settings.
const errs = errors.filter((e) => !(e.params.entry && ((e.params.entry.url || "").includes("tagarr-test.invalid") ||
  ((e.params.entry.url || "").endsWith("/jobs/settings") && e.params.entry.text.includes("422")))));
check("no CSP violations", allCSP.length === 0, allCSP.join(" | "));
check("no console errors or exceptions", errs.length === 0, errs.map((e) => JSON.stringify(e.params).slice(0, 200)).join(" | "));

await fetch(`http://127.0.0.1:9222/json/close/${target.id}`);
ws.close();
const failed = results.filter((r) => !r.ok).length;
console.log(`\n${results.length - failed}/${results.length} passed`);
process.exit(failed ? 1 : 0);
