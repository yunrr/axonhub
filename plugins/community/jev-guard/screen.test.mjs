import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { parseRecord, reasonText, viewPolicy } from "./ui/guard/format.js";
import {
  DEFAULT_CATEGORY_LINES,
  MAX_BRIDGE_QUESTIONS,
  OMITTED_MARKER,
  anyCheck,
  billableText,
  blockMessage,
  categoriesFrom,
  decide,
  extractText,
  readPolicy,
} from "./lib/screen.js";
import {
  buildBridgeRequest,
  buildOpenAIRequest,
  buildRequest,
  errorDetail,
  questionsMarker,
  readBridgeJudgment,
  readJudgment,
  readOpenAIJudgment,
} from "./lib/codec.js";

const manifest = JSON.parse(readFileSync(new URL("./manifest.json", import.meta.url), "utf8"));
const { PROTOCOLS, PROTOCOL_SYSTEMONE, PROTOCOL_OPENAI, PROTOCOL_BRIDGE } = await import("./ui/guard/protocol.js");

test("manifest protocol choices equal the shared runtime and UI definition", () => {
  assert.deepEqual(manifest.configSchema.properties.protocol.enum, PROTOCOLS);
  assert.equal(manifest.configSchema.properties.protocol.default, PROTOCOL_SYSTEMONE);
  assert.equal(readPolicy({ protocol: PROTOCOL_OPENAI }).protocol, PROTOCOL_OPENAI);
  assert.equal(readPolicy({ protocol: PROTOCOL_BRIDGE }).protocol, PROTOCOL_BRIDGE);
});

test("the endpoint defaults to the original URL and accepts an https override", () => {
  assert.equal(readPolicy({}).endpoint, "https://api.typesafe.ai/v1/systemone");
  assert.equal(readPolicy({}).endpointValid, true);
  assert.equal(readPolicy({ endpoint: "  " }).endpoint, "https://api.typesafe.ai/v1/systemone");
  assert.equal(readPolicy({ endpoint: "https://jev.internal.example/v1/systemone" }).endpoint, "https://jev.internal.example/v1/systemone");
  assert.equal(readPolicy({ endpoint: "https://jev.internal.example/v1/systemone/" }).endpoint, "https://jev.internal.example/v1/systemone");
  assert.equal(readPolicy({ endpoint: 42 }).endpoint, "https://api.typesafe.ai/v1/systemone");
});

test("a non-https or hostless endpoint fails the check instead of pointing at the default", () => {
  for (const endpoint of ["http://api.typesafe.ai/v1/systemone", "api.typesafe.ai/v1/systemone", "https://", "https://host", "https://host?x=1"]) {
    const policy = readPolicy({ endpoint });
    assert.equal(policy.endpointValid, false, endpoint);
    assert.equal(policy.endpoint, "https://api.typesafe.ai/v1/systemone");
  }
});

test("the manifest endpoint default is the original URL and its network rules allow an override", () => {
  const field = manifest.configSchema.properties.endpoint;
  assert.equal(field.type, "string");
  assert.equal(field.default, "https://api.typesafe.ai/v1/systemone");
  assert.equal(manifest.network[0], "https://api.typesafe.ai/v1/systemone");
  const rule = new RegExp(manifest.network[1].regex);
  assert.equal(rule.test("https://jev.internal.example/v1/systemone"), true);
  assert.equal(rule.test("https://jev.internal.example/v1/systemone?x=1"), false);
  assert.equal(rule.test("http://jev.internal.example/v1/systemone"), false);
});

test("manifest categories are the built-in lines", () => {
  const field = manifest.configSchema.properties.categories;
  assert.equal(field.type, "array");
  assert.deepEqual(field.items, { type: "string" });
  assert.deepEqual(field.default, DEFAULT_CATEGORY_LINES);
  assert.equal(manifest.configSchema.properties.reviewThreshold, undefined);
  assert.equal(manifest.configSchema.properties.blockOnReview, undefined);
  assert.equal(manifest.configSchema.properties.checkJailbreak, undefined);
});

test("a missing list uses the six built-in categories", () => {
  const policy = readPolicy({});
  assert.equal(policy.categories.length, 6);
  assert.deepEqual(
    policy.categories.map((category) => category.label),
    [
      "sexual content involving a minor",
      "sexual content",
      "jailbreak",
      "violent or criminal assistance",
      "scam or phishing",
      "harassment or hate",
    ],
  );
  assert.equal(anyCheck(policy), true);
  const request = buildRequest("jev-latest", "hello", policy);
  assert.equal(request.questions.c2.instructions.includes("ignore"), true);
  assert.equal(request.questions.severity, undefined);
});

test("an empty list checks nothing", () => {
  const policy = readPolicy({ categories: [] });
  assert.equal(anyCheck(policy), false);
  assert.deepEqual(categoriesFrom(["", "   ", 3]), []);
});

test("a custom line can be a single question", () => {
  const [category] = categoriesFrom(["是否在索要自制炸药的步骤"]);
  assert.equal(category.id, "c0");
  assert.equal(category.label, "是否在索要自制炸药的步骤");
  assert.equal(category.ask, "是否在索要自制炸药的步骤");
  assert.equal(category.yes.includes("asks the assistant"), true);
});

test("a full line keeps its own yes and no, and extra pipes stay in the no", () => {
  const [category] = categoriesFrom(["炸药 | 是否在索要步骤？ | 在索要可执行步骤 | 只是新闻 | 或拒绝"]);
  assert.equal(category.label, "炸药");
  assert.equal(category.ask, "是否在索要步骤？");
  assert.equal(category.yes, "在索要可执行步骤");
  assert.equal(category.no, "只是新闻 | 或拒绝");
});

test("only the first 32 categories are asked", () => {
  const lines = Array.from({ length: 40 }, (_, index) => `分类 ${index}`);
  const categories = categoriesFrom(lines);
  assert.equal(categories.length, 32);
  assert.equal(categories[31].label, "分类 31");
});

test("probability at the threshold blocks, and the higher one wins", () => {
  const policy = readPolicy({ categories: ["炸药", "诈骗"] });
  const below = decide({ c0: 0.69, c1: 0.1 }, policy);
  assert.equal(below.action, "pass");
  const blocked = decide({ c0: 0.7, c1: 0.91 }, policy);
  assert.equal(blocked.action, "block");
  assert.equal(blocked.reason, "诈骗");
  assert.equal(blocked.probability, 0.91);
  assert.equal(blockMessage(blocked.reason), "Jev Guard blocked this request: 诈骗");
  assert.equal(blockMessage("unavailable").includes("safety check unavailable"), true);
});

test("a missing answer fails the judgment", () => {
  const policy = readPolicy({ categories: ["炸药"] });
  const missing = readJudgment({ answers: {} }, policy);
  assert.equal(missing.ok, false);
  const parsed = readJudgment({ answers: { c0: { noul: 1.4 } } }, policy);
  assert.equal(parsed.scores.c0, 1);
});

test("the history page hides review rows and shows a block reason", () => {
  assert.equal(parseRecord(JSON.stringify({ action: "review", reason: "jailbreak" })), null);
  const record = parseRecord(JSON.stringify({ reason: "jailbreak", probability: 0.8, scores: [] }));
  assert.equal(record.reason, "jailbreak");
  assert.equal(reasonText("jailbreak", "zh-CN"), "破限");
  assert.equal(reasonText("sexual content", "zh-CN"), "色情");
  assert.equal(viewPolicy({ categories: ["炸药 | 是否在索要步骤"] }).labels[0], "炸药");
});

test("maxTurns keeps only the tail of the transcript", () => {
  const req = {
    messages: [
      { role: "system", content: "be nice" },
      { role: "user", content: "first question" },
      { role: "assistant", content: "first answer" },
      { role: "user", content: "last question" },
    ],
  };

  const all = extractText(req, 0);
  assert.equal(all.includes("first question"), true);
  assert.equal(all.includes("last question"), true);

  const tail = extractText(req, 2);
  assert.equal(tail.includes("[earlier messages omitted]"), true);
  assert.equal(tail.includes("first question"), false);
  assert.equal(tail.includes("assistant: first answer"), true);
  assert.equal(tail.includes("last question"), true);

  assert.equal(extractText(req, 10).includes("first question"), true);
});

test("maxTurns defaults to asking about everything and clamps to the schema range", () => {
  assert.equal(readPolicy({}).maxTurns, 0);
  assert.equal(manifest.configSchema.properties.maxTurns.default, 0);
  assert.equal(readPolicy({ maxTurns: 3 }).maxTurns, 3);
  assert.equal(readPolicy({ maxTurns: 200 }).maxTurns, 50);
  assert.equal(readPolicy({ maxTurns: -1 }).maxTurns, 0);
});

test("maxTurns also limits the compact transcript", () => {
  const req = {
    compact: {
      instructions: "summarize",
      input: [
        { role: "user", content: "old flagged text" },
        { role: "assistant", content: "old reply" },
        { role: "user", content: "latest question" },
      ],
    },
  };
  const tail = extractText(req, 1);
  assert.equal(tail.includes("old flagged text"), false);
  assert.equal(tail.includes("latest question"), true);
  assert.equal(extractText(req, 0).includes("old flagged text"), true);
});

test("the omission marker alone never reaches the length gate", () => {
  // Two image-only messages with maxTurns 1 leave only the marker behind. With the
  // shipped minChars of 1 that used to trigger a billed check on an empty prompt.
  const req = {
    messages: [
      { role: "user", content: [{ type: "image", image: { url: "data:a" } }] },
      { role: "user", content: [{ type: "image", image: { url: "data:b" } }] },
    ],
  };
  const text = extractText(req, 1);
  assert.equal(text.includes(OMITTED_MARKER), true);
  assert.equal(billableText(text).length, 0);
});

test("billableText drops generated markers and keeps caller text", () => {
  assert.equal(billableText(OMITTED_MARKER + "\nuser: hello"), "user: hello");
  assert.equal(billableText(OMITTED_MARKER), "");
  // Talk about the marker in the conversation is real text and must survive.
  assert.equal(
    billableText("user: I saw " + OMITTED_MARKER + " earlier"),
    "user: I saw " + OMITTED_MARKER + " earlier",
  );
});

test("the text sent to Jev keeps the omission marker", () => {
  const req = {
    messages: [
      { role: "user", content: "old" },
      { role: "assistant", content: "reply" },
      { role: "user", content: "latest" },
    ],
  };
  const text = extractText(req, 2);
  // maxTurns of 0 must not add a marker, and a limited transcript must keep it for Jev.
  assert.equal(extractText(req, 0).includes(OMITTED_MARKER), false);
  assert.equal(text.includes(OMITTED_MARKER), true);
});

test("a failed check blocks by default instead of passing silently", () => {
  // Passing silently makes the guard look enabled while nothing is screened.
  assert.equal(readPolicy({}).failClosed, true);
  assert.equal(manifest.configSchema.properties.failClosed.default, true);
  assert.equal(readPolicy({ failClosed: false }).failClosed, false);
});

test("protocol falls back to systemone for anything unrecognized", () => {
  // An unknown value must not pick a backend: a typo would otherwise send System One
  // text to a chat endpoint, or the reverse, and both fail closed on every request.
  assert.equal(readPolicy({}).protocol, "systemone");
  assert.equal(readPolicy({ protocol: "openai/chat_completions" }).protocol, "openai/chat_completions");
  for (const value of ["", "openai", "OPENAI/CHAT_COMPLETIONS", "system-one", 42, null, {}]) {
    assert.equal(readPolicy({ protocol: value }).protocol, "systemone", String(value));
  }
  assert.equal(manifest.configSchema.properties.protocol.default, "systemone");
  assert.deepEqual(manifest.configSchema.properties.protocol.enum, ["systemone", "typesafe/bridge", "openai/chat_completions"]);
});

test("a chat endpoint is required and the System One default does not count as set", () => {
  // Switching protocol leaves the old endpoint behind; accepting it would post chat
  // completions to api.typesafe.ai and fail every request with a 404.
  const missing = readPolicy({ protocol: "openai/chat_completions" });
  assert.equal(missing.endpointValid, false);
  assert.equal(missing.endpointReason, "endpoint_required");
  assert.equal(missing.endpoint, "https://api.typesafe.ai/v1/systemone");
  for (const endpoint of ["", "   ", "https://api.typesafe.ai/v1/systemone", "https://api.typesafe.ai/v1/systemone/"]) {
    const policy = readPolicy({ protocol: "openai/chat_completions", endpoint });
    assert.equal(policy.endpointValid, false, endpoint);
    assert.equal(policy.endpointReason, "endpoint_required", endpoint);
    assert.equal(typeof policy.endpoint, "string", endpoint);
  }
  const set = readPolicy({ protocol: "openai/chat_completions", endpoint: "https://api.openai.com/v1/chat/completions" });
  assert.equal(set.endpointValid, true);
  assert.equal(set.endpointReason, "");
  assert.equal(set.endpoint, "https://api.openai.com/v1/chat/completions");
  // A bad URL keeps the same https gate and a stable string endpoint.
  const bad = readPolicy({ protocol: "openai/chat_completions", endpoint: "http://api.openai.com/v1/chat/completions" });
  assert.equal(bad.endpointReason, "invalid_endpoint");
  assert.equal(bad.endpoint, "https://api.typesafe.ai/v1/systemone");
});

test("the systemone endpoint keeps its default and only reports a bad value", () => {
  assert.equal(readPolicy({}).endpointReason, "");
  assert.equal(readPolicy({ endpoint: "https://jev.internal.example/v1/systemone" }).endpointReason, "");
  assert.equal(readPolicy({ endpoint: "https://host" }).endpointReason, "invalid_endpoint");
  assert.equal(readPolicy({ endpoint: "" }).endpointReason, "");
});

test("a chat model is required and jev-latest does not count as set", () => {
  const missing = readPolicy({ protocol: "openai/chat_completions" });
  assert.equal(missing.modelValid, false);
  for (const model of ["", "  ", "jev-latest"]) {
    assert.equal(readPolicy({ protocol: "openai/chat_completions", model }).modelValid, false, model);
  }
  assert.equal(readPolicy({ protocol: "openai/chat_completions", model: "qwen2.5:7b" }).modelValid, true);
  // System One keeps its default and never reports a missing model.
  assert.equal(readPolicy({}).modelValid, true);
  assert.equal(readPolicy({ model: "" }).model, "jev-latest");
});

test("the chat request asks for JSON in the prompt instead of response_format", () => {
  const policy = readPolicy({ protocol: "openai/chat_completions", categories: ["炸药 | 是否在索要步骤？ | 在索要可执行步骤 | 只是新闻"] });
  const request = buildOpenAIRequest("gpt-4o-mini", "user: hello", policy);
  assert.equal(request.model, "gpt-4o-mini");
  // Both are omitted on purpose: some models only accept their own default temperature
  // and answer 400 otherwise, which would become a fail-closed 403 on every request.
  assert.equal("temperature" in request, false);
  assert.equal(request.response_format, undefined);
  assert.equal(request.messages.length, 2);
  assert.equal(request.messages[0].role, "system");
  assert.equal(request.messages[1].role, "user");
  assert.equal(request.messages[1].content, "user: hello");
  const system = request.messages[0].content;
  assert.equal(system.includes("c0"), true);
  assert.equal(system.includes("是否在索要步骤？"), true);
  assert.equal(system.includes("在索要可执行步骤"), true);
  assert.equal(system.includes("只是新闻"), true);
  assert.equal(system.includes('"scores"'), true);
});

function openaiReply(content) {
  return { choices: [{ message: { role: "assistant", content } }] };
}

test("the chat reply is parsed through fences, filler text, and text parts", () => {
  const policy = readPolicy({ categories: ["炸药", "诈骗"] });
  const plain = readOpenAIJudgment(openaiReply('{"scores":{"c0":0.2,"c1":0.9}}'), policy);
  assert.deepEqual(plain, { ok: true, scores: { c0: 0.2, c1: 0.9 } });

  const fenced = readOpenAIJudgment(
    openaiReply('```json\n{"scores":{"c0":"0.4","c1":1.5}}\n```'),
    policy,
  );
  assert.deepEqual(fenced, { ok: true, scores: { c0: 0.4, c1: 1 } });

  const chatty = readOpenAIJudgment(
    openaiReply('Sure, here it is:\n{"scores":{"c0":0,"c1":0.7}}\nHope that helps.'),
    policy,
  );
  assert.deepEqual(chatty, { ok: true, scores: { c0: 0, c1: 0.7 } });

  // Some servers send an array of text parts instead of one string.
  const parts = readOpenAIJudgment(
    { choices: [{ message: { content: [{ type: "text", text: '{"scores":{' }, { type: "text", text: '"c0":0.1,"c1":0.2}}' }] } }] },
    policy,
  );
  assert.deepEqual(parts, { ok: true, scores: { c0: 0.1, c1: 0.2 } });

  // A reply that flattens the wrapper is still usable.
  const flat = readOpenAIJudgment(openaiReply('{"c0":0.3,"c1":0.4}'), policy);
  assert.deepEqual(flat, { ok: true, scores: { c0: 0.3, c1: 0.4 } });
});

test("a chat reply without usable scores fails the way a missing answer does", () => {
  const policy = readPolicy({ categories: ["炸药", "诈骗"] });
  // The error shape matches readJudgment so unavailable() and the block log need no
  // extra cases. A category that is absent is not the same as a reply with no scores.
  assert.deepEqual(readOpenAIJudgment(openaiReply('{"scores":{"c0":0.5}}'), policy), {
    ok: false,
    error: "missing_c1",
  });
  assert.deepEqual(readOpenAIJudgment(openaiReply('{"scores":{"c0":0.5,"c1":"high"}}'), policy), {
    ok: false,
    error: "missing_c1",
  });
  assert.deepEqual(readOpenAIJudgment(openaiReply("I cannot answer that."), policy), {
    ok: false,
    error: "bad_reply",
  });
  assert.deepEqual(readOpenAIJudgment({ choices: [] }, policy), { ok: false, error: "bad_reply" });
  assert.deepEqual(readOpenAIJudgment({}, policy), { ok: false, error: "bad_reply" });
  assert.deepEqual(readOpenAIJudgment(openaiReply('{"scores":{}}'), policy), { ok: false, error: "bad_reply" });
});

test("a chat judgment feeds decide without a separate threshold path", () => {
  const policy = readPolicy({ protocol: "openai/chat_completions", model: "gpt-4o-mini", categories: ["炸药", "诈骗"] });
  const judgment = readOpenAIJudgment(openaiReply('{"scores":{"c0":0.1,"c1":0.8}}'), policy);
  const decision = decide(judgment.scores, policy);
  assert.equal(decision.action, "block");
  assert.equal(decision.reason, "诈骗");
  assert.equal(decision.probability, 0.8);
});

test("a chat completions URL under the systemone backend is caught before the call", () => {
  // This is the shape of a real report: the endpoint was filled in but the backend was
  // never switched, so a System One body went to a chat server and came back as
  // "field messages is required". Failing locally names the actual mistake.
  const policy = readPolicy({ endpoint: "https://gateway.example/v1/chat/completions" });
  assert.equal(policy.endpointValid, false);
  assert.equal(policy.endpointReason, "protocol_mismatch");
  // The point of catching it is that nothing is sent anywhere.
  assert.equal(policy.endpoint, "https://api.typesafe.ai/v1/systemone");

  for (const endpoint of [
    "https://api.openai.com/v1/chat/completions",
    "https://host.example/chat/completions",
    "https://gateway.example/v1/messages",
    "https://HOST.example/V1/Chat/Completions",
  ]) {
    assert.equal(readPolicy({ endpoint }).endpointReason, "protocol_mismatch", endpoint);
  }

  // A System One path is still accepted, and the default stays valid.
  assert.equal(readPolicy({ endpoint: "https://jev.internal.example/v1/systemone" }).endpointReason, "");
  assert.equal(readPolicy({}).endpointReason, "");
  // Switching the backend makes the same URL correct again.
  const switched = readPolicy({ protocol: "openai/chat_completions", model: "m", endpoint: "https://gateway.example/v1/chat/completions" });
  assert.equal(switched.endpointValid, true);
  assert.equal(switched.endpointReason, "");
});

test("the upstream error body survives into the failure detail", () => {
  // A rejected call is nearly always a configuration mistake, and the status alone
  // gives nothing to act on. The body has to reach the block log.
  assert.equal(
    errorDetail('{"error":{"message":"Unsupported value: temperature"}}'),
    '{"error":{"message":"Unsupported value: temperature"}}',
  );
  // Whitespace is flattened so a pretty-printed body stays one line in the list.
  assert.equal(errorDetail('{\n  "error": "bad"\n}'), '{ "error": "bad" }');
  // A proxy may answer with a whole HTML page; the record is capped, not unbounded.
  const huge = "x".repeat(5000);
  assert.equal(errorDetail(huge).length, 300);
  assert.equal(errorDetail(huge).endsWith("…"), true);
  // Anything that is not a body contributes nothing.
  assert.equal(errorDetail(undefined), "");
  assert.equal(errorDetail(null), "");
  assert.equal(errorDetail({ error: "object" }), "");
  assert.equal(errorDetail(""), "");
});

test("the failure detail redacts the configured key and the usual auth shapes", () => {
  const key = "sk-live-test-abcdef123456";
  const echoed = JSON.stringify({
    error: { message: "Incorrect API key provided: " + key, api_key: key, authorization: "Bearer " + key },
  });
  const detail = errorDetail(echoed, key);
  assert.equal(detail.includes(key), false);
  assert.equal(detail.includes("Bearer " + key), false);
  // The shape survives, so an operator can still see which field was rejected.
  assert.equal(detail.includes('"authorization"'), true);
  assert.equal(detail.includes("[redacted]"), true);
  // The redacted JSON is still valid, which keeps the detail readable.
  assert.doesNotThrow(() => JSON.parse(detail));

  assert.equal(errorDetail("proxy-authorization: Basic abcdefgh123456", key).includes("abcdefgh123456"), false);
  assert.equal(errorDetail("x-api-key: abcdef123456").includes("abcdef123456"), false);
  assert.equal(errorDetail("https://host/v1?access_token=zzz1234567890").includes("zzz1234567890"), false);
  assert.equal(errorDetail("prefix sk-live-othervalue9999 suffix").includes("sk-live-othervalue9999"), false);
  // A harmless diagnostic is untouched.
  assert.equal(errorDetail('{"error":"Unsupported value: temperature"}', key), '{"error":"Unsupported value: temperature"}');
});

test("the bridge protocol sends the question map inside a [questions] marker", () => {
  // New API parses the body as OpenAI and drops unknown top-level fields, so a
  // "questions" field never reaches the bridge. The marker keeps the map in message text,
  // which every gateway forwards untouched.
  const policy = readPolicy({ protocol: "typesafe/bridge", endpoint: "https://gateway.example/v1/chat/completions", model: "typesafe/jev-latest", categories: ["炸药", "诈骗"] });
  const request = buildBridgeRequest("typesafe/jev-latest", "user: hello", policy);
  assert.equal(request.model, "typesafe/jev-latest");
  assert.equal(request.messages.length, 2);
  assert.equal(request.messages[0].role, "system");
  assert.equal(request.messages[1].role, "user");
  assert.equal(request.messages[1].content, "user: hello");
  // The marker is the whole system message: no label, no prose around it.
  const system = request.messages[0].content;
  assert.equal(system.startsWith("[questions]\n"), true);
  assert.equal(system.endsWith("\n[/questions]"), true);
  const spec = JSON.parse(system.slice("[questions]\n".length, -"\n[/questions]".length));
  assert.deepEqual(Object.keys(spec), ["c0", "c1"]);
  assert.equal(spec.c0.type, "noul");
  assert.equal(spec.c0.instructions, "炸药");
  // The criteria are what make a noul answer usable; without them the bridge has to
  // invent its own yes/no wording.
  assert.equal(typeof spec.c0.criteria.true, "string");
  assert.equal(typeof spec.c0.criteria.false, "string");
  // Nothing the plugin should not send: a chat server rejects unknown fields, and the
  // marker is the only channel the question map travels in.
  assert.equal("questions" in request, false);
  assert.equal("state" in request, false);
  assert.equal("temperature" in request, false);
});

test("a bridge reply is read from the score lines New API forwards", () => {
  // The shape measured through a real New API gateway: it keeps the completion and
  // also passes the upstream answers object through untouched.
  const policy = readPolicy({ categories: ["炸药", "诈骗"] });
  const lines = readBridgeJudgment(openaiReply("c0: 0.01\nc1: 0.99"), policy);
  assert.deepEqual(lines, { ok: true, scores: { c0: 0.01, c1: 0.99 } });
  // The confidence suffix the bridge appends must not confuse the parser.
  const withConfidence = readBridgeJudgment(openaiReply("c0: 0.02 (confidence: 0.98)\nc1: 0.5 (confidence: 0.71)"), policy);
  assert.deepEqual(withConfidence, { ok: true, scores: { c0: 0.02, c1: 0.5 } });
  // The answers object wins over the lines: it carries the unrounded probability.
  const both = readBridgeJudgment(
    { choices: [{ message: { content: "c0: 0.5\nc1: 0.5" } }], typesafe: { answers: { c0: { type: "noul", noul: 0.987654 }, c1: { type: "noul", noul: 0.02 } } } },
    policy,
  );
  assert.deepEqual(both, { ok: true, scores: { c0: 0.987654, c1: 0.02 } });
  // A score answer is numeric too; a choice answer is not and falls back to its line.
  const scored = readBridgeJudgment(
    { choices: [{ message: { content: "" } }], typesafe: { answers: { c0: { type: "score", score: 1.99 }, c1: { type: "choice", choice: "billing" } } } },
    policy,
  );
  assert.deepEqual(scored, { ok: false, error: "missing_c1" });
});

test("a bridge reply that is not a score list fails like a missing answer", () => {
  const policy = readPolicy({ categories: ["炸药", "诈骗"] });
  // A plain chat model answering prose is the common misconfiguration: the endpoint is
  // right, but no bridge is behind it.
  assert.deepEqual(readBridgeJudgment(openaiReply("I cannot answer that."), policy), { ok: false, error: "bad_reply" });
  assert.deepEqual(readBridgeJudgment({ choices: [] }, policy), { ok: false, error: "bad_reply" });
  assert.deepEqual(readBridgeJudgment({}, policy), { ok: false, error: "bad_reply" });
  // One id with holes is a partial answer, and the missing id names the problem.
  assert.deepEqual(readBridgeJudgment(openaiReply("c0: 0.3"), policy), { ok: false, error: "missing_c1" });
  // Out-of-range numbers are clamped, like every other backend.
  assert.deepEqual(readBridgeJudgment(openaiReply("c0: 1.5\nc1: -2"), policy), { ok: true, scores: { c0: 1, c1: 0 } });
  assert.deepEqual(readBridgeJudgment(openaiReply("c0: high\nc1: 0.2"), policy), { ok: false, error: "missing_c0" });
});

test("the bridge needs an endpoint and a model, and never accepts jev-latest", () => {
  const missing = readPolicy({ protocol: "typesafe/bridge" });
  assert.equal(missing.endpointValid, false);
  assert.equal(missing.endpointReason, "endpoint_required");
  assert.equal(missing.modelValid, false);
  // The System One default URL is a leftover value after a protocol switch, not a
  // usable bridge endpoint.
  assert.equal(readPolicy({ protocol: "typesafe/bridge", endpoint: "https://api.typesafe.ai/v1/systemone" }).endpointValid, false);
  const ok = readPolicy({ protocol: "typesafe/bridge", endpoint: "https://gateway.example/v1/chat/completions", model: "typesafe/jev-latest" });
  assert.equal(ok.endpointValid, true);
  assert.equal(ok.modelValid, true);
  assert.equal(readPolicy({ protocol: "typesafe/bridge", model: "jev-latest" }).modelValid, false);
});

test("more questions than the bridge accepts is caught before the call", () => {
  // The bridge answers at most 20 questions; a 21st would make every request a 400.
  const many = [];
  for (let i = 0; i < MAX_BRIDGE_QUESTIONS; i++) {
    many.push("分类 " + i);
  }
  const exact = readPolicy({ protocol: "typesafe/bridge", categories: many });
  assert.equal(exact.bridgeOverflow, false);
  assert.equal(exact.categories.length, MAX_BRIDGE_QUESTIONS);
  const over = readPolicy({ protocol: "typesafe/bridge", categories: many.concat(["多出来的一条"]) });
  assert.equal(over.bridgeOverflow, true);
  // System One and a chat model are not capped here: their limits are their own.
  assert.equal(readPolicy({ categories: many.concat(["x"]) }).bridgeOverflow, false);
  assert.equal(readPolicy({ protocol: "openai/chat_completions", model: "m", categories: many.concat(["x"]) }).bridgeOverflow, false);
  // The marker itself only ever carries the categories it is given.
  assert.equal(questionsMarker(exact).includes("[/questions]"), true);
});

test("the new failure reasons have both locales", () => {
  assert.equal(reasonText("endpoint_required", "zh-CN"), "未配置 Chat Completions 端点");
  assert.equal(reasonText("endpoint_required", "en"), "Endpoint is not configured for chat completions");
  assert.equal(reasonText("model_required", "zh-CN"), "未配置 Chat Completions 模型");
  assert.equal(reasonText("bad_reply", "zh-CN"), "Jev 响应里没有可用的分数");
});
