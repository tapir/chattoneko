// REST client for the chattoneko backend + response normalizers.
// Centralizes JSON shapes so backend contract drift is a one-file fix.

import { getServerUrl, getToken } from "./server.js";

// Base URL: same-origin "/api" for the web build; the user-configured
// server on the Capacitor (mobile) build.
function base() {
  const u = getServerUrl();
  return u ? u + "/api" : "/api";
}

// fetch defaults: the JWT travels as a Bearer token on every request (web
// and native alike); nothing here uses cookies or credentials.
function baseInit(init = {}) {
  const headers = { ...(init.headers || {}) };
  const token = getToken();
  if (token) headers["Authorization"] = `Bearer ${token}`;
  const out = { ...init };
  if (Object.keys(headers).length) out.headers = headers;
  return out;
}

class ApiError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

// Set by app state; called on any 401 so the UI can drop to the login screen.
let onUnauthorized = () => {};
export function setUnauthorizedHandler(fn) {
  onUnauthorized = fn;
}

// One fetch path for every endpoint. `body` may be a plain object (sent as
// JSON) or a FormData (sent as-is, so the browser sets the multipart
// boundary); `{ text: true }` returns the raw body instead of parsing it and
// `{ blob: true }` a blob URL for a binary body.
async function request(method, path, body, { text = false, blob = false } = {}) {
  const init = { method };
  if (body instanceof FormData) {
    init.body = body;
  } else if (body !== undefined) {
    init.headers = { "Content-Type": "application/json" };
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(base() + path, baseInit(init));
  } catch {
    throw new ApiError(0, "Cannot reach server");
  }
  if (res.status === 401) onUnauthorized();
  // A binary response is audio bytes on success and a JSON error on failure,
  // so only the success path skips the text read below.
  if (blob && res.ok) return URL.createObjectURL(await res.blob());
  const raw = res.status === 204 ? "" : await res.text();
  if (!res.ok) {
    let data = null;
    try {
      data = JSON.parse(raw);
    } catch {
      /* non-JSON error body */
    }
    throw new ApiError(
      res.status,
      (data && data.error) || res.statusText || `HTTP ${res.status}`,
    );
  }
  if (text) return raw;
  if (!raw) return null;
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
}

function parseMaybeJson(v, fallback) {
  if (v == null) return fallback;
  if (typeof v === "string") {
    try {
      return JSON.parse(v);
    } catch {
      return fallback;
    }
  }
  return v;
}

// Chat: tolerate both parsed params/tools and *_json string columns.
export function normalizeChat(c) {
  if (!c) return null;
  const params = parseMaybeJson(c.params ?? c.params_json, {});
  const tools = parseMaybeJson(c.tools ?? c.tools_json, {});
  return {
    ...c,
    params,
    tools,
    title: c.title ?? "",
    model: c.model ?? "",
    pinned: !!c.pinned,
  };
}

export function normalizeMessage(m) {
  return {
    tool_calls: [],
    attachments: [],
    content: "",
    reasoning: [],
    error: "",
    tool_call_id: "",
    name: "",
    status: "complete",
    ...m,
    // Reasoning is one entry per tool-loop turn; a non-array value is wrapped
    // as the single turn it describes.
    reasoning: Array.isArray(m?.reasoning)
      ? m.reasoning
      : m?.reasoning
        ? [m.reasoning]
        : [],
  };
}

export const api = {
  meta: () => request("GET", "/meta"),
  me: () => request("GET", "/auth/me"),
  login: (username, password) =>
    request("POST", "/auth/login", { username, password }),
  config: () => request("GET", "/config"),

  // Server settings (initial setup + admin edits). GET returns the full
  // config, secrets included (api_key, MCP header values), so the settings
  // UI can display and edit them in place; PUT applies a partial patch; setupModels
  // fetches per-model metadata from the provider's /models for the given ids.
  // provider = { baseUrl, apiKey } carries unsaved form values; the server
  // falls back to the stored provider config for any field left empty.
  setup: () => request("GET", "/setup"),
  saveSetup: (patch) => request("PUT", "/setup", patch),
  setupModels: (modelIds, provider = {}) =>
    request("POST", "/setup/models", {
      model_ids: modelIds,
      base_url: provider.baseUrl ?? "",
      api_key: provider.apiKey ?? "",
    }),
  // Lists ONE MCP server's tools from the card's current (possibly unsaved)
  // values. The server dials a throwaway session — nothing is saved or
  // connected, so a brand-new server's tools can be toggled before its first
  // save.
  setupMcpTools: (server) =>
    request("POST", "/setup/mcp/tools", {
      name: server.name ?? "",
      url: server.url ?? "",
      headers: server.headers ?? {},
    }),

  listChats: async ({ limit = 30, before, beforeId } = {}) => {
    const q = new URLSearchParams({ limit: String(limit) });
    if (before != null) q.set("before", String(before));
    if (beforeId) q.set("before_id", beforeId);
    const data = await request("GET", `/chats?${q}`);
    const arr = Array.isArray(data) ? data : (data?.chats ?? []);
    return {
      chats: arr.map(normalizeChat),
      // The COMPLETE pinned list, sent with the first page only (a cursor
      // page has nothing to add to it).
      pinned: (data?.pinned ?? []).map(normalizeChat),
    };
  },
  createChat: async (model, params, tools) => {
    const body = {};
    if (model) body.model = model;
    if (params) body.params = params;
    if (tools) body.tools = tools;
    const data = await request("POST", "/chats", body);
    return normalizeChat(data?.chat ?? data);
  },
  getChat: async (id) => {
    const data = await request("GET", `/chats/${id}`);
    const chat = normalizeChat(data?.chat ?? data);
    const messages = (data?.messages ?? data?.chat?.messages ?? []).map(
      normalizeMessage,
    );
    const usage = data?.usage ?? null;
    return { chat, messages, usage, queue: data?.queue ?? [] };
  },
  // Search chats by title. Returns [] for empty query.
  searchChats: async (q) => {
    const data = await request("GET", `/chats?q=${encodeURIComponent(q)}`);
    const arr = Array.isArray(data) ? data : (data?.chats ?? []);
    return arr.map(normalizeChat);
  },
  patchChat: async (id, patch) => {
    const data = await request("PATCH", `/chats/${id}`, patch);
    return normalizeChat(data?.chat ?? data);
  },
  deleteChat: (id) => request("DELETE", `/chats/${id}`),

  sendMessage: (id, content, attachmentIds) =>
    request("POST", `/chats/${id}/messages`, {
      content,
      attachment_ids: attachmentIds,
    }),
  editMessage: (id, mid, content, attachmentIds) =>
    request("PATCH", `/chats/${id}/messages/${mid}`, {
      content,
      ...(attachmentIds ? { attachment_ids: attachmentIds } : {}),
    }),
  // Queue a message behind the running reply (kind: "steer" | "follow_up").
  // 409 when nothing is generating.
  enqueue: (id, kind, content, attachmentIds) =>
    request("POST", `/chats/${id}/queue`, {
      kind,
      content,
      attachment_ids: attachmentIds,
    }),
  dequeue: (id, qid) => request("DELETE", `/chats/${id}/queue/${qid}`),
  regenerate: (id) => request("POST", `/chats/${id}/regenerate`),
  stopGeneration: (id) => request("DELETE", `/chats/${id}/generation`),

  uploadAttachments: async (id, files) => {
    const fd = new FormData();
    for (const f of files) fd.append("files", f, f.name);
    const data = await request("POST", `/chats/${id}/attachments`, fd);
    return Array.isArray(data) ? data : (data?.attachments ?? []);
  },
  // <img>/<a> targets can't carry the Authorization header; GET requests
  // accept the token as ?token= instead.
  attachmentUrl: (id) => {
    const url = `${base()}/attachments/${id}`;
    const token = getToken();
    return token ? `${url}?token=${encodeURIComponent(token)}` : url;
  },
  // Plain-text body of a text attachment (the viewer overlay). The server
  // serves text attachments as text/plain regardless of their detected mime,
  // so the body is always safe to render as inert text.
  attachmentText: (id) =>
    request("GET", `/attachments/${id}`, undefined, { text: true }),

  // Read one message aloud: POST /api/speech synthesizes it and streams the
  // mp3 back without storing it, so the answer is a blob URL for an <audio>
  // element (the caller revokes it once played).
  speech: (messageId) =>
    request("POST", "/speech", { message_id: messageId }, { blob: true }),

  // Probe a candidate server URL (native setup flow): GET /api/meta without
  // any auth. 5s timeout — the browser default on unreachable hosts can wait
  // ~30s+. Throws ApiError(0) when unreachable.
  probeServer: async (url) => {
    let res;
    try {
      res = await fetch(`${url}/api/meta`, { signal: AbortSignal.timeout(5000) });
    } catch {
      throw new ApiError(0, "Cannot reach server");
    }
    if (!res.ok) throw new ApiError(res.status, res.statusText || `HTTP ${res.status}`);
    return res.json();
  },

};
