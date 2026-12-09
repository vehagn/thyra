"use strict";

const $ = (id) => document.getElementById(id);
let timer = null;

// The session is an HttpOnly cookie the server sets at login; this script never sees it.
async function api(method, path, body) {
  const opts = { method, cache: "no-store", credentials: "same-origin" };
  if (body !== undefined) {
    opts.headers = { "Content-Type": "application/json" };
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  if (res.status === 401 && path !== "/v1/login") { show(false, "Your session has ended. Log in again."); throw new Error("unauthorized"); }
  if (!res.ok) throw new Error(method + " " + path + ": " + res.status + " " + (await res.text()).trim());
  return res.status === 204 ? null : res.json();
}

function ago(iso) {
  if (!iso) return "-";
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 60) return Math.floor(s) + "s ago";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 172800) return Math.floor(s / 3600) + "h ago";
  return new Date(iso).toLocaleDateString();
}

function cell(text, cls) {
  const td = document.createElement("td");
  td.textContent = text || "-";
  if (cls) td.className = cls;
  return td;
}

function button(label, cls, onClick) {
  const b = document.createElement("button");
  b.textContent = label;
  if (cls) b.className = cls;
  b.addEventListener("click", onClick);
  return b;
}

function notes(m) {
  const out = [];
  if (m.state === "approved") {
    const mins = Math.round((new Date(m.approvedUntil) - Date.now()) / 60000);
    out.push("expires in " + mins + "m");
  }
  if (m.reenrol) out.push("asked again after enrolling");
  if (m.tokenMismatches) out.push(m.tokenMismatches + " wrong token(s)");
  if (!m.tokenSha256 && m.requests) out.push("no token");
  return out.join(", ");
}

function approveCommand(m) {
  return "just thyra-approve " + m.uuid + " <config.yaml> <token-sha256>";
}

async function act(method, path, what) {
  try {
    await api(method, path);
    await refresh();
    $("status").textContent = what;
  } catch (e) {
    $("status").textContent = e.message;
  }
}

function render(machines) {
  const rows = $("rows");
  rows.replaceChildren();
  $("empty").hidden = machines.length > 0;

  for (const m of machines) {
    const tr = document.createElement("tr");
    tr.append(
      cell(m.state, "state " + m.state),
      cell(m.uuid, "mono"),
      cell(m.serial, "mono"),
      cell(m.mac, "mono"),
      cell(m.remoteAddr, "mono"),
      cell(m.tokenSha256 ? m.tokenSha256.slice(0, 12) + "…" : "", "mono"),
      cell(ago(m.firstSeen)),
      cell(ago(m.lastSeen)),
      cell(notes(m), m.tokenMismatches || m.reenrol ? "warn" : ""),
    );

    const actions = document.createElement("td");
    actions.className = "actions";
    const id = encodeURIComponent(m.uuid);

    if (m.state !== "approved") {
      actions.append(button("Copy approve", "", async () => {
        await navigator.clipboard.writeText(approveCommand(m));
        $("status").textContent = "Copied the approve command for " + m.uuid;
      }));
    } else {
      actions.append(button("Revoke", "danger", () => act("DELETE", "/v1/machines/" + id + "/config", "Revoked " + m.uuid)));
    }
    actions.append(button("Forget", "danger", () => act("DELETE", "/v1/machines/" + id, "Forgot " + m.uuid)));

    tr.append(actions);
    rows.append(tr);
  }
}

async function refresh() {
  try {
    const data = await api("GET", "/v1/machines");
    render(data.machines || []);
    $("status").textContent = "Updated " + new Date().toLocaleTimeString();
  } catch (e) {
    if (e.message !== "unauthorized") $("status").textContent = e.message;
  }
}

function show(loggedIn, message) {
  $("login").hidden = loggedIn;
  $("machines").hidden = !loggedIn;
  $("logout").hidden = !loggedIn;
  if (message !== undefined) $("status").textContent = message;
  clearInterval(timer);
  if (loggedIn) {
    refresh();
    timer = setInterval(refresh, 5000);
  }
}

$("login").addEventListener("submit", async (e) => {
  e.preventDefault();
  const user = $("user").value.trim();
  const password = $("password").value;
  $("password").value = "";
  try {
    await api("POST", "/v1/login", { user, password });
    show(true, "");
  } catch (err) {
    $("status").textContent = err.message.replace(/^POST \/v1\/login: \d+ /, "");
  }
});

$("logout").addEventListener("click", async () => {
  try { await api("POST", "/v1/logout"); } catch (_) { /* the session is gone either way */ }
  show(false, "Logged out.");
});

(async () => {
  try {
    const s = await api("GET", "/v1/session");
    if (!s.loginEnabled) {
      $("login").hidden = true;
      $("disabled").hidden = false;
      return;
    }
    show(s.loggedIn);
  } catch (e) {
    $("status").textContent = e.message;
  }
})();
