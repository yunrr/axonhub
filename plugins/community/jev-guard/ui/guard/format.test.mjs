import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { PROTOCOLS, protocolOf } from "./protocol.js";
import { readPolicy } from "../../lib/screen.js";
import { protocolName, viewPolicy } from "./format.js";

for (const protocol of [...PROTOCOLS, "unknown", undefined, null]) {
  test(`guard protocol display matches runtime for ${protocol}`, () => {
    const config = { protocol };
    assert.equal(protocolName(config), protocolOf(protocol));
    assert.equal(protocolName(config), readPolicy(config).protocol);
    assert.equal(viewPolicy(config).protocol, readPolicy(config).protocol);
    if (protocol === "typesafe/bridge") assert.equal(viewPolicy(config).protocol, "typesafe/bridge");
  });
}

test("browser formatter's complete static module graph remains under ui resources", () => {
  const uiRoot = new URL("../", import.meta.url).href;
  const visited = new Set();
  function inspect(url) {
    assert.ok(url.href.startsWith(uiRoot), 'the plugin UI resource handler only serves ui/ assets');
    if (visited.has(url.href)) return;
    visited.add(url.href);
    const source = readFileSync(url, "utf8");
    for (const match of source.matchAll(/\b(?:import|export)\s+[^;]*?\bfrom\s+["']([^"']+)["']/g)) {
      assert.ok(match[1].startsWith("."), 'browser modules use archive-local relative imports');
      inspect(new URL(match[1], url));
    }
  }
  inspect(new URL("./format.js", import.meta.url));
  assert.ok(visited.has(new URL("./protocol.js", import.meta.url).href));
  assert.equal(visited.size, 2);
});

test("legacy missing guard configuration uses the runtime default", () => {
  assert.equal(protocolName(undefined), "systemone");
  assert.equal(viewPolicy(null).protocol, "systemone");
});
