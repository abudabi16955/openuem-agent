let packages = [];
let statuses = {};
// package id -> time the install was requested. The entry bridges the gap until the
// task shows up in /api/status and is dropped when the task finishes or vanishes.
let pendingInstalls = new Map();
const PENDING_INSTALL_GRACE_MS = 30000;
let selectedCategory = "all";
let searchQuery = "";

// S-15: Retrieve session auth token injected by local TrayServer
const apiToken = document.querySelector('meta[name="openuem-token"]')?.getAttribute('content') || '';

function authHeaders(extraHeaders = {}) {
  const headers = { ...extraHeaders };
  if (apiToken) {
    headers['Authorization'] = `Bearer ${apiToken}`;
  }
  return headers;
}

function escapeAttr(value) {
  return String(value).replace(/[&"<>]/g, c => ({ "&": "&amp;", '"': "&quot;", "<": "&lt;", ">": "&gt;" }[c]));
}

function renderIcon(pkg) {
  const name = pkg.name || "";
  const pkgId = pkg.id || pkg.ID || "";

  // Icons are excluded from the catalog payload (a single base64 icon can far
  // exceed the IPC frame limit). Render a placeholder and fetch it lazily.
  if (!pkg.has_icon || !pkgId) {
    return "";
  }
  return `<img class="card-icon" data-icon-for="${escapeAttr(pkgId)}" alt="${escapeAttr(name)}">`;
}

// Per-session icon cache: every icon is fetched at most once and then reused by
// every card that is (re)built. iconPromises de-duplicates in-flight requests,
// iconUrls lets a rebuilt card get its icon synchronously (no empty-icon flash).
const iconPromises = new Map();
const iconUrls = new Map();
const hydratedImages = new WeakSet();

function clearIconCache() {
  iconPromises.clear();
  iconUrls.clear();
}

// Resolves to the icon URL, or null when the package has no usable icon.
// Transient failures are not cached so a later card build can retry.
function loadIcon(pkgId) {
  if (iconUrls.has(pkgId)) {
    return Promise.resolve(iconUrls.get(pkgId));
  }
  if (iconPromises.has(pkgId)) {
    return iconPromises.get(pkgId);
  }
  const promise = (async () => {
    try {
      const res = await fetch("/api/icon?package_id=" + encodeURIComponent(pkgId), { headers: authHeaders() });
      if (!res.ok) {
        iconPromises.delete(pkgId);
        return null;
      }
      const data = await res.json();
      const url = data && data.success && data.icon_url ? data.icon_url : null;
      if (url) {
        iconUrls.set(pkgId, url);
      } else {
        iconPromises.set(pkgId, Promise.resolve(null));
      }
      return url;
    } catch (e) {
      // A missing icon must never block the catalog.
      iconPromises.delete(pkgId);
      return null;
    }
  })();
  iconPromises.set(pkgId, promise);
  return promise;
}

async function hydrateIcons(container) {
  if (!container || typeof container.querySelectorAll !== "function") {
    return;
  }
  const icons = Array.from(container.querySelectorAll("img[data-icon-for]"))
    .filter(img => !hydratedImages.has(img));
  await Promise.all(icons.map(async (img) => {
    const pkgId = img.getAttribute("data-icon-for");
    if (!pkgId) return;
    hydratedImages.add(img);
    if (iconUrls.has(pkgId)) {
      img.src = iconUrls.get(pkgId);
      return;
    }
    const url = await loadIcon(pkgId);
    if (url) {
      img.src = url;
    }
  }));
}

function getStatusLabel(status) {
  switch (status) {
    case "available":
      return t("statusAvailable");
    case "queued":
      return t("statusQueued");
    case "downloading":
      return t("statusDownloading");
    case "installing":
      return t("statusInstalling");
    case "installed":
      return t("statusInstalled");
    case "failed":
      return t("statusFailed");
    default:
      return t("statusProcessing");
  }
}

// Compare two version strings (semver / numeric / alphanumeric)
function compareVersions(v1, v2) {
  if (!v1 && !v2) return 0;
  if (!v1) return -1;
  if (!v2) return 1;

  const clean = v => String(v).trim().replace(/^v/i, '');
  const p1 = clean(v1).split(/[\.\-_+]/);
  const p2 = clean(v2).split(/[\.\-_+]/);
  const maxLen = Math.max(p1.length, p2.length);

  for (let i = 0; i < maxLen; i++) {
    const s1 = p1[i] || '';
    const s2 = p2[i] || '';
    const n1 = parseInt(s1, 10);
    const n2 = parseInt(s2, 10);

    const isNum1 = !isNaN(n1) && /^\d+$/.test(s1);
    const isNum2 = !isNaN(n2) && /^\d+$/.test(s2);

    if (isNum1 && isNum2) {
      if (n1 < n2) return -1;
      if (n1 > n2) return 1;
      continue;
    }
    if (isNum1 && !isNum2) return 1;
    if (!isNum1 && isNum2) return -1;

    const cmp = s1.toLowerCase().localeCompare(s2.toLowerCase());
    if (cmp !== 0) return cmp;
  }
  return 0;
}

function showToast(message, isError = false) {
  const toast = document.getElementById("toast");
  if (!toast) return;
  toast.textContent = message;
  toast.style.background = isError ? "#dc2626" : "#1e293b";
  toast.style.display = "block";
  setTimeout(() => {
    toast.style.display = "none";
  }, 3500);
}

function applyLocales() {
  const appTitle = document.getElementById("appTitle");
  if (appTitle) appTitle.textContent = t("appTitle");
  const catalogSubtitle = document.getElementById("catalogSubtitle");
  if (catalogSubtitle) catalogSubtitle.textContent = t("catalogSubtitle");
  const searchInput = document.getElementById("searchInput");
  if (searchInput) searchInput.placeholder = t("searchPlaceholder");
  const syncBtn = document.getElementById("syncBtn");
  if (syncBtn) syncBtn.title = t("syncTitle");
  const syncBtnText = document.getElementById("syncBtnText");
  if (syncBtnText) syncBtnText.textContent = t("syncButton");
  const loadingState = document.getElementById("loadingState");
  if (loadingState) loadingState.textContent = t("loadingCatalog");
}

async function fetchCatalog() {
  try {
    const res = await fetch("/api/catalog", {
      headers: authHeaders()
    });
    const data = await res.json();
    if (data.success && data.catalog && data.catalog.packages) {
      packages = data.catalog.packages;
      populateCategories();
      renderPackages();
    }
  } catch (err) {
    console.error("Failed to fetch catalog:", err);
  }
}

const handledInstalledTasks = new Set();

async function fetchStatuses() {
  try {
    const res = await fetch("/api/status", {
      headers: authHeaders()
    });
    const data = await res.json();
    if (data.success) {
      await applyStatusResponse(data);
    }
  } catch (err) {
    console.error("Failed to fetch statuses:", err);
  }
}

// Reconcile the UI with one /api/status response. An empty installation queue
// is a valid state: the IPC layer may omit `tasks` (omitempty), so a missing or
// non-array value is normalized to an empty list before diffing. Without this,
// a completed uninstall would keep the previous "installed" status until a
// full page reload.
async function applyStatusResponse(data) {
  const tasks = Array.isArray(data.tasks) ? data.tasks : [];
  let edgeInstalledDetected = false;
  const seenPackages = new Set();

  tasks.forEach(task => {
    if (!task || !task.package_id) {
      return;
    }

    seenPackages.add(task.package_id);
    const prevStatus = statuses[task.package_id];
    statuses[task.package_id] = task.status;

    if (task.status === "installed" || task.status === "failed") {
      pendingInstalls.delete(task.package_id);
    }

    // Edge detection: only trigger on transition to installed that has not been handled yet
    const taskKey = task.id || `${task.package_id}_${task.finished_at || task.status}`;
    if (task.status === "installed" && !handledInstalledTasks.has(taskKey)) {
      handledInstalledTasks.add(taskKey);

      // Optimistically update installed version in UI immediately
      const pkg = packages.find(p => p.id === task.package_id);
      if (pkg) {
        pkg.installed_version = pkg.version;
      }

      // Trigger catalog refresh strictly on edge transition
      if (prevStatus && prevStatus !== "installed") {
        edgeInstalledDetected = true;
      }
    }
  });

  // Drop statuses for packages that no longer have a task (for example after a
  // self-service uninstall) so a stale "installed" badge does not survive until
  // the next full reload.
  let staleStatusDetected = false;
  Object.keys(statuses).forEach(pkgID => {
    if (!seenPackages.has(pkgID)) {
      delete statuses[pkgID];
      staleStatusDetected = true;
    }
  });

  // A request whose task never appears (or disappeared without "installed"/"failed")
  // must not leave its card on "Processing..." forever. The grace period covers the
  // short window before a freshly requested task is listed.
  const now = Date.now();
  pendingInstalls.forEach((requestedAt, pkgID) => {
    if (!seenPackages.has(pkgID) && now - requestedAt >= PENDING_INSTALL_GRACE_MS) {
      pendingInstalls.delete(pkgID);
    }
  });

  // A vanished task means the installed state may have changed (uninstall),
  // so refresh the catalog to recompute installed_version from the store.
  if (edgeInstalledDetected || staleStatusDetected) {
    await fetchCatalog();
  } else {
    renderPackages();
  }
}

async function syncCatalog() {
  const syncBtn = document.getElementById("syncBtn");
  if (syncBtn) {
    syncBtn.classList.add("spinning");
    syncBtn.disabled = true;
  }
  try {
    const res = await fetch("/api/sync", {
      method: "POST",
      headers: authHeaders({ "Content-Type": "application/json" })
    });
    const data = await res.json();
    if (data.success) {
      showToast(t("syncSuccess"));
      // An explicit sync may change icons: drop the per-session caches once.
      clearIconCache();
      cardCache.clear();
      if (data.catalog && data.catalog.packages) {
        packages = data.catalog.packages;
        populateCategories();
        renderPackages();
      } else {
        await fetchCatalog();
      }
      await fetchStatuses();
    } else {
      showToast(data.error || t("syncFailed"), true);
    }
  } catch (err) {
    console.error("Sync error:", err);
    showToast(t("syncFailed"), true);
  } finally {
    if (syncBtn) {
      syncBtn.classList.remove("spinning");
      syncBtn.disabled = false;
    }
  }
}

function populateCategories() {
  const select = document.getElementById("categorySelect");
  if (!select) return;
  const categories = new Set();
  packages.forEach(p => {
    if (p.category) categories.add(p.category);
  });

  const current = select.value;
  select.innerHTML = `<option value="all">${t("allCategories")}</option>`;
  categories.forEach(cat => {
    const opt = document.createElement("option");
    opt.value = cat;
    opt.textContent = cat;
    select.appendChild(opt);
  });
  select.value = current || "all";
}

function escapeHtml(value) {
  return String(value).replace(/[&<>]/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;" }[c]));
}

// What a card shows for the current task status / installed version. Pure, so
// the same value drives both the first render and in-place updates.
function packageViewState(pkg) {
  const pkgId = pkg.id || pkg.ID;
  const pkgVer = pkg.version || "1.0";
  const installedVer = pkg.installed_version || "";
  const taskStatus = statuses[pkgId] || "";
  const isPending = pendingInstalls.has(pkgId);

  if (isPending || taskStatus === "queued" || taskStatus === "downloading" || taskStatus === "installing") {
    const badgeText = getStatusLabel(taskStatus);
    return {
      badgeClass: taskStatus === "queued" ? "queued" : (taskStatus === "downloading" ? "downloading" : "installing"),
      badgeText,
      btnClass: "btn",
      btnText: `${badgeText}...`,
      installable: false,
    };
  }
  if (taskStatus === "failed") {
    return { badgeClass: "failed", badgeText: t("statusFailed"), btnClass: "btn", btnText: t("btnRetry"), installable: true };
  }
  if (!installedVer && taskStatus !== "installed") {
    return { badgeClass: "available", badgeText: t("statusAvailable"), btnClass: "btn", btnText: t("btnInstall"), installable: true };
  }
  const activeInstalledVer = installedVer || pkgVer;
  if (compareVersions(activeInstalledVer, pkgVer) < 0) {
    return {
      badgeClass: "upgrade",
      badgeText: t("upgradeBadge", { version: activeInstalledVer }),
      btnClass: "btn btn-upgrade",
      btnText: t("btnUpgrade", { version: pkgVer }),
      installable: true,
    };
  }
  return { badgeClass: "installed", badgeText: t("statusInstalled"), btnClass: "btn", btnText: t("statusInstalled"), installable: false };
}

// Cards are kept per package id. A status poll only touches the badge and the
// button of the cards whose state changed; the card (and its icon) is rebuilt
// only when its catalog data changes.
const cardCache = new Map();

function cardContentSignature(pkg) {
  return JSON.stringify([pkg.id || pkg.ID, pkg.name, pkg.description, pkg.publisher, pkg.version, pkg.installed_version, pkg.category, !!pkg.has_icon]);
}

function applyCardState(entry, state) {
  const { badge, btn, pkgId } = entry;
  badge.className = `badge ${state.badgeClass}`;
  badge.textContent = state.badgeText;
  btn.className = state.btnClass;
  btn.textContent = state.btnText;
  btn.disabled = !state.installable;
  btn.onclick = state.installable ? () => installPackage(pkgId, btn) : null;
  entry.stateSignature = JSON.stringify(state);
}

function buildCard(pkg) {
  const pkgId = pkg.id || pkg.ID;
  const pkgVer = pkg.version || "1.0";
  const installedVer = pkg.installed_version || "";
  const state = packageViewState(pkg);

  const card = document.createElement("div");
  card.className = "card";

  // Catalog fields come from the console: escape them before they reach innerHTML.
  let metaText = pkg.publisher ? `${escapeHtml(pkg.publisher)} • ` : "";
  metaText += `v${escapeHtml(pkgVer)}`;
  if (installedVer) {
    metaText += ` ${escapeHtml(t("installedMeta", { version: installedVer }))}`;
  }

  card.innerHTML = `
    <div class="card-header">
      <div class="card-icon">${renderIcon(pkg)}</div>
      <div class="card-title">
        <h3>${escapeHtml(pkg.name)}</h3>
        <div class="meta">${metaText}</div>
      </div>
    </div>
    <div class="card-desc">${pkg.description ? escapeHtml(pkg.description) : t("noDescription")}</div>
    <div class="card-footer">
      <span class="badge ${state.badgeClass}">${escapeHtml(state.badgeText)}</span>
      <button class="${state.btnClass}"${state.installable ? "" : " disabled"}>${escapeHtml(state.btnText)}</button>
    </div>
  `;

  const entry = {
    pkgId,
    card,
    contentSignature: cardContentSignature(pkg),
    badge: card.querySelector(".badge"),
    btn: card.querySelector("button"),
  };
  applyCardState(entry, state);
  return entry;
}

function cardFor(pkg) {
  const pkgId = pkg.id || pkg.ID;
  let entry = cardCache.get(pkgId);
  if (!entry || entry.contentSignature !== cardContentSignature(pkg)) {
    entry = buildCard(pkg);
    cardCache.set(pkgId, entry);
    return entry;
  }
  const state = packageViewState(pkg);
  if (entry.stateSignature !== JSON.stringify(state)) {
    applyCardState(entry, state);
  }
  return entry;
}

function renderPackages() {
  const grid = document.getElementById("packageGrid");
  if (!grid) return;

  const filtered = packages.filter(pkg => {
    const matchesCategory = selectedCategory === "all" || pkg.category === selectedCategory;
    const query = searchQuery.toLowerCase();
    const matchesSearch = !query ||
      (pkg.name && pkg.name.toLowerCase().includes(query)) ||
      (pkg.description && pkg.description.toLowerCase().includes(query)) ||
      (pkg.publisher && pkg.publisher.toLowerCase().includes(query));
    return matchesCategory && matchesSearch;
  });

  // Forget cards of packages that left the catalog.
  const catalogIds = new Set(packages.map(pkg => pkg.id || pkg.ID));
  Array.from(cardCache.keys()).forEach(id => {
    if (!catalogIds.has(id)) cardCache.delete(id);
  });

  if (filtered.length === 0) {
    grid.innerHTML = `<div class="empty-state">${t("emptyCatalog")}</div>`;
    return;
  }

  const entries = filtered.map(cardFor);
  const current = Array.from(grid.children || []);
  const unchanged = current.length === entries.length && entries.every((entry, i) => current[i] === entry.card);
  if (!unchanged) {
    grid.innerHTML = "";
    entries.forEach(entry => grid.appendChild(entry.card));
  }

  hydrateIcons(grid);
}

// 1-click install with debouncing
async function installPackage(packageId, btnElement) {
  if (pendingInstalls.has(packageId)) {
    return;
  }

  pendingInstalls.set(packageId, Date.now());
  if (btnElement) {
    btnElement.disabled = true;
    btnElement.textContent = t("sending");
  }

  try {
    const res = await fetch("/api/install", {
      method: "POST",
      headers: authHeaders({ "Content-Type": "application/json" }),
      body: JSON.stringify({ package_id: packageId })
    });
    const data = await res.json();
    if (data.success) {
      showToast(t("installStarted"));
      statuses[packageId] = "queued";
      renderPackages();
      fetchStatuses();
    } else {
      pendingInstalls.delete(packageId);
      showToast(data.error || t("installFailed"), true);
      renderPackages();
    }
  } catch (err) {
    pendingInstalls.delete(packageId);
    showToast(t("connectionError"), true);
    renderPackages();
  }
}

document.addEventListener("DOMContentLoaded", () => {
  applyLocales();

  const searchInput = document.getElementById("searchInput");
  const categorySelect = document.getElementById("categorySelect");

  if (searchInput) {
    searchInput.addEventListener("input", e => {
      searchQuery = e.target.value;
      renderPackages();
    });
  }

  if (categorySelect) {
    categorySelect.addEventListener("change", e => {
      selectedCategory = e.target.value;
      renderPackages();
    });
  }

  fetchCatalog();
  fetchStatuses();

  // Poll statuses every 3 seconds
  setInterval(fetchStatuses, 3000);
});
