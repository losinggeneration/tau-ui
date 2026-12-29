const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

function load() {
  const target = { addEventListener() {} };
  const context = {
    document: { ...target, body: target, querySelector: () => null, querySelectorAll: () => [] },
    location: { pathname: "/" },
    localStorage: { getItem: () => null, setItem() {} },
    sessionStorage: { getItem: () => null, setItem() {} },
  };
  runInNewContext(script, context);
  return context;
}

test("the node search matches letters in order, so rpi finds raspberry-pi", () => {
  const { nodeMatch } = load();
  assert.equal(nodeMatch("raspberry-pi - linux/arm64", "rpi"), true);
  assert.equal(nodeMatch("raspberry-pi - linux/arm64", "RPi arm"), true);
  assert.equal(nodeMatch("n64 - linux/arm64", "arm"), true);
  assert.equal(nodeMatch("n64 - linux/arm64", "amd"), false);
  assert.equal(nodeMatch("local (this machine)", ""), true);
});
