// Shared by the screening runtime and its browser page. Keep this module under
// ui/ so the token-scoped plugin resource endpoint can serve the same definition.
export const PROTOCOL_SYSTEMONE = "systemone";
export const PROTOCOL_OPENAI = "openai/chat_completions";
// The bridge understands [questions] and returns one probability per category;
// it is distinct from a plain chat server despite using a chat-shaped request.
export const PROTOCOL_BRIDGE = "typesafe/bridge";
export const PROTOCOLS = Object.freeze([PROTOCOL_SYSTEMONE, PROTOCOL_BRIDGE, PROTOCOL_OPENAI]);

// Unknown stored values retain the original System One behavior.
export function protocolOf(value) {
  if (value === PROTOCOL_OPENAI) return PROTOCOL_OPENAI;
  if (value === PROTOCOL_BRIDGE) return PROTOCOL_BRIDGE;
  return PROTOCOL_SYSTEMONE;
}
