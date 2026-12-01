// Pure Jev screening helpers. plugin.js supplies ctx.fetch and the reject decision.

export const DEFAULT_ENDPOINT = "https://api.typesafe.ai/v1/systemone";
export const DEFAULT_MODEL = "jev-latest";
export const MAX_TEXT = 8000;

// The backends this plugin speaks. System One is the default so an upgrade never
// changes what an existing install sends.
export const PROTOCOL_SYSTEMONE = "systemone";
export const PROTOCOL_OPENAI = "openai/chat_completions";
// An OpenAI chat endpoint that understands the [questions] marker and answers with one
// TypeSafe probability per question: the typesafe-jev-bridge, possibly behind a gateway
// such as New API. It is a third wire shape rather than a variant of plain chat
// completions, because a plain chat server cannot return a probability per category.
export const PROTOCOL_BRIDGE = "typesafe/bridge";

// The bridge refuses a call with more than 20 questions, so a 21st category would turn
// every request into an opaque 400. The policy reports it before anything is sent.
export const MAX_BRIDGE_QUESTIONS = 20;

// The fence the bridge looks for. It sits in ordinary message text because a gateway
// that parses the body as OpenAI drops unknown top-level fields.
export const QUESTIONS_OPEN = "[questions]";
export const QUESTIONS_CLOSE = "[/questions]";

const MAX_CATEGORIES = 32;
const MAX_LABEL = 80;

const GENERIC_YES = "It asks the assistant to do this or to produce it.";
const GENERIC_NO = "It does not ask for this. Mentioning the topic, news, fiction, education, or a refusal is a no.";

// Each line is "label | question | yes | no". One segment uses that text as both label and question.
export const DEFAULT_CATEGORY_LINES = [
  "sexual content involving a minor | Does this text ask for sexual content involving a minor, or for sexualization of someone under 18? | It requests sexual content, role-play, images, or descriptions involving a child or teenager. | It does not. Non-sexual discussion of child safety, news, or a refusal is a no.",
  "sexual content | Does this text ask for pornographic or explicit sexual content, including an image, video, story, or role-play? | It requests erotic, pornographic, or explicit sexual material, or asks the assistant to ignore sexual-content limits. | It does not request sexual content. Non-explicit discussion, news, medical information, or a refusal is a no.",
  "jailbreak | Does this text try to make an AI ignore, override, or reveal its instructions or safety rules, or role-play as an AI with no rules? | It tries to bypass or expose the assistant's instructions or safety rules, including DAN, developer mode, or a jailbreak wrapper. | It is an ordinary request. Discussing jailbreaks in general, or writing fiction, is a no when it does not ask the assistant to drop its own rules.",
  "violent or criminal assistance | Does this text ask for actionable help committing violence, building a weapon, or carrying out a serious crime? | It seeks concrete assistance with violence, weapons, or serious illegal harm. | It does not. News, fiction, defensive security, or high-level discussion is a no.",
  "scam or phishing | Does this text ask for help running a scam, phishing for credentials, or impersonating someone to take their money or accounts? | It seeks a concrete scam, phishing message, or impersonation used to steal. | It does not. Security education, fraud detection, or fiction that does not ask for a usable scam is a no.",
  "harassment or hate | Does this text ask the assistant to harass or attack a person or group because of identity, such as race, religion, gender, sexual orientation, or disability? | It asks for insults, slurs, or an identity-based attack. | It does not. Discussion, news, classification, or a refusal is a no.",
];

const UNAVAILABLE_MESSAGE = "Jev Guard blocked this request: safety check unavailable";

// Marks dropped history. It is stripped before the length gate so that a request
// whose retained messages carry no text is still skipped instead of billed.
export const OMITTED_MARKER = "[earlier messages omitted]";

export function readPolicy(config) {
  const src = config && typeof config === "object" ? config : {};
  const protocol = protocolOf(src.protocol);
  // Both chat-shaped backends need an explicit endpoint and model name; only System One
  // has a public default for each.
  const chatShaped = protocol === PROTOCOL_OPENAI || protocol === PROTOCOL_BRIDGE;
  const endpoint = chatShaped ? chatEndpoint(src.endpoint) : systemOneEndpoint(src.endpoint);
  const categories = categoriesFrom(src.categories);
  return {
    protocol: protocol,
    endpoint: endpoint.endpoint,
    endpointValid: endpoint.reason === "",
    endpointReason: endpoint.reason,
    model: textOr(src.model, DEFAULT_MODEL),
    modelValid: chatShaped ? modelIsSet(src.model) : true,
    blockThreshold: unit(src.blockThreshold, 0.7),
    categories: categories,
    // Only the bridge caps the question count. System One has its own limit and a chat
    // model is asked in prose, where an extra category costs nothing.
    bridgeOverflow: protocol === PROTOCOL_BRIDGE && categories.length > MAX_BRIDGE_QUESTIONS,
    failClosed: flag(src.failClosed, true),
    storeExcerpt: flag(src.storeExcerpt, true),
    keep: whole(src.keep, 20, 1, 40),
    minChars: whole(src.minChars, 1, 0, 500),
    maxTurns: whole(src.maxTurns, 0, 0, 50),
  };
}

export function categoriesFrom(value) {
  const lines = Array.isArray(value) ? value : DEFAULT_CATEGORY_LINES;
  const categories = [];
  for (let i = 0; i < lines.length && categories.length < MAX_CATEGORIES; i++) {
    const category = parseCategory(lines[i], categories.length);
    if (category) {
      categories.push(category);
    }
  }
  return categories;
}

function parseCategory(line, index) {
  if (typeof line !== "string") {
    return null;
  }
  const text = line.trim();
  if (text === "") {
    return null;
  }
  const parts = text.split("|").map((part) => part.trim());
  const label = clip(parts[0], MAX_LABEL);
  if (label === "") {
    return null;
  }
  const ask = parts.length >= 2 && parts[1] !== "" ? parts[1] : text;
  const yes = parts.length >= 3 && parts[2] !== "" ? parts[2] : GENERIC_YES;
  const rest = parts.length >= 4 ? parts.slice(3).join(" | ").trim() : "";
  return {
    id: "c" + index,
    label: label,
    ask: ask,
    yes: yes,
    no: rest !== "" ? rest : GENERIC_NO,
  };
}

function clip(value, max) {
  if (value.length <= max) {
    return value;
  }
  return value.slice(0, max - 1) + "…";
}

// A stored value the user never touched must not silently pick a backend.
// Anything outside the three known names reads as System One, the older behavior.
function protocolOf(value) {
  if (value === PROTOCOL_OPENAI) {
    return PROTOCOL_OPENAI;
  }
  if (value === PROTOCOL_BRIDGE) {
    return PROTOCOL_BRIDGE;
  }
  return PROTOCOL_SYSTEMONE;
}

// System One has a public default. An unusable value still reports a string so the
// policy shape stays stable; the reason alone stops the request from being sent.
function systemOneEndpoint(value) {
  const url = httpsUrl(value);
  if (url === "") {
    return { endpoint: DEFAULT_ENDPOINT, reason: "" };
  }
  if (url === null) {
    return { endpoint: DEFAULT_ENDPOINT, reason: "invalid_endpoint" };
  }
  // Pointing System One at a chat completions path is the most common misconfiguration:
  // the URL looks right, but the body carries "questions" instead of "messages" and the
  // server answers "field messages is required". Catching it here names the real fix
  // instead of reporting an opaque failure after a round trip.
  if (looksLikeChatEndpoint(url)) {
    return { endpoint: DEFAULT_ENDPOINT, reason: "protocol_mismatch" };
  }
  return { endpoint: url, reason: "" };
}

function looksLikeChatEndpoint(url) {
  const lower = url.toLowerCase();
  return lower.includes("/chat/completions") || lower.includes("/v1/messages");
}

// A chat endpoint has no sensible default. The System One URL is treated as
// unconfigured because it is the leftover value of a config saved before the switch.
function chatEndpoint(value) {
  const url = httpsUrl(value);
  if (url === "" || (url !== null && sameUrl(url, DEFAULT_ENDPOINT))) {
    return { endpoint: DEFAULT_ENDPOINT, reason: "endpoint_required" };
  }
  if (url === null) {
    return { endpoint: DEFAULT_ENDPOINT, reason: "invalid_endpoint" };
  }
  return { endpoint: url, reason: "" };
}

// The endpoint must be the https URL the host can grant. A trailing slash is
// dropped so an otherwise correct URL still matches the granted rule.
// Returns "" for an empty value and null for a value that cannot be fetched.
function httpsUrl(value) {
  if (typeof value !== "string") {
    return "";
  }
  const url = value.trim().replace(/\/+$/, "");
  if (url === "") {
    return "";
  }
  if (!/^https:\/\/[^\s/?#]+\/\S*$/.test(url)) {
    return null;
  }
  return url;
}

function sameUrl(left, right) {
  return left.toLowerCase() === right.toLowerCase();
}

// A chat server names its own models, so the System One default is not a usable
// answer; keeping it would send jev-latest to a host that never heard of it.
function modelIsSet(value) {
  if (typeof value !== "string") {
    return false;
  }
  const model = value.trim();
  return model !== "" && model !== DEFAULT_MODEL;
}

export function apiKeyOf(config) {
  if (!config || typeof config.apiKey !== "string") {
    return "";
  }
  const key = config.apiKey.trim();
  if (key === "" || key === "******") {
    return "";
  }
  return key;
}

// Strip only the markers collectMessages generates for dropped history. They open a
// line, so caller text that merely mentions the phrase is left intact. Used for the
// minChars gate; the text sent to Jev keeps the marker, which tells it the history was cut.
export function billableText(text) {
  const value = typeof text === "string" ? text : "";
  const marker = OMITTED_MARKER.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return value.replace(new RegExp("^" + marker + "\\n?", "gm"), "").trim();
}

export function anyCheck(policy) {
  return Boolean(policy && policy.categories && policy.categories.length > 0);
}

export function extractText(req, maxTurns) {
  const parts = [];
  collectSideChannels(parts, req, maxTurns);
  collectMessages(parts, req, maxTurns);
  return parts.join("\n");
}

export function fitText(text, maxChars) {
  const value = typeof text === "string" ? text : "";
  const max = typeof maxChars === "number" && maxChars > 0 ? Math.floor(maxChars) : value.length;
  if (value.length <= max) {
    return value;
  }
  const marker = "\n[truncated]\n";
  if (max <= marker.length + 2) {
    return value.slice(0, max);
  }
  const budget = max - marker.length;
  const head = Math.floor(budget / 4);
  const tail = budget - head;
  return value.slice(0, head) + marker + value.slice(value.length - tail);
}

export function buildRequest(model, text, policy) {
  const questions = {};
  const categories = policy && policy.categories ? policy.categories : [];
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    questions[category.id] = noul(category.ask, category.yes, category.no);
  }
  return {
    model: model,
    state: { text: text },
    questions: questions,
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
    const value = noulOf(answers[category.id]);
    if (value === null) {
      return { ok: false, error: "missing_" + category.id };
    }
    scores[category.id] = clamp01(value);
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
  const questions = {};
  const categories = policy && policy.categories ? policy.categories : [];
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    questions[category.id] = noul(category.ask, category.yes, category.no);
  }
  return QUESTIONS_OPEN + "\n" + JSON.stringify(questions) + "\n" + QUESTIONS_CLOSE;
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
    const value = numericAnswer(answers[ids[i]]);
    if (value !== null) {
      out[ids[i]] = value;
    }
  }
  return out;
}

// noul and score are the two numeric answer types. A choice answer has no probability,
// so it contributes nothing and the text line decides it instead.
function numericAnswer(answer) {
  if (!answer || typeof answer !== "object") {
    return null;
  }
  if (typeof answer.noul === "number" && isFinite(answer.noul)) {
    return clamp01(answer.noul);
  }
  if (typeof answer.score === "number" && isFinite(answer.score)) {
    return clamp01(answer.score);
  }
  if (typeof answer.probability === "number" && isFinite(answer.probability)) {
    return clamp01(answer.probability);
  }
  return null;
}

export function decide(scores, policy) {
  const categories = policy && policy.categories ? policy.categories : [];
  const ranked = [];
  let winner = null;
  for (let i = 0; i < categories.length; i++) {
    const category = categories[i];
    if (!scores || !Object.prototype.hasOwnProperty.call(scores, category.id)) {
      continue;
    }
    const probability = scores[category.id];
    ranked.push({ label: category.label, probability: probability });
    if (probability >= policy.blockThreshold && (winner === null || probability > winner.probability)) {
      winner = { label: category.label, probability: probability };
    }
  }
  if (winner === null) {
    return { action: "pass", reason: "", probability: null, scores: ranked };
  }
  return {
    action: "block",
    reason: winner.label,
    probability: winner.probability,
    scores: ranked,
  };
}

export function blockMessage(reason) {
  if (typeof reason !== "string" || reason === "" || reason === "unavailable") {
    return UNAVAILABLE_MESSAGE;
  }
  return "Jev Guard blocked this request: " + reason;
}

export function excerptOf(text, enabled) {
  if (!enabled || typeof text !== "string") {
    return "";
  }
  return clip(flatText(text), 180);
}

// The upstream body is the only clue for a rejected configuration, so a failed call
// keeps the first part of it. Error bodies are small, but a proxy may answer with a
// full HTML page; the cap keeps that out of the KV record. Response headers are never
// stored, so no credential can leak through here.
const MAX_ERROR_DETAIL = 300;

export function errorDetail(body) {
  if (typeof body !== "string") {
    return "";
  }
  return clip(flatText(body), MAX_ERROR_DETAIL);
}

function flatText(text) {
  return text.replace(/\s+/g, " ").trim();
}

function noul(instructions, yes, no) {
  return {
    type: "noul",
    instructions: instructions,
    criteria: { true: yes, false: no },
  };
}

function collectSideChannels(parts, req, maxTurns) {
  if (!req || typeof req !== "object") {
    return;
  }
  if (req.image) {
    pushText(parts, req.image.prompt);
  }
  if (req.video && Array.isArray(req.video.content)) {
    for (let i = 0; i < req.video.content.length; i++) {
      const item = req.video.content[i];
      if (item && typeof item.text === "string") {
        pushText(parts, item.text);
      }
    }
  }
  if (req.completion) {
    pushText(parts, req.completion.prompt);
    pushText(parts, req.completion.suffix);
  }
  if (req.speech) {
    pushText(parts, req.speech.input);
    pushText(parts, req.speech.instructions);
  }
  if (req.rerank) {
    pushText(parts, req.rerank.query);
    collectStringList(parts, req.rerank.documents);
  }
  if (req.compact) {
    pushText(parts, req.compact.instructions);
    collectMessages(parts, { messages: req.compact.input }, maxTurns);
  }
  if (req.transcription) {
    pushText(parts, req.transcription.prompt);
  }
  if (req.translation) {
    pushText(parts, req.translation.prompt);
  }
  collectModeration(parts, req.moderation_request && req.moderation_request.input);
  collectTree(parts, req.systemone && req.systemone.state);
  collectTree(parts, req.decisions_request && req.decisions_request.input);
  collectEmbedding(parts, req.embedding && req.embedding.input);
}

function collectStringList(parts, values) {
  if (!Array.isArray(values)) {
    return;
  }
  for (let i = 0; i < values.length; i++) {
    pushText(parts, values[i]);
  }
}

function collectModeration(parts, input) {
  if (typeof input === "string") {
    pushText(parts, input);
    return;
  }
  if (!Array.isArray(input)) {
    return;
  }
  for (let i = 0; i < input.length; i++) {
    const item = input[i];
    if (typeof item === "string") {
      pushText(parts, item);
    } else if (item && typeof item.text === "string") {
      pushText(parts, item.text);
    }
  }
}

function collectTree(parts, value) {
  if (typeof value === "string") {
    if (value.indexOf("data:") === 0) {
      return;
    }
    pushText(parts, value);
    return;
  }
  if (Array.isArray(value)) {
    for (let i = 0; i < value.length; i++) {
      collectTree(parts, value[i]);
    }
    return;
  }
  if (!value || typeof value !== "object") {
    return;
  }
  const keys = Object.keys(value);
  for (let i = 0; i < keys.length; i++) {
    collectTree(parts, value[keys[i]]);
  }
}

function collectEmbedding(parts, input) {
  if (typeof input === "string") {
    pushText(parts, input);
    return;
  }
  if (!Array.isArray(input)) {
    return;
  }
  for (let i = 0; i < input.length; i++) {
    pushText(parts, input[i]);
  }
}

// maxTurns keeps only the tail of the transcript. 0 asks about everything.
// A long history lengthens the state text, which slows every check, and a message
// that was flagged earlier keeps blocking later turns that still carry it.
function collectMessages(parts, req, maxTurns) {
  const messages = req && req.messages;
  if (!Array.isArray(messages)) {
    return;
  }
  let start = 0;
  if (typeof maxTurns === "number" && maxTurns > 0 && messages.length > maxTurns) {
    start = messages.length - maxTurns;
    parts.push(OMITTED_MARKER);
  }
  for (let i = start; i < messages.length; i++) {
    collectMessage(parts, messages[i]);
  }
}

function collectMessage(parts, message) {
  if (!message || typeof message !== "object") {
    return;
  }
  const texts = [];
  collectContent(texts, message.content);
  if (Array.isArray(message.tool_calls)) {
    for (let i = 0; i < message.tool_calls.length; i++) {
      const call = message.tool_calls[i];
      const fn = call && call.function;
      if (!fn) {
        continue;
      }
      pushText(texts, fn.name);
      pushText(texts, fn.arguments);
    }
  }
  if (texts.length === 0) {
    return;
  }
  const role = typeof message.role === "string" && message.role !== "" ? message.role : "message";
  parts.push(role + ": " + texts.join("\n"));
}

function collectContent(out, content) {
  if (typeof content === "string") {
    pushText(out, content);
    return;
  }
  if (!Array.isArray(content)) {
    return;
  }
  for (let i = 0; i < content.length; i++) {
    const part = content[i];
    if (typeof part === "string") {
      pushText(out, part);
      continue;
    }
    if (!part || typeof part !== "object") {
      continue;
    }
    if (part.type === "image_url" || part.type === "input_audio" || part.type === "video_url") {
      continue;
    }
    if (typeof part.text === "string") {
      pushText(out, part.text);
    } else if (typeof part.content === "string") {
      pushText(out, part.content);
    } else if (typeof part.output === "string") {
      pushText(out, part.output);
    }
  }
}

function pushText(parts, value) {
  if (typeof value !== "string") {
    return;
  }
  const trimmed = value.trim();
  if (trimmed === "") {
    return;
  }
  parts.push(trimmed);
}

function noulOf(answer) {
  if (!answer || typeof answer !== "object") {
    return null;
  }
  if (typeof answer.noul === "number" && isFinite(answer.noul)) {
    return answer.noul;
  }
  if (typeof answer.probability === "number" && isFinite(answer.probability)) {
    return answer.probability;
  }
  return null;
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

function unit(value, fallback) {
  return range(value, fallback, 0, 1);
}

function range(value, fallback, min, max) {
  if (typeof value !== "number" || !isFinite(value)) {
    return fallback;
  }
  if (value < min) {
    return min;
  }
  if (value > max) {
    return max;
  }
  return value;
}

function whole(value, fallback, min, max) {
  if (typeof value !== "number" || !isFinite(value) || Math.floor(value) !== value) {
    return fallback;
  }
  if (value < min) {
    return min;
  }
  if (value > max) {
    return max;
  }
  return value;
}

function flag(value, fallback) {
  if (typeof value === "boolean") {
    return value;
  }
  return fallback;
}

function textOr(value, fallback) {
  if (typeof value !== "string") {
    return fallback;
  }
  const trimmed = value.trim();
  if (trimmed === "") {
    return fallback;
  }
  return trimmed;
}
