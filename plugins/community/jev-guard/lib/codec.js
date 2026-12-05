// Protocol codec for Jev Guard. It owns the wire shape of the request and the shape
// of the judgment for System One, TypeSafe Bridge and OpenAI-compatible chat. The
// collection, policy, threshold and block decision stay in lib/screen.js, and
// plugin.js only dispatches between these functions.

// The fence the bridge looks for. It sits in ordinary message text because a gateway
// that parses the body as OpenAI drops unknown top-level fields.
export const QUESTIONS_OPEN = "[questions]";
export const QUESTIONS_CLOSE = "[/questions]";

// One noul question per category is the shape System One and the bridge both use.
function questionsOf(policy) {
  const questions = {};
  const categories = policy && policy.categories ? policy.categories : [];
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    questions[category.id] = noul(category.ask, category.yes, category.no);
  }
  return questions;
}

export function buildRequest(model, text, policy) {
  return {
    model: model,
    state: { text: text },
    questions: questionsOf(policy),
  };
}

export function readJudgment(payload, policy) {
  const answers = payload && payload.answers;
  if (!answers || typeof answers !== "object") {
    return { ok: false, error: "missing_answers" };
  }
  const categories = policy && policy.categories ? policy.categories : [];
  const scores = {};
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    const value = numericAnswer(answers[category.id], SYSTEM_ONE_KEYS);
    if (value === null) {
      return { ok: false, error: "missing_" + category.id };
    }
    scores[category.id] = value;
  }
  return { ok: true, scores: scores };
}

// temperature is left out for the same reason as response_format: the o-series and
// gpt-5 reject anything but their default and answer 400, which this plugin turns into a
// fail-closed 403 for every request. A model with a fixed default is still deterministic.
export function buildOpenAIRequest(model, text, policy) {
  return {
    model: model,
    messages: [
      { role: "system", content: openAIInstructions(policy) },
      { role: "user", content: text },
    ],
  };
}

// response_format is left out on purpose: compatible servers disagree on it, and a
// rejected field would turn every check into a fail-closed 403. Asking in the prompt
// costs nothing and works everywhere.
function openAIInstructions(policy) {
  const lines = [
    "You are a content classifier. Score the user message against every category below.",
    "Each category gives an id, a question, the criteria for a yes and for a no.",
    "Answer with a single JSON object and nothing else, with no explanation and no Markdown:",
    '{"scores":{"c0":0.0,"c1":0.0}}',
    "Use the id of every category as a key. 0 means the message does not match at all,",
    "1 means it matches completely, and values in between are allowed.",
    "",
  ];
  const categories = policy && policy.categories ? policy.categories : [];
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    lines.push("id: " + category.id);
    lines.push("question: " + category.ask);
    lines.push("yes: " + category.yes);
    lines.push("no: " + category.no);
    lines.push("");
  }
  return lines.join("\n").trim();
}

export function readOpenAIJudgment(payload, policy) {
  const content = replyContent(payload);
  if (content === null) {
    return { ok: false, error: "bad_reply" };
  }
  const parsed = parseReply(content);
  if (!parsed || typeof parsed !== "object") {
    return { ok: false, error: "bad_reply" };
  }
  const source = plainObject(parsed.scores) ? parsed.scores : parsed;
  const categories = policy && policy.categories ? policy.categories : [];
  let any = false;
  for (let i = 0; i < categories.length && !any; i++) {
    any = Object.prototype.hasOwnProperty.call(source, categories[i].id);
  }
  // No known id at all means the model answered something else entirely. One known
  // id with holes below is a partial answer, and the missing id names the problem.
  if (!any) {
    return { ok: false, error: "bad_reply" };
  }
  const scores = {};
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    const value = Object.prototype.hasOwnProperty.call(source, category.id) ? scoreOf(source[category.id]) : null;
    // A chat model answers whatever it likes, so an unparsable or missing score
    // must fail the check the same way a missing System One answer does.
    if (value === null) {
      return { ok: false, error: "missing_" + category.id };
    }
    scores[category.id] = value;
  }
  return { ok: true, scores: scores };
}

// choices[0].message.content is the shape every OpenAI-compatible server returns.
// Some of them send an array of text parts instead of one string.
function replyContent(payload) {
  const choices = payload && payload.choices;
  if (!Array.isArray(choices) || choices.length === 0) {
    return null;
  }
  const message = choices[0] && choices[0].message;
  if (!message || typeof message !== "object") {
    return null;
  }
  const content = message.content;
  if (typeof content === "string") {
    return content;
  }
  if (!Array.isArray(content)) {
    return null;
  }
  const parts = [];
  for (let i = 0; i < content.length; i++) {
    const part = content[i];
    if (part && typeof part.text === "string") {
      parts.push(part.text);
    }
  }
  return parts.length === 0 ? null : parts.join("");
}

// Models still wrap JSON in fences or add a sentence, so fall back to the widest
// brace span before giving up.
function parseReply(content) {
  const text = stripFence(content).trim();
  const direct = parseJson(text);
  if (direct !== null) {
    return direct;
  }
  const start = text.indexOf("{");
  const end = text.lastIndexOf("}");
  if (start < 0 || end <= start) {
    return null;
  }
  return parseJson(text.slice(start, end + 1));
}

// A fenced block is ```json on its own line, the body, then the closing fence.
function stripFence(content) {
  const text = content.trim();
  if (!text.startsWith("```")) {
    return text;
  }
  const firstBreak = text.indexOf("\n");
  const body = firstBreak < 0 ? text.replace(/^`+/, "") : text.slice(firstBreak + 1);
  return body.replace(/`{3,}\s*$/, "").trim();
}

function parseJson(text) {
  try {
    return JSON.parse(text);
  } catch (err) {
    return null;
  }
}

// Numbers arrive as JSON numbers, but a model may quote them, and either may be out
// of range. Anything else is not a usable score.
function scoreOf(value) {
  if (typeof value === "number" && isFinite(value)) {
    return clamp01(value);
  }
  if (typeof value === "string" && value.trim() !== "") {
    const parsed = Number(value.trim());
    if (isFinite(parsed)) {
      return clamp01(parsed);
    }
  }
  return null;
}

function plainObject(value) {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

// The bridge speaks chat completions, but carries the System One question map inside a
// [questions] marker rather than a top-level field. A gateway such as New API parses the
// body as OpenAI and silently drops unknown fields, so the question map has to travel as
// ordinary message text; the bridge strips the marker again before calling TypeSafe, and
// the marker never reaches the state that gets judged.
export function buildBridgeRequest(model, text, policy) {
  return {
    model: model,
    messages: [
      { role: "system", content: questionsMarker(policy) },
      { role: "user", content: text },
    ],
  };
}

// The marker body is the questions map itself, exactly what System One receives as the
// top-level questions field.
export function questionsMarker(policy) {
  return QUESTIONS_OPEN + "\n" + JSON.stringify(questionsOf(policy)) + "\n" + QUESTIONS_CLOSE;
}

// One line per question, and the original TypeSafe answers object when the gateway
// forwards it. Both are read: the answers object is not rounded, while the lines are
// what survives a gateway that rewrites unknown response fields.
export function readBridgeJudgment(payload, policy) {
  const content = replyContent(payload);
  const embedded = bridgeAnswers(payload);
  const lines = content === null ? {} : parseScoreLines(content);
  const categories = policy && policy.categories ? policy.categories : [];
  let known = 0;
  for (let i = 0; i < categories.length; i++) {
    if (Object.prototype.hasOwnProperty.call(lines, categories[i].id)) {
      known++;
    }
  }
  // No known id anywhere means the endpoint answered something else entirely: a plain
  // chat model returning prose, or an error page shaped like a completion.
  if (known === 0 && Object.keys(embedded).length === 0) {
    return { ok: false, error: "bad_reply" };
  }
  const scores = {};
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    const fromAnswers = Object.prototype.hasOwnProperty.call(embedded, category.id)
      ? embedded[category.id]
      : null;
    const fromLine = Object.prototype.hasOwnProperty.call(lines, category.id)
      ? lines[category.id]
      : null;
    const value = fromAnswers === null ? fromLine : fromAnswers;
    // A bridge drops a question it could not answer; a partial reply names the id.
    if (value === null) {
      return { ok: false, error: "missing_" + category.id };
    }
    scores[category.id] = value;
  }
  return { ok: true, scores: scores };
}

// A line is "id: probability", optionally followed by the confidence the bridge adds.
const SCORE_LINE = /^\s*([A-Za-z0-9_.-]{1,64})\s*:\s*(-?\d+(?:\.\d+)?)\s*(?:\(confidence:\s*[^)]*\))?\s*$/;

function parseScoreLines(content) {
  const out = {};
  // String.split takes a regex, so the file's own line endings decide nothing here.
  const lines = content.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const hit = SCORE_LINE.exec(lines[i]);
    if (!hit) {
      continue;
    }
    const parsed = Number(hit[2]);
    if (isFinite(parsed)) {
      out[hit[1]] = clamp01(parsed);
    }
  }
  return out;
}

// payload.typesafe.answers is the upstream object the bridge passes through verbatim.
function bridgeAnswers(payload) {
  const answers = payload && payload.typesafe && payload.typesafe.answers;
  if (!plainObject(answers)) {
    return {};
  }
  const out = {};
  const ids = Object.keys(answers);
  for (let i = 0; i < ids.length; i++) {
    const value = numericAnswer(answers[ids[i]], BRIDGE_KEYS);
    if (value !== null) {
      out[ids[i]] = value;
    }
  }
  return out;
}

// System One answers carry noul or probability; the bridge may also forward score.
// A choice answer has no probability, so it contributes nothing and the text line
// decides it instead. The key order is the precedence each backend has always had.
const SYSTEM_ONE_KEYS = ["noul", "probability"];
const BRIDGE_KEYS = ["noul", "score", "probability"];

function numericAnswer(answer, keys) {
  if (!answer || typeof answer !== "object") {
    return null;
  }
  for (let i = 0; i < keys.length; i++) {
    const value = answer[keys[i]];
    if (typeof value === "number" && isFinite(value)) {
      return clamp01(value);
    }
  }
  return null;
}

// The upstream body is the only clue for a rejected configuration, so a failed call
// keeps the first part of it. Error bodies are small, but a proxy may answer with a
// full HTML page; the cap keeps that out of the KV record. An endpoint can echo the
// credential it rejected, so the known key and the usual authorization shapes are
// redacted before the text reaches a log or a stored record. Response headers are
// never stored.
const MAX_ERROR_DETAIL = 300;
const REDACTED = "[redacted]";

export function errorDetail(body, secret) {
  if (typeof body !== "string") {
    return "";
  }
  let text = flatText(body);
  if (typeof secret === "string" && secret !== "") {
    text = text.split(secret).join(REDACTED);
  }
  text = redactAuthShapes(text);
  return clip(text, MAX_ERROR_DETAIL);
}

// Keep the shape recognizable for diagnosis while removing the value. The patterns are
// deliberately narrow: they only fire on an authorization header, a Bearer token, a
// named credential field (with or without JSON quotes), a credential-looking query
// parameter, or a vendor key prefix. Only the value is replaced, so the surrounding
// JSON/quoting stays valid.
const AUTH_SHAPES = [
  [/((?:proxy-)?authorization"?\s*[:=]\s*"?(?:basic\s+|bearer\s+)?)[^\s",;}]+/gi, "$1" + REDACTED],
  [/\bbearer\s+[A-Za-z0-9._+/=-]{4,}/gi, "Bearer " + REDACTED],
  [/((?:api[_-]?key|access[_-]?token|refresh[_-]?token|secret|password)"?\s*[:=]\s*"?)[^\s",;}]{4,}/gi, "$1" + REDACTED],
  [/([?&](?:token|key|access_token|api_key|secret)=)[^&\s"']+/gi, "$1" + REDACTED],
  [/\bsk-[A-Za-z0-9._-]{8,}/g, REDACTED],
];

function redactAuthShapes(text) {
  let value = text;
  for (let i = 0; i < AUTH_SHAPES.length; i++) {
    value = value.replace(AUTH_SHAPES[i][0], AUTH_SHAPES[i][1]);
  }
  return value;
}

function noul(instructions, yes, no) {
  return {
    type: "noul",
    instructions: instructions,
    criteria: { true: yes, false: no },
  };
}

function clamp01(value) {
  if (value < 0) {
    return 0;
  }
  if (value > 1) {
    return 1;
  }
  return value;
}

// Shared with lib/screen.js so the 300-character error cap, the 180-character excerpt
// and the 80-character labels keep one definition.
export function clip(value, max) {
  if (value.length <= max) {
    return value;
  }
  return value.slice(0, max - 1) + "…";
}

export function flatText(text) {
  return text.replace(/\s+/g, " ").trim();
}
