import {
  MAX_TEXT,
  PROTOCOL_BRIDGE,
  PROTOCOL_OPENAI,
  anyCheck,
  apiKeyOf,
  billableText,
  blockMessage,
  decide,
  excerptOf,
  extractText,
  fitText,
  readPolicy,
} from "./lib/screen.js";
import {
  buildBridgeRequest,
  buildOpenAIRequest,
  buildRequest,
  errorDetail,
  readBridgeJudgment,
  readJudgment,
  readOpenAIJudgment,
} from "./lib/codec.js";

const skipped = {};

export async function onRequest(ctx, req) {
  const policy = readPolicy(ctx && ctx.config);
  if (!anyCheck(policy)) {
    return;
  }
  try {
    const outcome = await judge(req, ctx, policy);
    apply(ctx, policy, outcome);
  } catch (err) {
    if (err && err.name === "PluginRequestReject") {
      throw err;
    }
    apply(ctx, policy, {
      action: policy.failClosed ? "block" : "pass",
      reason: "exception",
      probability: null,
      scores: [],
      text: "",
      failure: true,
    });
  }
}

async function judge(req, ctx, policy) {
  const raw = extractText(req, policy.maxTurns).trim();
  // Only the marker generated for dropped history is excluded from the length gate.
  // A request whose retained messages carry no text must not be billed, but Jev still
  // receives the marker so it knows earlier messages were left out.
  if (billableText(raw).length < policy.minChars) {
    return pass();
  }
  if (!policy.endpointValid) {
    return unavailable(policy, policy.endpointReason || "invalid_endpoint");
  }
  // A chat endpoint has no default model, and sending the System One name would only
  // produce a 404 that reads like a network failure.
  if (!policy.modelValid) {
    return unavailable(policy, "model_required");
  }
  // The bridge answers one question per category and refuses more than 20. Failing here
  // keeps a 21st category from turning every request into an opaque 400.
  if (policy.bridgeOverflow) {
    return unavailable(policy, "too_many_categories");
  }
  const key = apiKeyOf(ctx && ctx.config);
  if (key === "") {
    return unavailable(policy, "missing_api_key");
  }
  const text = fitText(raw, MAX_TEXT);
  let response;
  try {
    response = await ctx.fetch(policy.endpoint, {
      method: "POST",
      headers: {
        Authorization: "Bearer " + key,
        "Content-Type": "application/json",
      },
      body: JSON.stringify(requestBody(policy, text)),
    });
  } catch (err) {
    return unavailable(policy, "fetch_failed");
  }
  const status = response && typeof response.status === "number" ? response.status : 0;
  if (status < 200 || status >= 300) {
    // A rejected request is almost always a configuration problem (wrong endpoint,
    // model, or a field the server refuses). Keeping the body is what makes that
    // diagnosable from the block log instead of guessing. It is redacted against the
    // configured key and the usual authorization shapes first.
    return unavailable(policy, "http_" + status, errorDetail(response && response.body, key));
  }
  let payload;
  try {
    payload = JSON.parse(response.body);
  } catch (err) {
    return unavailable(policy, "bad_json");
  }
  const judgment = readJudgmentOf(payload, policy);
  if (!judgment.ok) {
    return unavailable(policy, judgment.error);
  }
  const decision = decide(judgment.scores, policy);
  return {
    action: decision.action,
    reason: decision.reason,
    probability: decision.probability,
    scores: decision.scores,
    text: text,
    failure: false,
  };
}

// Both backends share the fetch, status, JSON, decision and logging path. Only the
// wire shape of the request and the shape of the scores differ.
function requestBody(policy, text) {
  if (policy.protocol === PROTOCOL_OPENAI) {
    return buildOpenAIRequest(policy.model, text, policy);
  }
  if (policy.protocol === PROTOCOL_BRIDGE) {
    return buildBridgeRequest(policy.model, text, policy);
  }
  return buildRequest(policy.model, text, policy);
}

function readJudgmentOf(payload, policy) {
  if (policy.protocol === PROTOCOL_OPENAI) {
    return readOpenAIJudgment(payload, policy);
  }
  if (policy.protocol === PROTOCOL_BRIDGE) {
    return readBridgeJudgment(payload, policy);
  }
  return readJudgment(payload, policy);
}

function apply(ctx, policy, outcome) {
  if (outcome.action === "pass" && outcome.failure) {
    warnOnce(ctx, outcome.reason, outcome.detail);
    return;
  }
  if (outcome.action !== "block") {
    return;
  }
  remember(ctx, policy, outcome);
  ctx.log.info("request blocked", fields(outcome));
  ctx.reject(403, blockMessage(outcome.failure ? "unavailable" : outcome.reason));
}

function remember(ctx, policy, outcome) {
  try {
    const seq = nextSeq(ctx);
    ctx.kv.set(recordKey(seq), JSON.stringify(record(ctx, policy, outcome, seq)));
    trim(ctx, policy.keep);
  } catch (err) {
    ctx.log.warn("decision was not stored", { reason: outcome.reason });
  }
}

function record(ctx, policy, outcome, seq) {
  const meta = ctx && ctx.request ? ctx.request : {};
  const body = {
    seq: seq,
    at: new Date().toISOString(),
    reason: outcome.reason || "",
    probability: outcome.probability,
    scores: outcome.scores || [],
    model: typeof meta.model === "string" ? meta.model : "",
    requestType: typeof meta.requestType === "string" ? meta.requestType : "",
    apiFormat: typeof meta.apiFormat === "string" ? meta.apiFormat : "",
    projectId: typeof meta.projectId === "number" ? meta.projectId : null,
  };
  const excerpt = excerptOf(outcome.text, policy.storeExcerpt);
  if (excerpt !== "") {
    body.excerpt = excerpt;
  }
  // The upstream error is stored regardless of storeExcerpt: it is the operator's own
  // endpoint talking, not the caller's content, and without it a failed check is opaque.
  if (typeof outcome.detail === "string" && outcome.detail !== "") {
    body.detail = outcome.detail;
  }
  return body;
}

function nextSeq(ctx) {
  const raw = ctx.kv.get("seq");
  const current = raw == null || raw === "" ? 0 : Number(raw);
  const seq = isFinite(current) && current >= 0 ? Math.floor(current) + 1 : 1;
  ctx.kv.set("seq", String(seq));
  return seq;
}

function trim(ctx, keep) {
  const page = ctx.kv.list({ prefix: "d.", first: 100 });
  const entries = page && page.entries ? page.entries : [];
  let extra = entries.length - keep;
  if (extra > 6) {
    extra = 6;
  }
  for (let i = 0; i < extra; i++) {
    if (entries[i] && entries[i].key) {
      ctx.kv.delete(entries[i].key);
    }
  }
}

function recordKey(seq) {
  const digits = String(seq);
  const width = 10;
  let body = digits;
  if (digits.length < width) {
    body = "0000000000".slice(0, width - digits.length) + digits;
  }
  return "d." + body;
}

function warnOnce(ctx, reason, detail) {
  if (skipped[reason]) {
    return;
  }
  skipped[reason] = true;
  const fields = { reason: reason };
  if (typeof detail === "string" && detail !== "") {
    fields.detail = detail;
  }
  ctx.log.warn("safety check skipped", fields);
}

function fields(outcome) {
  const fields = {
    reason: outcome.reason || "",
    probability: outcome.probability,
  };
  if (typeof outcome.detail === "string" && outcome.detail !== "") {
    fields.detail = outcome.detail;
  }
  // Operator-facing only. The 403 body stays generic on purpose: the caller may be an
  // end user and the fix ("switch the backend") is none of their business.
  const hint = HINTS[outcome.reason];
  if (hint) {
    fields.hint = hint;
  }
  return fields;
}

const HINTS = {
  protocol_mismatch: "endpoint is a chat completions URL but the backend is systemone; switch the backend or the endpoint",
  endpoint_required: "chat completions and the bridge need an explicit https endpoint",
  model_required: "chat completions and the bridge need the model name used by that service",
  too_many_categories: "the bridge answers at most 20 questions; trim the categories",
};

function pass() {
  return { action: "pass", reason: "", probability: null, scores: [], text: "", failure: false };
}

function unavailable(policy, reason, detail) {
  const outcome = {
    action: policy.failClosed ? "block" : "pass",
    reason: reason,
    probability: null,
    scores: [],
    text: "",
    failure: true,
  };
  if (typeof detail === "string" && detail !== "") {
    outcome.detail = detail;
  }
  return outcome;
}
