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

function loadPortal(statusResponse) {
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
  const fetch = async (url) => {
    fetchCalls.push(url);
    if (url === "/api/status") {
      return { json: async () => statusResponse };
    }
    if (url === "/api/catalog") {
      return {
        json: async () => ({
          success: true,
          catalog: {
            packages: [{ id: "pkg-legacy", name: "Legacy App", version: "1.0" }],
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

  return { context, grid, fetchCalls };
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
