"use strict";

// Regression tests for the Self-Service Portal status polling.
// Run from the repository root with: node --test cmd/tray/app_status.test.js

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const assetsDir = path.join(__dirname, "assets");

function makeElement(tagName) {
  return {
    tagName,
    className: "",
    textContent: "",
    value: "",
    title: "",
    placeholder: "",
    disabled: false,
    children: [],
    _innerHTML: "",
    style: {},
    classList: { add() {}, remove() {} },
    appendChild(child) {
      this.children.push(child);
    },
    addEventListener() {},
    setAttribute() {},
    getAttribute() {
      return null;
    },
    // Stable stub children so tests can observe in-place mutation of a card's
    // badge and button.
    querySelector(selector) {
      this._queried = this._queried || {};
      if (!this._queried[selector]) {
        this._queried[selector] = makeElement(selector);
      }
      return this._queried[selector];
    },
    get innerHTML() {
      return this._innerHTML;
    },
    set innerHTML(value) {
      this._innerHTML = value;
      if (value === "") {
        this.children = [];
      }
    },
  };
}

function loadPortal(statusResponse, catalogPackages) {
  const grid = makeElement("main");
  const categorySelect = makeElement("select");
  const elements = {
    packageGrid: grid,
    categorySelect,
  };

  const document = {
    querySelector() {
      return null;
    },
    getElementById(id) {
      return elements[id] || null;
    },
    createElement(tag) {
      return makeElement(tag);
    },
    addEventListener() {},
  };

  const fetchCalls = [];
  let gridWrites = 0;
  let cardsCreated = 0;
  const origCreate = document.createElement;
  document.createElement = (tag) => {
    cardsCreated++;
    return origCreate(tag);
  };
  const fetch = async (url) => {
    fetchCalls.push(url);
    if (url.startsWith("/api/icon")) {
      return { ok: true, json: async () => ({ success: true, icon_url: "data:image/png;base64,AAAA" }) };
    }
    if (url === "/api/status") {
      return { json: async () => statusResponse };
    }
    if (url === "/api/catalog") {
      return {
        json: async () => ({
          success: true,
          catalog: {
            packages: catalogPackages || [{ id: "pkg-legacy", name: "Legacy App", version: "1.0" }],
          },
        }),
      };
    }
    throw new Error(`unexpected fetch ${url}`);
  };

  const context = vm.createContext({
    document,
    fetch,
    console,
    setTimeout,
    setInterval: () => 0,
    URLSearchParams,
  });

  const load = (file) =>
    vm.runInContext(fs.readFileSync(path.join(assetsDir, file), "utf8"), context, {
      filename: file,
    });

  load("locales.js");
  load("app.js");

  return { context, grid, fetchCalls, counters: () => ({ cardsCreated }) };
}

async function assertEmptyQueueReturnsToInstall(statusResponse) {
  const { context, grid, fetchCalls } = loadPortal(statusResponse);

  vm.runInContext('statuses = { "pkg-legacy": "installed" };', context);

  await vm.runInContext("fetchStatuses()", context);

  assert.deepEqual(
    fetchCalls,
    ["/api/status", "/api/catalog"],
    "an empty queue must refresh the catalog without a page reload"
  );
  assert.equal(
    vm.runInContext("JSON.stringify(statuses)", context),
    "{}",
    "the stale installed status must be dropped"
  );

  const cards = grid.children.map((child) => child.innerHTML).join("\n");
  assert.match(cards, /Install/, "the card must offer Install again");
  assert.doesNotMatch(cards, /Up to date/, "the stale Up to date badge must be gone");
}

test("missing tasks field clears a stale installed status", async () => {
  await assertEmptyQueueReturnsToInstall({ success: true });
});

test("empty tasks array clears a stale installed status", async () => {
  await assertEmptyQueueReturnsToInstall({ success: true, tasks: [] });
});

const TWO_PACKAGES = [
  { id: "pkg-a", name: "App A", version: "1.0" },
  { id: "pkg-b", name: "App B", version: "1.0" },
];

// The portal mutates the catalog objects it is given (installed_version), so tests that
// run after those mutations take a copy of the original definition.
const PRISTINE_PACKAGES = JSON.stringify(TWO_PACKAGES);
const freshPackages = () => JSON.parse(PRISTINE_PACKAGES);

function status(id, state) {
  return { id: `task-${id}`, package_id: id, status: state };
}

test("unchanged statuses do not rebuild or touch any card", async () => {
  const { context, grid, counters } = loadPortal({ success: true, tasks: [status("pkg-a", "installing")] }, TWO_PACKAGES);
  await vm.runInContext("fetchCatalog()", context);
  await vm.runInContext("fetchStatuses()", context);

  const cardsBefore = grid.children.slice();
  const createdBefore = counters().cardsCreated;
  const badgeBefore = cardsBefore[0].querySelector(".badge").textContent;
  assert.equal(cardsBefore.length, 2);

  for (let i = 0; i < 3; i++) {
    await vm.runInContext("fetchStatuses()", context);
  }

  assert.equal(counters().cardsCreated, createdBefore, "polling must not create new card elements");
  assert.equal(grid.children.length, 2);
  grid.children.forEach((card, i) => assert.equal(card, cardsBefore[i], "card elements must be reused"));
  assert.equal(cardsBefore[0].querySelector(".badge").textContent, badgeBefore);
});

test("a status change mutates only that package's badge and button in place", async () => {
  const { context, grid, counters } = loadPortal({ success: true, tasks: [status("pkg-a", "installing")] }, TWO_PACKAGES);
  await vm.runInContext("fetchCatalog()", context);
  await vm.runInContext("fetchStatuses()", context);

  const [cardA, cardB] = grid.children.slice();
  const createdBefore = counters().cardsCreated;
  const otherBadge = cardB.querySelector(".badge").textContent;
  assert.equal(cardA.querySelector(".badge").className, "badge installing");
  assert.equal(cardA.querySelector("button").disabled, true);

  // installing -> failed: only card A changes, in place.
  vm.runInContext('applyStatusResponse({ tasks: [{ id: "task-pkg-a", package_id: "pkg-a", status: "failed" }] })', context);
  await Promise.resolve();

  assert.equal(counters().cardsCreated, createdBefore, "no card may be rebuilt for a status change");
  assert.equal(grid.children[0], cardA);
  assert.equal(grid.children[1], cardB);
  assert.equal(cardA.querySelector(".badge").className, "badge failed");
  assert.equal(cardA.querySelector("button").disabled, false);
  assert.equal(typeof cardA.querySelector("button").onclick, "function", "Retry must be clickable");
  assert.equal(cardB.querySelector(".badge").textContent, otherBadge);
});

test("each icon is fetched once per session and reused after a rebuild", async () => {
  const pkgs = [{ id: "pkg-a", name: "App A", version: "1.0", has_icon: true }];
  const { context, fetchCalls } = loadPortal({ success: true, tasks: [] }, pkgs);

  const first = await vm.runInContext('loadIcon("pkg-a")', context);
  const second = await vm.runInContext('loadIcon("pkg-a")', context);
  const parallel = await vm.runInContext('Promise.all([loadIcon("pkg-a"), loadIcon("pkg-a")])', context);

  assert.equal(first, "data:image/png;base64,AAAA");
  assert.equal(second, first);
  assert.deepEqual(Array.from(parallel), [first, first]);
  assert.equal(fetchCalls.filter((u) => u.startsWith("/api/icon")).length, 1);
});

test("install to installed refreshes the catalog once and keeps other cards", async () => {
  const { context, grid, fetchCalls, counters } = loadPortal({ success: true, tasks: [status("pkg-a", "installing")] }, TWO_PACKAGES);
  await vm.runInContext("fetchCatalog()", context);
  await vm.runInContext("fetchStatuses()", context);
  const cardB = grid.children[1];
  const callsBefore = fetchCalls.length;
  const createdBefore = counters().cardsCreated;

  await vm.runInContext('applyStatusResponse({ tasks: [{ id: "task-pkg-a", package_id: "pkg-a", status: "installed" }] })', context);

  assert.equal(
    fetchCalls.slice(callsBefore).filter((u) => u === "/api/catalog").length,
    1,
    "the edge transition refreshes the catalog exactly once"
  );
  assert.equal(grid.children[1], cardB, "the untouched package keeps its card");
  assert.equal(counters().cardsCreated - createdBefore, 1, "only the installed package's card is rebuilt");
});

test("a pending install whose task never shows up returns the card to Install", async () => {
  const { context, grid } = loadPortal({ success: true, tasks: [] }, freshPackages());
  await vm.runInContext("fetchCatalog()", context);
  const cardA = grid.children[0];

  // Just requested: the task is not listed yet, so the card keeps "Processing...".
  vm.runInContext('pendingInstalls.set("pkg-a", Date.now())', context);
  await vm.runInContext("fetchStatuses()", context);
  assert.equal(cardA.querySelector("button").disabled, true, "inside the grace period the card keeps waiting");
  assert.equal(vm.runInContext('pendingInstalls.has("pkg-a")', context), true);

  // The task vanished without "installed" or "failed": the pending flag must not stick.
  vm.runInContext('pendingInstalls.set("pkg-a", Date.now() - 60000)', context);
  await vm.runInContext("fetchStatuses()", context);
  assert.equal(vm.runInContext('pendingInstalls.has("pkg-a")', context), false);
  assert.equal(cardA.querySelector(".badge").className, "badge available");
  assert.equal(cardA.querySelector("button").disabled, false, "the action is available again");
  assert.equal(typeof cardA.querySelector("button").onclick, "function");
});

test("a pending install that is still listed keeps its card busy past the grace period", async () => {
  const { context, grid } = loadPortal({ success: true, tasks: [status("pkg-a", "installing")] }, freshPackages());
  await vm.runInContext("fetchCatalog()", context);
  vm.runInContext('pendingInstalls.set("pkg-a", Date.now() - 60000)', context);
  await vm.runInContext("fetchStatuses()", context);
  assert.equal(vm.runInContext('pendingInstalls.has("pkg-a")', context), true, "a listed task is never dropped by age");
  assert.equal(grid.children[0].querySelector("button").disabled, true);
});

test("catalog text is escaped before it reaches innerHTML", async () => {
  const hostile = [{
    id: "pkg-x",
    name: "<img src=x onerror=alert(1)>",
    publisher: "<b>Pub</b>",
    description: "<script>alert(2)</script>",
    version: "1.0<i>",
    installed_version: "0.9<u>",
  }];
  const { context, grid } = loadPortal({ success: true, tasks: [] }, hostile);
  await vm.runInContext("fetchCatalog()", context);
  const html = grid.children.map((child) => child.innerHTML).join("\n");
  assert.doesNotMatch(html, /<img|<script|<b>|<i>|<u>/, "no catalog field may inject markup");
  assert.match(html, /&lt;img src=x onerror=alert\(1\)&gt;/);
  assert.match(html, /&lt;script&gt;alert\(2\)&lt;\/script&gt;/);
  assert.match(html, /&lt;b&gt;Pub&lt;\/b&gt;/);
});
