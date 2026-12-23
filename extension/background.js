const APP = "http://127.0.0.1:17890"; // same port as main.go

async function send(path, body) {
  const r = await fetch(APP + path, { method: "POST", body: JSON.stringify(body || {}) });
  const j = await r.json();
  if (!r.ok) throw new Error(j.error);
  return j;
}

async function add(url, { referrer = "", name = "" } = {}) {
  // Only cookies the browser itself would send to this address.
  const cookies = await chrome.cookies.getAll({ url }).catch(() => []);
  return send("/ext/add", { url, referrer, name, userAgent: navigator.userAgent, cookie: cookies.map(c => `${c.name}=${c.value}`).join("; ") });
}

const isOn = async () => (await chrome.storage.local.get({ on: true })).on;
const say = message => chrome.notifications.create({ type: "basic", iconUrl: "icon.png", title: "Downpour", message });

// Hold the browser's own download while Downpour checks the link. If Downpour
// is closed or can't fetch the file, the browser carries on by itself.
chrome.downloads.onCreated.addListener(async item => {
  const url = item.url, final = item.finalUrl || url;
  if (item.state !== "in_progress" || item.byExtensionId || !/^https?:/.test(final) || final.startsWith(APP) || !(await isOn())) return;
  await chrome.downloads.pause(item.id).catch(() => {});
  const opts = { referrer: item.referrer || "" };
  try {
    await add(url, opts).catch(e => {
      if (final === url || e instanceof TypeError) throw e;
      return add(final, opts);
    });
  } catch {
    chrome.downloads.resume(item.id).catch(() => {});
    return;
  }
  await chrome.downloads.cancel(item.id).catch(() => {});
  chrome.downloads.erase({ id: item.id });
});

chrome.runtime.onInstalled.addListener(() => {
  chrome.contextMenus.removeAll(() => chrome.contextMenus.create({ id: "get", title: "Download with Downpour", contexts: ["link", "video", "audio", "image"] }));
});
chrome.contextMenus.onClicked.addListener(async (info, tab) => {
  const url = info.mediaType && /^https?:/.test(info.srcUrl) ? info.srcUrl : info.linkUrl || info.srcUrl;
  if (!/^https?:/.test(url || "")) return say("This video is streamed in pieces, so there is no single file to download.");
  try { await add(url, { referrer: info.pageUrl || tab?.url }); say("Download started."); } catch (e) { say(explain(e)); }
});
const explain = e => e instanceof TypeError ? "Downpour isn't running. Open it and try again." : e.message;

// Notice video and audio files that pages load, and list them in the popup.
const key = tab => "tab" + tab;
let queue = Promise.resolve(); // storage updates happen one at a time
const edit = (tab, fn) => queue = queue.then(async () => {
  const k = key(tab), list = fn((await chrome.storage.session.get({ [k]: [] }))[k]);
  await chrome.storage.session.set({ [k]: list });
  await chrome.action.setBadgeText({ tabId: tab, text: list.length ? String(list.length) : "" });
}).catch(() => {});

chrome.webRequest.onHeadersReceived.addListener(d => {
  if (d.tabId < 0) return;
  if (d.statusCode !== 200 && d.statusCode !== 206) return;
  const h = Object.fromEntries(d.responseHeaders.map(x => [x.name.toLowerCase(), x.value || ""]));
  if (d.type === "main_frame") {
    // A new page starts a new list. Clicking a download also lands here, but
    // leaves the page as it was.
    if (/html/.test(h["content-type"]) && !/^attachment/i.test(h["content-disposition"])) edit(d.tabId, () => []);
    return;
  }
  const type = (h["content-type"] || "").split(";")[0].toLowerCase(), u = new URL(d.url);
  const media = /^(video|audio)\//.test(type) || /\.(mp4|mkv|webm|avi|mov|m4v|mp3|m4a|flac)$/i.test(u.pathname);
  // Small pieces of a stream aren't files anyone wants.
  if (!media || type === "video/mp2t" || /\.(ts|m4s)$/i.test(u.pathname) || /(^|\.)googlevideo\.com$/.test(u.hostname)) return;
  const size = +(h["content-range"]?.split("/")[1] || h["content-length"]) || 0;
  if (size && size < 300000) return;
  edit(d.tabId, list => list.some(m => m.url === d.url) ? list : [...list, { url: d.url, size, type }].slice(-30));
}, { urls: ["http://*/*", "https://*/*"], types: ["main_frame", "media", "xmlhttprequest", "other"] }, ["responseHeaders"]);
chrome.tabs.onRemoved.addListener(tab => chrome.storage.session.remove(key(tab)));

chrome.runtime.onMessage.addListener((msg, from, done) => {
  (msg.do === "add" ? add(msg.url, msg) : send("/ext/ping")).then(() => done({ ok: true }), e => done({ error: explain(e) }));
  return true;
});
