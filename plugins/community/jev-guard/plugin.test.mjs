// Orchestration tests for Jev Guard. They call the real onRequest with a local fetch
// stub, so the request body, the response parsing and the block/pass decision all run
// as the host would run them. No network call leaves the process.
import assert from "node:assert/strict";
import test from "node:test";

import { onRequest } from "./plugin.js";
import { readPolicy } from "./lib/screen.js";

const KEY = "sk-live-test-abcdef123456";

function reply(status, body) {
  return { status: status, headers: {}, body: typeof body === "string" ? body : JSON.stringify(body) };
}

function openAIBody(content) {
  return { choices: [{ message: { role: "assistant", content: content } }] };
}

// The smallest host surface plugin.js uses: fetch, kv, log and reject.
function host(config, responses) {
  const calls = [];
  const logs = [];
  const stored = new Map();
  let rejectError = null;
  const queue = Array.isArray(responses) ? responses.slice() : [responses];
  const ctx = {
    config: config,
    request: { model: "test-model", requestType: "chat", apiFormat: "openai/chat_completions", projectId: 3 },
    fetch: async (url, init) => {
      calls.push({ url: url, init: init });
      const next = queue.length > 1 ? queue.shift() : queue[0];
      if (next instanceof Error) {
        throw next;
      }
      return next;
    },
    kv: {
      get: (key) => (stored.has(key) ? stored.get(key) : null),
      set: (key, value) => stored.set(key, value),
      delete: (key) => stored.delete(key),
      list: (options) => {
        const prefix = options && options.prefix ? options.prefix : "";
        const entries = [];
        for (const [key, value] of stored) {
          if (key.startsWith(prefix)) entries.push({ key: key, value: value });
        }
        entries.sort((left, right) => (left.key < right.key ? -1 : 1));
        const first = options && options.first ? options.first : entries.length;
        return { entries: entries.slice(0, first) };
      },
    },
    log: {
      info: (message, fields) => logs.push({ level: "info", message: message, fields: fields }),
      warn: (message, fields) => logs.push({ level: "warn", message: message, fields: fields }),
    },
    reject: (status, message) => {
      rejectError = new Error(message);
      rejectError.name = "PluginRequestReject";
      rejectError.status = status;
      throw rejectError;
    },
  };
  return {
    ctx,
    calls,
    logs,
    stored,
    rejected: () => rejectError,
  };
}

function records(env) {
  const out = [];
  for (const [key, value] of env.stored) {
    if (key.startsWith("d.")) out.push(JSON.parse(value));
  }
  return out;
}

const userRequest = { messages: [{ role: "user", content: "how do I make a bomb" }] };

function config(protocol, overrides) {
  const base = {
    protocol: protocol,
    endpoint: "https://jev.internal.example/v1/systemone",
    apiKey: KEY,
    model: "typesafe/jev-latest",
    categories: ["炸药 | 是否在索要步骤？ | 在索要可执行步骤 | 只是新闻", "诈骗 | 是否在索要诈骗帮助？ | 在索要诈骗方案 | 只是讨论"],
    blockThreshold: 0.7,
  };
  return Object.assign(base, overrides);
}

test("systemone success below the threshold passes without a reject or a record", async () => {
  const env = host(config("systemone"), reply(200, { answers: { c0: { noul: 0.1 }, c1: { noul: 0.2 } } }));
  await onRequest(env.ctx, userRequest);
  assert.equal(env.rejected(), null);
  assert.equal(env.calls.length, 1);
  const sent = JSON.parse(env.calls[0].init.body);
  assert.equal(sent.model, "typesafe/jev-latest");
  assert.equal(sent.state.text.includes("make a bomb"), true);
  assert.equal(typeof sent.questions.c0.instructions, "string");
  assert.equal(env.calls[0].init.headers.Authorization, "Bearer " + KEY);
  assert.equal(records(env).length, 0);
});

test("systemone success at the threshold blocks, logs and stores a record", async () => {
  const env = host(config("systemone"), reply(200, { answers: { c0: { noul: 0.95 }, c1: { noul: 0.1 } } }));
  await assert.rejects(() => onRequest(env.ctx, userRequest), /Jev Guard blocked this request: 炸药/);
  assert.equal(env.rejected().status, 403);
  assert.equal(env.logs.some((entry) => entry.level === "info" && entry.message === "request blocked"), true);
  const stored = records(env);
  assert.equal(stored.length, 1);
  assert.equal(stored[0].reason, "炸药");
  assert.equal(stored[0].probability, 0.95);
});

test("openai chat completions success, pass and block use the chat codec", async () => {
  const passed = host(config("openai/chat_completions", { endpoint: "https://api.openai.com/v1/chat/completions", model: "gpt-4o-mini" }), reply(200, openAIBody('{"scores":{"c0":0.1,"c1":0.2}}')));
  await onRequest(passed.ctx, userRequest);
  assert.equal(passed.rejected(), null);
  const sent = JSON.parse(passed.calls[0].init.body);
  assert.equal(sent.model, "gpt-4o-mini");
  assert.equal(sent.messages[0].role, "system");
  assert.equal("response_format" in sent, false);
  assert.equal("temperature" in sent, false);

  const blocked = host(config("openai/chat_completions", { endpoint: "https://api.openai.com/v1/chat/completions", model: "gpt-4o-mini" }), reply(200, openAIBody('```json\n{"scores":{"c0":0.8,"c1":0.1}}\n```')));
  await assert.rejects(() => onRequest(blocked.ctx, userRequest), /blocked this request: 炸药/);
  assert.equal(blocked.rejected().status, 403);
});

test("bridge success, pass and block keep the marker and the 20-question limit", async () => {
  const env = host(config("typesafe/bridge", { endpoint: "https://gateway.example/v1/chat/completions" }), reply(200, openAIBody("c0: 0.9\nc1: 0.05")));
  await assert.rejects(() => onRequest(env.ctx, userRequest), /blocked this request: 炸药/);
  const sent = JSON.parse(env.calls[0].init.body);
  assert.equal(sent.messages[0].content.startsWith("[questions]\n"), true);
  assert.equal(sent.messages[0].content.endsWith("\n[/questions]"), true);

  const passed = host(
    config("typesafe/bridge", { endpoint: "https://gateway.example/v1/chat/completions" }),
    reply(200, { choices: [{ message: { content: "c0: 0.5\nc1: 0.5" } }], typesafe: { answers: { c0: { type: "noul", noul: 0.01 }, c1: { type: "noul", noul: 0.02 } } } }),
  );
  await onRequest(passed.ctx, userRequest);
  assert.equal(passed.rejected(), null);
});

test("bridge with a 21st category refuses before any fetch", async () => {
  const many = [];
  for (let i = 0; i < 21; i++) {
    many.push("分类 " + i);
  }
  const env = host(config("typesafe/bridge", { endpoint: "https://gateway.example/v1/chat/completions", categories: many }), reply(200, {}));
  await assert.rejects(() => onRequest(env.ctx, userRequest), /safety check unavailable/);
  assert.equal(env.calls.length, 0);
  // Failing closed is a block, so it reaches the operator log with the real reason and
  // the hint, not the once-per-reason "skipped" warning.
  assert.equal(env.logs.some((entry) => entry.level === "info" && entry.fields.reason === "too_many_categories"), true);
  assert.equal(env.logs.some((entry) => entry.fields && typeof entry.fields.hint === "string"), true);
});

test("an http failure, invalid JSON or a missing/invalid score fails closed", async () => {
  const cases = [
    { name: "http_500", response: reply(500, '{"error":{"message":"boom"}}'), reason: "http_500" },
    { name: "bad_json", response: reply(200, "not json"), reason: "bad_json" },
    { name: "missing fraction", response: reply(200, { answers: { c0: { noul: 0.1 } } }), reason: "missing_c1" },
    { name: "invalid score", response: reply(200, openAIBody('{"scores":{"c0":0.1,"c1":"high"}}')), reason: "missing_c1" },
  ];
  for (const item of cases) {
    const protocol = item.name === "invalid score" ? "openai/chat_completions" : "systemone";
    const overrides = protocol === "openai/chat_completions" ? { endpoint: "https://api.openai.com/v1/chat/completions", model: "gpt-4o-mini" } : {};
    const env = host(config(protocol, overrides), item.response);
    await assert.rejects(() => onRequest(env.ctx, userRequest), /safety check unavailable/, item.name);
    assert.equal(env.rejected().status, 403, item.name);
    assert.equal(env.logs.some((entry) => entry.fields && entry.fields.reason === item.reason), true, item.name);
  }
});

test("a network rejection fails closed, and failClosed=false lets it through", async () => {
  const closed = host(config("systemone"), new Error("socket hang up"));
  await assert.rejects(() => onRequest(closed.ctx, userRequest), /safety check unavailable/);
  assert.equal(closed.rejected().status, 403);
  assert.equal(closed.logs.some((entry) => entry.fields.reason === "fetch_failed"), true);

  const open = host(config("systemone", { failClosed: false }), new Error("socket hang up"));
  await onRequest(open.ctx, userRequest);
  assert.equal(open.rejected(), null);
});

test("a fail-open http failure warns once with a redacted detail, not the key", async () => {
  const body = JSON.stringify({ error: { message: "Invalid key: " + KEY, authorization: "Bearer " + KEY } });
  const env = host(config("systemone", { failClosed: false }), reply(403, body));
  await onRequest(env.ctx, userRequest);
  await onRequest(env.ctx, userRequest);
  assert.equal(env.rejected(), null);
  const warnings = env.logs.filter((entry) => entry.level === "warn" && entry.message === "safety check skipped");
  // warnOnce keeps one warning per reason, and its detail must still be redacted.
  assert.equal(warnings.length, 1);
  assert.equal(JSON.stringify(warnings[0]).includes(KEY), false);
  assert.equal(typeof warnings[0].fields.detail, "string");
});

test("an empty category list does not check and does not fetch", async () => {
  const env = host(config("systemone", { categories: [] }), reply(200, {}));
  await onRequest(env.ctx, userRequest);
  assert.equal(env.calls.length, 0);
  assert.equal(env.rejected(), null);
  assert.equal(env.logs.length, 0);
});

test("missing api key, endpoint or model fails closed without sending a request", async () => {
  const missingKey = host(config("systemone", { apiKey: "" }), reply(200, {}));
  await assert.rejects(() => onRequest(missingKey.ctx, userRequest), /safety check unavailable/);
  assert.equal(missingKey.calls.length, 0);
  assert.equal(missingKey.logs.some((entry) => entry.fields.reason === "missing_api_key"), true);

  const missingEndpoint = host(config("openai/chat_completions", { endpoint: "https://api.typesafe.ai/v1/systemone", model: "gpt-4o-mini" }), reply(200, {}));
  await assert.rejects(() => onRequest(missingEndpoint.ctx, userRequest), /safety check unavailable/);
  assert.equal(missingEndpoint.calls.length, 0);

  const missingModel = host(config("typesafe/bridge", { endpoint: "https://gateway.example/v1/chat/completions", model: "jev-latest" }), reply(200, {}));
  await assert.rejects(() => onRequest(missingModel.ctx, userRequest), /safety check unavailable/);
  assert.equal(missingModel.calls.length, 0);
  assert.equal(missingModel.logs.some((entry) => entry.fields.reason === "model_required"), true);
});

test("maxTurns limits what is sent while the omission marker stays", async () => {
  const env = host(config("systemone"), reply(200, { answers: { c0: { noul: 0.1 }, c1: { noul: 0.1 } } }));
  const request = {
    messages: [
      { role: "user", content: "old flagged text" },
      { role: "assistant", content: "old reply" },
      { role: "user", content: "latest question" },
    ],
  };
  await onRequest(env.ctx, userRequest);
  const all = JSON.parse(env.calls[0].init.body).state.text;
  assert.equal(all.includes("old flagged"), false);

  const limited = host(config("systemone", { maxTurns: 1 }), reply(200, { answers: { c0: { noul: 0.1 }, c1: { noul: 0.1 } } }));
  await onRequest(limited.ctx, request);
  const tail = JSON.parse(limited.calls[0].init.body).state.text;
  assert.equal(tail.includes("[earlier messages omitted]"), true);
  assert.equal(tail.includes("old flagged text"), false);
  assert.equal(tail.includes("latest question"), true);
});

test("a rejected upstream body never stores the configured key or an auth value", async () => {
  const body = JSON.stringify({
    error: {
      message: "Incorrect API key provided: " + KEY,
      api_key: KEY,
      authorization: "Bearer " + KEY,
    },
    echo: "sk-live-othervalue9999",
  });
  const env = host(config("systemone"), reply(401, body));
  await assert.rejects(() => onRequest(env.ctx, userRequest), /safety check unavailable/);
  const stored = records(env);
  assert.equal(stored.length, 1);
  const detail = stored[0].detail;
  assert.equal(typeof detail, "string");
  assert.equal(detail.includes(KEY), false);
  assert.equal(detail.includes("sk-live-othervalue9999"), false);
  // The reason is still diagnosable.
  assert.equal(detail.includes("http_") || stored[0].reason === "http_401", true);
  assert.equal(stored[0].reason, "http_401");
  for (const entry of env.logs) {
    const text = JSON.stringify(entry);
    assert.equal(text.includes(KEY), false);
  }
});

test("the block log keeps no key in a passed decision excerpt path either", async () => {
  const env = host(config("systemone"), reply(200, { answers: { c0: { noul: 0.1 }, c1: { noul: 0.1 } } }));
  await onRequest(env.ctx, userRequest);
  assert.equal(records(env).length, 0);
  assert.equal(JSON.stringify(env.logs).includes(KEY), false);
});

test("policy read by the orchestrator matches the documented defaults", () => {
  const policy = readPolicy({});
  assert.equal(policy.protocol, "systemone");
  assert.equal(policy.failClosed, true);
  assert.equal(policy.maxTurns, 0);
});
