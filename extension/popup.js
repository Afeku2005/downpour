const $ = id => document.getElementById(id);
(async () => {
  chrome.runtime.sendMessage({ do: "ping" }).then(r => $("status").textContent = r.ok ? "Connected to Downpour" : r.error);
  $("on").checked = (await chrome.storage.local.get({ on: true })).on;
  $("on").onchange = e => chrome.storage.local.set({ on: e.target.checked });
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  const list = tab ? (await chrome.storage.session.get({ ["tab" + tab.id]: [] }))["tab" + tab.id] : [];
  $("none").hidden = list.length > 0;
  for (const m of list) {
    const li = document.createElement("li"), box = document.createElement("div"), b = document.createElement("b"), s = document.createElement("small"), go = document.createElement("button");
    b.textContent = b.title = tab.title || m.url;
    let file = new URL(m.url).pathname.split("/").pop();
    try { file = decodeURIComponent(file); } catch {}
    s.textContent = [m.size && (m.size / 1048576).toFixed(1) + " MB", file.slice(-30)].filter(Boolean).join(" · ");
    go.textContent = "Download";
    go.onclick = async () => {
      go.disabled = true;
      const r = await chrome.runtime.sendMessage({ do: "add", url: m.url, referrer: tab.url, name: tab.title || "" });
      go.textContent = r.ok ? "Started" : "Download";
      if (r.error) { go.disabled = false; $("status").textContent = r.error; }
    };
    box.append(b, s); li.append(box, go); $("list").append(li);
  }
})();
