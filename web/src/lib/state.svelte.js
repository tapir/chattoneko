// Central app state (Svelte 5 runes in .svelte.js). Owns auth, config,
// sidebar chat list, the active chat, live generation state and toasts.

import { SvelteSet } from "svelte/reactivity";
import {
  api,
  setUnauthorizedHandler,
  normalizeChat,
  normalizeMessage,
} from "./api.js";
import { AppStream } from "./stream.svelte.js";
import {
  isNative,
  getServerUrl,
  setServerUrl,
  getToken,
  setToken,
  isTokenExpired,
} from "./server.js";
import { Typewriter } from "./typewriter.js";
import { looksText } from "./text-sniff.js";
import { kindOfExt, previewsLocally } from "./media.js";
import { toast as sonnerToast } from "svelte-sonner";

const CHAT_PAGE = 30;

// Client-side staging rules mirror the server's (internal/attach +
// internal/api limits, exposed via /api/config). Media is recognized by
// EXTENSION here and converted on the server, so the bytes staged are the bytes
// uploaded and what lands in the database is the conversion — which is also why
// the stored-size cap only applies to a file that is stored verbatim. Everything
// else is judged by content in lib/text-sniff.js, so there is no text-extension
// list to keep in sync.
// These two need a fallback because staging cannot work without the
// /api/config limits; the stored-size cap does not — it falls back to 0, which
// skips the client check and leaves the server authoritative.
const FALLBACK_MAX_FILES = 8; // internal/api maxUploadFiles
const FALLBACK_MAX_RAW_UPLOAD_BYTES = 64 * 1024 * 1024; // attach.MaxRawUploadBytes

// classifyFile is one file's whole client-side verdict: a media kind by
// extension, "text" by content, "empty", or "" for anything the server refuses.
async function classifyFile(file) {
  if (file.size === 0) return "empty";
  const kind = kindOfExt(file.name);
  if (kind) return kind;
  return (await looksText(file).catch(() => false)) ? "text" : "";
}

let pendingSeq = 0;
const pendingId = () => `pending-${Date.now()}-${++pendingSeq}`;

function placeholderAssistant(chatId, messageId) {
  return {
    id: messageId,
    chat_id: chatId,
    role: "assistant",
    status: "generating",
    content: "",
    reasoning: [],
    error: "",
    tool_call_id: "",
    name: "",
    tool_calls: [],
    attachments: [],
  };
}

class AppState {
  // auth
  authChecked = $state(false);
  authEnabled = $state(false);
  authed = $state(false);
  username = $state("");
  serverDown = $state(false);
  // Native (Capacitor) build with no configured server yet: the setup
  // screen collects the server address before any API call happens.
  needsServerSetup = $state(false);
  nativeApp = $state(false);
  serverUrl = $state(""); // configured server address (native only)
  // Build version of the server binary, from /api/meta. Shown in the sidebar
  // footer on web; native shows the APK's own versionName instead.
  serverVersion = $state("");

  // Server setup status: does the provider + designated models exist yet?
  // Sourced from /api/meta `setup_complete`. null = not known yet.
  setupComplete = $state(null);
  // Settings overlay open state. When setupComplete === false the overlay is
  // forced open and cannot be dismissed (see SettingsSheet.svelte).
  settingsOpen = $state(false);

  // server config (models whitelist, tools catalog, limits)
  config = $state(null);

  // sidebar
  chats = $state([]);
  // Pinned chats: the full pinned list (the server sends it with the first
  // page). A pinned chat also stays in `chats` when it falls inside the
  // recency window — the Sidebar filters it out of Recent and shows it here.
  pinnedChats = $state([]);
  chatsHasMore = $state(false);
  chatsLoading = $state(false);

  // active chat
  activeChatId = $state(null);
  chat = $state(null);
  messages = $state([]);
  chatLoading = $state(false);
  generating = $state(false);
  // The message currently being sent, until the server has it. MessageList
  // renders it at the tail of the list (bubble + loading chipes + scramble)
  // so it shows the moment the user hits send, not after the create-chat,
  // upload and send round trips. Deliberately NOT part of `messages`: nothing
  // that reloads the list (refreshChat, the `idle` event a fresh stream
  // subscribe emits) can wipe it, and no id reconciliation is needed — the
  // real rows arrive through the normal paths and this simply goes away.
  outgoing = $state(null);
  // Messages queued behind the open chat's running reply ({id, kind, content,
  // attachments}; kind "steer" | "follow_up"). The server owns the queue: this
  // mirrors GET /chats/{id} and the queue_updated events.
  queue = $state([]);
  // Chats with an in-flight generation (drives the sidebar breathing title).
  // SvelteSet because add/delete must be reactive: a plain Set in $state is not
  // tracked. Entries for the active chat come from its per-chat SSE stream;
  // background chats (no stream attached) are driven by the global stream —
  // see handleGlobalEvent/reconcileGeneratingFlags.
  chatGeneratingIds = new SvelteSet();
  // live generation: rebuilt purely from stream events
  live = $state(null); // {messageId, display, reasoningParts[], reasoningDisplay[], doneTurns, toolCalls[], status, error}

  // draft model + reasoning effort for a not-yet-created chat
  newChatModel = $state("");
  newChatEffort = $state("");
  // True once the user explicitly picks a model for the current draft, so a
  // config reload (settings save, MCP catalog rebuild) stops following the
  // configured default and keeps their choice. Cleared when the draft becomes
  // a real chat (ensureChat), so the next new chat tracks the default again.
  // Plain field, not $state: nothing renders from it.
  newChatModelTouched = false;

  // sidebar search: query + results (empty query => show recent chats)
  searchQuery = $state("");
  searchResults = $state(null); // null = not searching; [] = searching, no results
  searchLoading = $state(false);

  // top-bar stats: per-chat token totals + context window for the active model
  chatUsage = $state(null); // {prompt_tokens, completion_tokens}
  modelInfo = $state([]); // [{model_id, context_length}] from /api/config

  // Per-chat tool toggles: sparse map of overrides on top of the configured
  // defaults (tool_defaults, else the catalog's default_enabled). Persisted
  // with the chat (chats.tools_json) and re-hydrated on open, so they survive
  // switching chats and reloads; a NEW chat starts empty (= defaults).
  chatToolOverrides = $state({}); // {toolName: bool} sparse map

  // Pending attachments, keyed by chat id ("" = not-yet-created draft chat).
  // Lives in the store (not the Composer) because ensureChat() remounts the
  // Composer on first send; a component-local list would be wiped. Entries
  // are staged client-side only (File + object-URL preview): nothing touches
  // the server until send(), so attaching never creates a chat or stores
  // orphan blobs (File instances pass through $state unwrapped — Svelte only
  // proxies plain objects/arrays).
  pendingAttachments = $state({});

  // Composer drafts, keyed the same way. They live here because a
  // component-local copy is destroyed whenever the Composer remounts — on
  // ensureChat() mid-send and on every chat switch.
  drafts = $state({});

  // non-reactive internals
  // The one SSE connection: all-chats lifecycle + titles, plus the open
  // chat's deltas (see lib/stream.svelte.js for why it is a single socket).
  stream = null;
  // Bumped on every LOCAL mutation of `messages` (send, SSE events, chat
  // open) — refreshChat discards a fetch that raced one, because applying a
  // snapshot older than the mutation would wipe the rows it pushed.
  msgsVersion = 0;
  tw = null; // content typewriter
  twr = null; // reasoning typewriter (one per turn, see reasoning_delta)
  twrTurn = -1; // which turn `twr` is animating
  liveContent = "";

  constructor() {
    setUnauthorizedHandler(() => {
      if (this.authEnabled && this.authed) {
        // The stream's URL carries the rejected token and cannot
        // re-authenticate — close it so it stops replaying/retrying forever on
        // the login screen. login() attaches a fresh one.
        this.detachStream();
        setToken(""); // the rejected token is dead — drop it
        this.authed = false;
        this.toast("error", "Session expired — please log in again");
      }
    });
  }

  // ---- boot / auth ----

  async init() {
    this.nativeApp = isNative();
    this.serverUrl = getServerUrl();
    if (this.nativeApp && !getServerUrl()) {
      this.needsServerSetup = true;
      this.authChecked = true;
      return;
    }
    try {
      const meta = await api.meta();
      this.authEnabled = !!meta?.auth_enabled;
      this.setupComplete = !!meta?.setup_complete;
      this.serverVersion = meta?.version ?? "";
      if (this.authEnabled) {
        const token = getToken();
        if (token && isTokenExpired(token)) {
          // The token is past its 90-day TTL: skip the doomed /me call and
          // drop straight to the login screen (same on web and mobile).
          setToken("");
          this.authed = false;
        } else {
          try {
            const me = await api.me();
            this.authed = true;
            this.username = me?.username ?? "";
          } catch {
            setToken("");
            this.authed = false;
          }
        }
      } else {
        this.authed = true;
      }
    } catch {
      this.serverDown = true;
    }
    this.authChecked = true;
    if (this.authed) {
      this.attachStream(this.activeChatId);
      await Promise.all([this.loadConfig(), this.loadChats()]);
    }
  }

  // Called by the login screen after a successful /api/meta probe on a
  // server without auth: persist the server URL and re-run the boot flow.
  async setServer(url) {
    setServerUrl(url);
    this.serverUrl = url;
    this.needsServerSetup = false;
    this.serverDown = false;
    this.authChecked = false;
    await this.init();
  }

  // Called by the login screen when a probed server reports auth enabled:
  // persist the confirmed address (and mark auth as on) but stay on the same
  // screen so the credential fields can appear below the locked address.
  confirmServer(url) {
    setServerUrl(url);
    this.serverUrl = url;
    this.authEnabled = true;
    this.serverDown = false;
  }

  // Re-opened from the sidebar over an existing server: show the setup
  // screen WITHOUT clearing anything; the X there calls cancelChangeServer.
  changeServer() {
    this.needsServerSetup = true;
  }

  // Dismiss a deliberate server-switch screen; nothing was cleared yet.
  cancelChangeServer() {
    this.needsServerSetup = false;
  }

  async login(username, password) {
    // One path for web and native: the server verifies the credentials
    // against the env-var-configured username/password (CHATTO_USERNAME /
    // CHATTO_PASSWORD) and returns a signed JWT (90-day TTL), stored and
    // sent as a Bearer token everywhere.
    const res = await api.login(username, password); // throws on failure
    setToken(res?.token ?? "");
    this.authed = true;
    this.needsServerSetup = false; // mobile: leave the setup screen behind
    this.username = username;
    this.attachStream(this.activeChatId);
    await Promise.all([this.loadConfig(), this.loadChats()]);
  }

  async logout() {
    // JWTs are stateless: there is nothing to invalidate server-side —
    // discarding the token IS the logout (same on web and native).
    this.detachStream();
    setToken("");
    // Native has no same-origin server to fall back to, so logging out also
    // forgets the address: the reload lands on "Connect to a サーバー" instead
    // of the login screen of a server the user just left.
    if (this.nativeApp) setServerUrl("");
    location.reload();
  }

  async loadConfig() {
    try {
      this.config = await api.config();
      // Follow the configured default unless the user explicitly picked a
      // model for this draft — so changing "Default chat model" in Settings
      // shows on the new-chat page live, without a reload.
      if (!this.newChatModelTouched)
        this.newChatModel = this.config?.models?.default_chat_model ?? "";
      // model_info: per whitelisted model — context_length (top-bar context %),
      // input_modality, reasoning_efforts
      this.modelInfo = Array.isArray(this.config?.model_info)
        ? this.config.model_info
        : [];
    } catch (e) {
      this.toast("error", `Failed to load config: ${e.message}`);
    }
  }

  // After the setup/config overlay saves: refresh the setup-complete flag
  // from /api/meta and reload the chat-facing config (whitelist, model_info,
  // tools) so the main UI reflects the changes without a page reload.
  async refreshAfterSetup() {
    try {
      const meta = await api.meta();
      this.setupComplete = !!meta?.setup_complete;
      // Auth is env-var driven and can't change here, but keep the gate in
      // sync with the server so a 401 (no valid token) correctly drops to
      // the login screen instead of a broken authenticated-but-tokenless state.
      this.authEnabled = !!meta?.auth_enabled;
    } catch {
      /* keep the previous values */
    }
    await this.loadConfig();
  }

  // Input modalities a model claims (from /api/config model_info). Empty for an
  // unknown id, which counts as text-only everywhere else too.
  inputModalitiesFor(modelId) {
    if (!modelId) return [];
    const mods = this.modelInfo.find((m) => m.model_id === modelId)?.input_modality;
    return Array.isArray(mods) ? mods : [];
  }

  // A tool this chat cannot use right now: a specialist the picked model makes
  // pointless (it takes that input itself, so the backend leaves the tool out
  // of the request too), one whose model is not designated in settings at all,
  // or one whose external binary the server does not have. The row is shown
  // greyed out and dead rather than hidden — the same row in settings stays
  // live for the first two, since that is where their default is set.
  toolUnavailable(tool, modelId) {
    if (tool?.requires_model || tool?.requires_binary) return true;
    return !!tool?.requires_modality && this.inputModalitiesFor(modelId).includes(tool.requires_modality);
  }

  // Context window (tokens) for a model id; 0 = unknown.
  contextWindowFor(modelId) {
    if (!modelId) return 0;
    const info = this.modelInfo.find((m) => m.model_id === modelId);
    return info?.context_length ?? 0;
  }

  // Reasoning-effort levels a model accepts (from the provider's /models
  // endpoint, served via /api/config model_info). Empty = not applicable.
  effortOptionsFor(modelId) {
    if (!modelId) return [];
    const opts = this.modelInfo.find((m) => m.model_id === modelId)?.reasoning_efforts;
    return Array.isArray(opts) ? opts : [];
  }

  // Effort to preselect in the composer: the model's configured default
  // (Settings → "Default reasoning effort"), else "medium" when supported,
  // else the middle of the list.
  defaultEffortFor(modelId) {
    const opts = this.effortOptionsFor(modelId);
    if (opts.length === 0) return "";
    const d = this.modelInfo.find((m) => m.model_id === modelId)?.reasoning_default;
    if (d && opts.includes(d)) return d;
    if (opts.includes("medium")) return "medium";
    return opts[Math.floor(opts.length / 2)] ?? opts[0];
  }

  // ---- toasts ----

  toast(kind, text) {
    if (kind === "error") sonnerToast.error(text);
    else if (kind === "success") sonnerToast.success(text);
    else sonnerToast(text);
  }

  // ---- sidebar chat list ----

  async loadChats() {
    this.chatsLoading = true;
    try {
      const { chats, pinned } = await api.listChats({ limit: CHAT_PAGE });
      this.chats = chats;
      this.pinnedChats = pinned;
      this.chatsHasMore = chats.length >= CHAT_PAGE;
      this.reconcileGeneratingFlags(chats);
      this.reconcileGeneratingFlags(pinned);
    } catch (e) {
      this.toast("error", `Failed to load chats: ${e.message}`);
    } finally {
      this.chatsLoading = false;
    }
  }

  async loadMoreChats() {
    if (this.chatsLoading || !this.chatsHasMore || this.chats.length === 0)
      return;
    const last = this.chats[this.chats.length - 1];
    this.chatsLoading = true;
    try {
      const { chats: page } = await api.listChats({
        limit: CHAT_PAGE,
        before: last.updated_at,
        beforeId: last.id,
      });
      const seen = new Set(this.chats.map((c) => c.id));
      const fresh = page.filter((c) => !seen.has(c.id));
      this.chats = [...this.chats, ...fresh];
      this.chatsHasMore = page.length >= CHAT_PAGE;
      this.reconcileGeneratingFlags(page);
    } catch (e) {
      this.toast("error", `Failed to load chats: ${e.message}`);
    } finally {
      this.chatsLoading = false;
    }
  }

  async deleteChat(id) {
    try {
      await api.deleteChat(id);
    } catch (e) {
      this.toast("error", `Failed to delete chat: ${e.message}`);
      return;
    }
    this.chats = this.chats.filter((c) => c.id !== id);
    this.pinnedChats = this.pinnedChats.filter((c) => c.id !== id);
    if (this.activeChatId === id) {
      this.closeChat();
      location.hash = "#/";
    }
  }

  // ---- pinning ----

  // Update a chat's title across every list that may hold a copy (recents,
  // search results, pinned) plus the open chat, so a rename or an
  // auto-generated title never leaves a stale label in the pinned section.
  _setTitle(id, title) {
    if (title == null) return;
    for (const list of [this.chats, this.searchResults, this.pinnedChats]) {
      if (!list) continue;
      const c = list.find((x) => x.id === id);
      if (c) c.title = title;
    }
    if (this.chat && this.chat.id === id) this.chat.title = title;
  }

  // Reconcile a pin toggle into the sidebar lists. `src` is an authoritative
  // chat object (the clicked row, or a broadcast's full chat) that
  // materializes the pinned row when this client never loaded it. Idempotent:
  // the optimistic apply and the server broadcast both run through here.
  _applyPin(id, pinned, src) {
    for (const list of [this.chats, this.searchResults, this.pinnedChats]) {
      if (!list) continue;
      const c = list.find((x) => x.id === id);
      if (c) c.pinned = pinned;
    }
    if (this.chat && this.chat.id === id) this.chat.pinned = pinned;
    const i = this.pinnedChats.findIndex((c) => c.id === id);
    if (pinned && i < 0) {
      const row = src ?? this.chats.find((c) => c.id === id);
      if (row) {
        this.pinnedChats = [...this.pinnedChats, row].sort(
          (a, b) => (b.updated_at ?? 0) - (a.updated_at ?? 0),
        );
      }
    } else if (!pinned && i >= 0) {
      this.pinnedChats.splice(i, 1);
    }
  }

  // Pin/unpin from the sidebar: optimistic, reverted if the server refuses.
  // The chat_updated broadcast (which reaches every client, this one
  // included) re-applies the same state idempotently.
  setPinned(chat, pinned) {
    this._applyPin(chat.id, pinned, chat);
    api.patchChat(chat.id, { pinned }).catch((e) => {
      this._applyPin(chat.id, !pinned, chat);
      this.toast(
        "error",
        `Failed to ${pinned ? "pin" : "unpin"} chat: ${e.message}`,
      );
    });
  }

  // ---- the stream: sidebar state for background chats + titles ----

  handleGlobalEvent(ev) {
    // The open chat's own half owns its state; global events for it are
    // duplicates (the stream's seq dedupe drops most of them).
    switch (ev.type) {
      case "title": {
        // The title task's final auto-generated title.
        if (!ev.chat_id || ev.title == null) break;
        this._setTitle(ev.chat_id, ev.title);
        break;
      }
      case "generating_snapshot": {
        // Full server-side truth on (re)connect: additions and removals are
        // both safe. The active chat is excluded — its stream owns it.
        const live = new Set(ev.chat_ids ?? []);
        for (const id of live) {
          if (id !== this.activeChatId) this.chatGeneratingIds.add(id);
        }
        for (const id of [...this.chatGeneratingIds]) {
          if (id !== this.activeChatId && !live.has(id)) {
            this.chatGeneratingIds.delete(id);
          }
        }
        break;
      }
      case "generation_started": {
        if (ev.chat_id && ev.chat_id !== this.activeChatId) {
          this.chatGeneratingIds.add(ev.chat_id);
          this.bumpChatInList(ev.chat_id);
        }
        break;
      }
      case "done": {
        if (!ev.chat_id || ev.chat_id === this.activeChatId) break;
        if (ev.continues) break; // a queued batch keeps the chat generating
        this.chatGeneratingIds.delete(ev.chat_id);
        this.bumpChatInList(ev.chat_id);
        break;
      }
      case "chat_updated": {
        const id = ev.chat_id;
        if (!id) break;
        if (ev.chat) {
          // A pin toggle broadcasts the full chat.
          const c = normalizeChat(ev.chat);
          this._setTitle(id, c.title);
          this._applyPin(id, c.pinned, c);
        } else {
          // A rename broadcasts the title only.
          this._setTitle(id, ev.title);
        }
        break;
      }
      case "config_changed": {
        // A settings save rebuilds the MCP tool catalog server-side (async
        // reconnect); refetch the chat-facing config so the tools menu and
        // model picker update without a page reload.
        this.loadConfig();
        break;
      }
    }
  }

  // Sidebar reconciliation from the chat list payload (initial load, focus
  // refresh): each chat carries a live `generating` flag. The global stream
  // keeps it current afterwards.
  reconcileGeneratingFlags(page) {
    for (const c of page) {
      if (c.id === this.activeChatId) continue; // stream owns the active chat
      if (c.generating) this.chatGeneratingIds.add(c.id);
      else this.chatGeneratingIds.delete(c.id);
    }
  }

  // ---- per-chat tool toggles ----

  // Effective enabled state for one catalog tool: the chat's override wins,
  // otherwise the server-config default_enabled.
  toolEnabled(tool) {
    const o = this.chatToolOverrides;
    return tool.name in o ? !!o[tool.name] : !!tool.default_enabled;
  }

  toggleTool(name, checked) {
    this.chatToolOverrides = { ...this.chatToolOverrides, [name]: checked };
    if (this.chat) {
      this.patchChat({ tools: { ...this.chatToolOverrides } });
    }
  }

  // User-facing label for a tool name: the catalog's title (integrated tools'
  // hardcoded one, MCP tools' settings override or what their server
  // declared). '' when there is none or the tool left the catalog — callers
  // fall back to the raw name.
  toolTitle(name) {
    return (this.config?.tools ?? []).find((t) => t.name === name)?.title || '';
  }

  // ---- active chat ----

  // (Re)open the one SSE connection. chatId null = home view: the global
  // half only. Switching chats reconnects, because the subscribed chat is a
  // query parameter — the snapshot on reconnect re-syncs the sidebar.
  attachStream(chatId = null) {
    this.detachStream();
    this.stream = new AppStream(
      chatId,
      (ev) => this.handleStreamEvent(ev),
      (ev) => this.handleGlobalEvent(ev),
    );
  }

  detachStream() {
    if (this.stream) {
      this.stream.close();
      this.stream = null;
    }
  }

  async openChat(id) {
    if (this.activeChatId === id && this.chat) return;
    this.detachStream();
    this.destroyLive();
    // Handoff: if the chat we're leaving is mid-generation, its entry in
    // chatGeneratingIds must survive the switch (its stream — which owned
    // that entry — is gone now; the global stream clears it on done).
    if (this.generating && this.activeChatId) {
      this.chatGeneratingIds.add(this.activeChatId);
    }
    this.generating = false;
    this.activeChatId = id;
    this.chat = null;
    this.messages = [];
    this.queue = [];
    this.chatUsage = null;
    // Cleared while loading; the chat's persisted toggles replace these below.
    this.chatToolOverrides = {};
    this.chatLoading = true;
    try {
      const { chat, messages, usage, queue } = await api.getChat(id);
      if (this.activeChatId !== id) return; // navigated away meanwhile
      this.chat = chat;
      this.messages = messages;
      this.queue = queue;
      this.msgsVersion++;
      this.chatUsage = usage ?? null; // per-chat token totals for the top bar
      this.chatToolOverrides = { ...(chat.tools ?? {}) };
      const gen = messages.find(
        (m) => m.role === "assistant" && m.status === "generating",
      );
      if (gen) {
        this.generating = true;
        this.startLive(gen.id);
      }
      this.attachStream(id);
    } catch (e) {
      this.toast("error", `Failed to open chat: ${e.message}`);
      if (this.activeChatId === id) {
        this.activeChatId = null;
        location.hash = "#/";
      }
    } finally {
      this.chatLoading = false;
    }
  }

  closeChat() {
    this.detachStream();
    this.destroyLive();
    if (this.generating && this.activeChatId) {
      this.chatGeneratingIds.add(this.activeChatId);
    }
    this.generating = false;
    this.activeChatId = null;
    this.chat = null;
    this.messages = [];
    this.queue = [];
    this.chatUsage = null;
    this.chatToolOverrides = {};
    // Drop the closed chat's delta half but stay connected for the sidebar.
    // Not conditional on a stream being attached: a chat whose load failed
    // (openChat's error path) detaches without attaching again, and this
    // closeChat is the only thing that can restore the connection.
    if (this.authed) this.attachStream();
  }

  async refreshChat() {
    const id = this.activeChatId;
    if (!id) return;
    // Retry rather than apply a response that raced a local mutation (a
    // send, an SSE user_message / generation_started / done / queue_updated):
    // its snapshot predates those rows and would wipe them, including the live
    // assistant placeholder, whose disappearance hides the whole streaming
    // reply until the next refresh. Deltas never mutate `messages`, so a
    // running stream does not loop this.
    for (;;) {
      const version = this.msgsVersion;
      let data;
      try {
        data = await api.getChat(id);
      } catch (e) {
        this.toast("error", `Failed to refresh chat: ${e.message}`);
        return;
      }
      if (this.activeChatId !== id) return; // navigated away meanwhile
      if (version !== this.msgsVersion) continue;
      const { chat, messages, usage, queue } = data;
      this.chat = chat;
      this.queue = queue;
      // Assign only on a real change. A focus refresh (the WebView fires
      // `focus` when a native picker/camera closes, and on every alt-tab)
      // usually returns the very same conversation; swapping in fresh object
      // identities anyway rebuilds MessageList's `items`, re-fires every row's
      // track effect and re-scrolls the pane — the visible "refresh" flicker.
      // ponytail: JSON compare, O(chat size) per refresh — an id+updated_at
      // signature is the upgrade path if long chats ever make it show up.
      if (JSON.stringify(messages) !== JSON.stringify(this.messages))
        this.messages = messages;
      if (usage) this.chatUsage = usage;
      // Keep the sidebar entries (recents + pinned) in sync with the
      // freshly fetched title.
      this._setTitle(id, chat.title);
      const still = messages.find(
        (m) => m.role === "assistant" && m.status === "generating",
      );
      if (!still) this.generating = false;
      return;
    }
  }

  // ---- sidebar search ----

  // Run a title search; empty query clears back to recent chats.
  async runSearch(query) {
    this.searchQuery = query;
    const q = query.trim();
    if (!q) {
      this.searchResults = null;
      this.searchLoading = false;
      return;
    }
    this.searchLoading = true;
    try {
      this.searchResults = await api.searchChats(q);
    } catch (e) {
      this.toast("error", `Search failed: ${e.message}`);
      this.searchResults = [];
    } finally {
      this.searchLoading = false;
    }
  }

  clearSearch() {
    this.searchQuery = "";
    this.searchResults = null;
  }

  onFocus() {
    if (!this.authed) return;
    // Config too: a resumed app never re-runs init() (Android keeps the
    // WebView process alive), so without this the model picker, tools menu
    // and upload limits stay stale until the process is killed.
    this.loadConfig();
    this.loadChats();
    if (this.activeChatId && !this.generating) this.refreshChat();
  }

  // ---- sending ----

  // Ensure a server-side chat exists before the first completion request
  // (crash-safe ordering: POST /chats first, then the message). Returns
  // {chatId, created}: created marks a chat made by THIS call so send() can
  // roll it back if the send fails (no empty chat left in the sidebar).
  async ensureChat() {
    if (this.activeChatId && this.chat)
      return { chatId: this.activeChatId, created: false };
    const model = this.newChatModel || undefined;
    // Carry the composer's effort selection (explicit choice, else the
    // displayed default) so the first generation already honors it.
    const effort = this.newChatEffort || this.defaultEffortFor(model);
    const params = {};
    if (effort) params.reasoning_effort = effort;
    // Tool overrides toggled before the chat existed.
    const tools = Object.keys(this.chatToolOverrides).length
      ? { ...this.chatToolOverrides }
      : undefined;
    const chat = await api.createChat(
      model,
      Object.keys(params).length ? params : undefined,
      tools,
    );
    this.chats.unshift(chat);
    this.chat = chat;
    this.messages = [];
    this.queue = [];
    this.activeChatId = chat.id;
    this.generating = false;
    this.attachStream(chat.id);
    location.hash = `#/c/${chat.id}`;
    // The draft became a real chat: reset the new-chat model/effort so the
    // NEXT new chat starts from the (possibly updated) configured default and
    // loadConfig follows default-model changes again.
    this.newChatModelTouched = false;
    this.newChatModel = this.config?.models?.default_chat_model ?? "";
    this.newChatEffort = "";
    // A draft this send did not consume — a voice note sends the take alone
    // and leaves the typed text waiting — follows the chat it was meant for.
    const leftover = this.drafts[""];
    if (leftover) this.drafts = { ...this.drafts, [chat.id]: leftover, "": "" };
    return { chatId: chat.id, created: true };
  }

  // attachments: staged pending entries ({file, previewUrl, ...}); they
  // reach the server only now, at send time.
  async send(content, attachments = []) {
    // Staged entries already carry the attachment shape the bubble renders
    // (id/filename/kind) plus previewUrl, the local object URL the composer's
    // chip and the staged lightbox paint; the message row shows a loading chip
    // until the server's row arrives instead (MessageItem).
    this.outgoing = {
      id: "outgoing",
      role: "user",
      status: "outgoing",
      content,
      attachments,
    };
    try {
      const { chatId, created } = await this.ensureChat();
      try {
        const ids = await this._upload(chatId, attachments);
        await this._postMessage(chatId, content, ids);
        this._revokePreviews(attachments);
      } catch (e) {
        // A chat created by this attempt must not linger messageless (it
        // would sit in the sidebar with nothing in it); the delete also
        // cascades away any orphans a failed upload left behind.
        if (created) await this.deleteChat(chatId);
        throw e;
      }
    } catch (e) {
      this.toast("error", `Failed to send: ${e.message}`);
      throw e;
    } finally {
      // Success: the real user message + assistant placeholder were pushed
      // above in this same tick, so the swap renders in one frame. Failure:
      // the Composer restores the draft and staged files.
      this.outgoing = null;
    }
  }

  // Same order in and out (the server rejects the whole request on any bad
  // file, never skips one). ponytail: a failed send leaves its ids behind:
  // orphan uuids that never render, not worth a cleanup.
  async _upload(chatId, attachments) {
    if (attachments.length === 0) return [];
    const metas = await api.uploadAttachments(
      chatId,
      attachments.map((a) => a.file),
    );
    return metas.map((m) => m.id);
  }

  // Only once the message is accepted: a send that throws hands the staged
  // entries back to the Composer, which still paints these URLs.
  _revokePreviews(attachments) {
    attachments.forEach((a) => a.previewUrl && URL.revokeObjectURL(a.previewUrl));
  }

  async _postMessage(chatId, content, ids) {
    const res = await api.sendMessage(chatId, content, ids);
    if (this.activeChatId !== chatId) return; // navigated away meanwhile
    const um = res?.user_message ?? res?.message;
    if (um && !this.messages.some((m) => m.id === um.id)) {
      this.messages.push(normalizeMessage(um));
    }
    const aid = res?.assistant_message_id ?? res?.assistant_id;
    if (aid) {
      this.generating = true;
      // The SSE generation_started (+ first deltas) can arrive BEFORE the
      // POST resolves; restarting live here would wipe those deltas and
      // the beginning of the reply would be missing until refresh.
      if (!(this.live && this.live.messageId === aid)) this.startLive(aid);
      if (!this.messages.some((m) => m.id === aid)) {
        this.messages.push(placeholderAssistant(chatId, aid));
      }
    } else {
      this.generating = true;
    }
    this.msgsVersion++;
    this.stream?.kick();
    this.bumpChatInList(chatId);
  }

  // Queue a message behind the running reply instead of sending it: a
  // "steer" goes in at the reply's next turn boundary, a "follow_up" once the
  // reply has ended. Same staged-attachment contract as send().
  async enqueue(kind, content, attachments = []) {
    const chatId = this.activeChatId;
    if (!chatId) return this.send(content, attachments);
    try {
      const ids = await this._upload(chatId, attachments);
      try {
        // The row shows up through queue_updated, not this response: the
        // stream is ordered, and a reply ending right now can discard the
        // item before the response lands.
        await api.enqueue(chatId, kind, content, ids);
      } catch (e) {
        if (e.status !== 409) throw e;
        // The reply ended while this was on its way, so there is nothing left
        // to queue behind: it goes out as an ordinary message.
        await this._postMessage(chatId, content, ids);
      }
      this._revokePreviews(attachments);
    } catch (e) {
      this.toast("error", `Failed to send: ${e.message}`);
      throw e;
    }
  }

  async dequeue(itemId) {
    const chatId = this.activeChatId;
    if (!chatId) return;
    this.queue = this.queue.filter((q) => q.id !== itemId);
    this.msgsVersion++;
    try {
      await api.dequeue(chatId, itemId);
    } catch (e) {
      // 404: it was sent or discarded first, and the stream already said so.
      if (e.status === 404) return;
      this.toast("error", `Failed to remove: ${e.message}`);
      this.refreshChat();
    }
  }

  bumpChatInList(chatId) {
    for (const list of [this.chats, this.pinnedChats]) {
      const idx = list.findIndex((c) => c.id === chatId);
      if (idx > 0) {
        const [c] = list.splice(idx, 1);
        c.updated_at = Date.now();
        list.unshift(c);
      }
    }
  }

  async regenerate() {
    const id = this.activeChatId;
    if (!id || this.generating) return;
    try {
      await api.regenerate(id);
      this.generating = true;
      await this.refreshChat();
      this.stream?.kick();
    } catch (e) {
      this.toast("error", `Failed to regenerate: ${e.message}`);
    }
  }

  // Editing while a reply is streaming is allowed: the server stops that
  // generation and re-generates from the edited message. A failure must NOT
  // clear `generating` — the server still owns that state, and clearing it
  // here would show Send while a reply is in fact still running.
  async editMessage(messageId, content, attachmentIds) {
    const id = this.activeChatId;
    if (!id) return;
    try {
      await api.editMessage(id, messageId, content, attachmentIds);
      this.generating = true;
      await this.refreshChat();
      this.stream?.kick();
    } catch (e) {
      this.toast("error", `Failed to edit message: ${e.message}`);
    }
  }

  async stopGeneration() {
    const id = this.activeChatId;
    if (!id) return;
    try {
      await api.stopGeneration(id);
    } catch (e) {
      if (e.status === 404) {
        // generation already finished between click and request
        this.generating = false;
        await this.refreshChat();
      } else {
        this.toast("error", `Failed to stop: ${e.message}`);
      }
    }
  }

  // ---- chat settings ----

  async patchChat(patch) {
    const id = this.activeChatId;
    if (!id || !this.chat) return;
    const prev = this.chat;
    this.chat = normalizeChat({ ...this.chat, ...patch });
    try {
      await api.patchChat(id, patch);
    } catch (e) {
      this.chat = prev;
      this.toast("error", `Failed to save settings: ${e.message}`);
    }
  }

  // ---- composer draft + attachments ----

  // Draft text for the current composer target ("" = not-yet-created chat).
  draftFor() {
    return this.drafts[this.activeChatId ?? ""] ?? "";
  }

  setDraft(text) {
    const key = this.activeChatId ?? "";
    this.drafts = { ...this.drafts, [key]: text };
  }

  // Pending attachments for the current composer target. ensureChat() may
  // remount the Composer (route change), so this lives in the store.
  pendingList() {
    return this.pendingAttachments[this.activeChatId ?? ""] ?? [];
  }

  // Stage files for the next send entirely client-side: no chat is created
  // and nothing is uploaded until send(). A staged entry's `file` is exactly
  // what gets sent — the server does the converting.
  async addAttachments(files) {
    // Classified up front so the staging loop below stays synchronous: reading
    // and writing pendingAttachments in the same tick is what keeps two
    // overlapping calls (paste, then drop) from clobbering each other.
    const kinds = await Promise.all(files.map(classifyFile));
    const key = this.activeChatId ?? "";
    const list = this.pendingAttachments[key] ?? [];
    const limits = this.config?.limits ?? {};
    const maxFiles = limits.max_upload_files ?? FALLBACK_MAX_FILES;
    const maxBytes = limits.upload_max_file_bytes ?? 0;
    const maxRawBytes =
      limits.max_raw_upload_bytes ?? FALLBACK_MAX_RAW_UPLOAD_BYTES;

    const staged = [];
    for (const [i, file] of files.entries()) {
      if (list.length + staged.length >= maxFiles) {
        this.toast("error", `Too many attachments (max ${maxFiles})`);
        break;
      }
      const name = file.name || "file";
      // "image" | "audio" | "pdf" | "text" | "empty" | "" (refused)
      const kind = kinds[i];
      if (kind === "empty") {
        this.toast("error", `${name}: empty file`);
        continue;
      }
      if (!kind) {
        this.toast("error", `${name}: unsupported file type`);
        continue;
      }
      // The raw cap is the server's read limit and applies to everything. The
      // stored cap only applies to what is stored verbatim: media is converted
      // server-side, so its stored size is the server's to judge (and its
      // refusal arrives as a toast from send()).
      const converts = kind === "image" || kind === "audio";
      if (
        file.size > maxRawBytes ||
        (!converts && maxBytes > 0 && file.size > maxBytes)
      ) {
        this.toast("error", `${name}: file too large`);
        continue;
      }
      staged.push({
        id: pendingId(), // local only; the server assigns real ids at send
        file,
        filename: name,
        size: file.size,
        // the classified kind verbatim: a row still on its way up has no mime,
        // so the kind is what picks it out until the server's row arrives
        kind,
        previewUrl:
          kind === "image" && previewsLocally(name) ? URL.createObjectURL(file) : "",
      });
    }
    if (staged.length) {
      this.pendingAttachments = {
        ...this.pendingAttachments,
        [key]: [...list, ...staged],
      };
    }
    return staged;
  }

  dropPending(key, id) {
    const all = this.pendingAttachments[key] ?? [];
    const att = all.find((a) => a.id === id);
    if (att?.previewUrl) URL.revokeObjectURL(att.previewUrl);
    this.pendingAttachments = {
      ...this.pendingAttachments,
      [key]: all.filter((a) => a.id !== id),
    };
  }

  // Explicit removal revokes the preview object URL; clearPendingAttachments
  // (send-time) does NOT — the failure path restores the same entries.
  removePendingAttachment(attachmentId) {
    this.dropPending(this.activeChatId ?? "", attachmentId);
  }

  restorePendingAttachment(att) {
    const key = this.activeChatId ?? "";
    const list = this.pendingAttachments[key] ?? [];
    if (!list.some((a) => a.id === att.id)) {
      this.pendingAttachments = {
        ...this.pendingAttachments,
        [key]: [...list, att],
      };
    }
  }

  clearPendingAttachments() {
    const key = this.activeChatId ?? "";
    if (this.pendingAttachments[key]) {
      this.pendingAttachments = { ...this.pendingAttachments, [key]: [] };
    }
  }

  // ---- live generation state ----

  startLive(messageId) {
    this.destroyLive();
    this.liveContent = "";
    this.live = {
      messageId,
      display: "",
      // Reasoning is kept PER TURN (index = tool-loop turn): the raw text the
      // server sent, plus the typewriter's animated copy for rendering.
      reasoningParts: [],
      reasoningDisplay: [],
      // Turns the server reported complete (turn_complete): everything below
      // this index finished thinking and shows a checkmark.
      doneTurns: 0,
      toolCalls: [],
      attachments: [],
      status: "generating",
      error: "",
    };
    this.tw = new Typewriter((d) => {
      this.liveContent = d;
      if (this.live) this.live.display = d;
    });
    this.twr = null;
    this.twrTurn = -1;
  }

  destroyLive() {
    this.tw?.destroy();
    this.twr?.destroy();
    this.tw = null;
    this.twr = null;
    this.twrTurn = -1;
    this.live = null;
    this.liveContent = "";
  }

  upsertToolCall(callId, patch) {
    if (!this.live) return;
    const existing = this.live.toolCalls.find((t) => t.call_id === callId);
    if (existing) {
      Object.assign(existing, patch);
    } else {
      this.live.toolCalls.push({
        call_id: callId,
        name: "",
        args: "",
        turn: 0,
        result: "",
        is_error: false,
        pending: true,
        ...patch,
      });
    }
  }

  handleStreamEvent(ev) {
    switch (ev.type) {
      case "idle": {
        // No active generation: reconcile in case we missed the tail of a
        // previous generation (reconnect after the grace period). Reload
        // persisted state and drop any stuck live/generating UI. `idle` only
        // fires once per subscribe (the server keeps the SSE open), so this
        // doesn't loop.
        this.generating = false;
        if (this.activeChatId) this.chatGeneratingIds.delete(this.activeChatId);
        this.destroyLive();
        this.refreshChat();
        break;
      }
      case "generation_started": {
        // A live reply this client never saw end (a reconnect across a queued
        // handoff): its final state exists only on the server.
        const missed = !!this.live && this.live.messageId !== ev.message_id;
        this.generating = true;
        if (this.activeChatId) this.chatGeneratingIds.add(this.activeChatId);
        // A reply started by a queued batch carries the user message it
        // answers, which has to land above the reply's own row.
        if (ev.message && !this.messages.some((m) => m.id === ev.message.id)) {
          this.messages.push(normalizeMessage(ev.message));
          this.msgsVersion++;
        }
        if (!(this.live && this.live.messageId === ev.message_id))
          this.startLive(ev.message_id);
        if (
          ev.message_id &&
          !this.messages.some((m) => m.id === ev.message_id)
        ) {
          this.messages.push(
            placeholderAssistant(this.activeChatId, ev.message_id),
          );
          this.msgsVersion++;
        }
        if (missed) this.refreshChat();
        break;
      }
      case "queue_updated":
        this.queue = ev.queue ?? [];
        this.msgsVersion++;
        break;
      case "delta":
        if (this.live && ev.message_id === this.live.messageId)
          this.tw?.push(ev.content ?? "");
        break;
      case "reasoning_delta": {
        if (!this.live || ev.message_id !== this.live.messageId) break;
        const turn = ev.turn ?? 0;
        const parts = this.live.reasoningParts;
        // A turn that produced no thinking leaves a hole; pad so the array
        // index stays the turn number.
        while (parts.length <= turn) parts.push("");
        while (this.live.reasoningDisplay.length <= turn)
          this.live.reasoningDisplay.push("");
        parts[turn] += ev.content ?? "";
        // One typewriter per turn: when the next turn starts thinking, the
        // previous turn's block is complete and must stop growing.
        if (turn !== this.twrTurn) {
          this.twr?.flush();
          this.twr?.destroy();
          this.twrTurn = turn;
          this.twr = new Typewriter((d) => {
            if (this.live) this.live.reasoningDisplay[turn] = d;
          });
        }
        this.twr.push(ev.content ?? "");
        break;
      }
      case "turn_complete":
        // The provider stream for this turn ended, so its thinking block is
        // done (checkmark) whether or not it produced tool calls.
        if (
          this.live &&
          (!ev.message_id || ev.message_id === this.live.messageId)
        )
          this.live.doneTurns = Math.max(
            this.live.doneTurns,
            (ev.turn ?? 0) + 1,
          );
        break;
      case "tool_call_started":
        this.upsertToolCall(ev.call_id, {
          name: ev.name ?? "",
          turn: ev.turn ?? 0,
          pending: true,
        });
        break;
      case "tool_call_delta": {
        // Incremental arguments fragment: append live so the call's arguments
        // stream in. tool_call_done re-delivers the full arguments, which
        // self-heals any reconnect mid-stream (partial args replaced).
        if (!this.live) break;
        const t = this.live.toolCalls.find((t) => t.call_id === ev.call_id);
        if (t) t.args += ev.arguments ?? "";
        else
          this.upsertToolCall(ev.call_id, {
            args: ev.arguments ?? "",
            turn: ev.turn ?? 0,
            pending: true,
          });
        break;
      }
      case "tool_call_done": {
        // The start event can be missed (name streamed late); the done
        // event always carries the name, so set it here too.
        const patch = {
          args: ev.arguments ?? "",
          turn: ev.turn ?? 0,
          pending: true,
        };
        if (ev.name) patch.name = ev.name;
        this.upsertToolCall(ev.call_id, patch);
        break;
      }
      case "tool_result": {
        const patch = {
          result: ev.result ?? "",
          is_error: !!ev.is_error,
          pending: false,
        };
        // Never wipe a known name with undefined (omitempty on the wire).
        if (ev.name) patch.name = ev.name;
        this.upsertToolCall(ev.call_id, patch);
        break;
      }
      case "attachment_created": {
        // A tool put a file on the generating assistant message (attach,
        // which stores and shows in one call) — show the attachment chip once
        // the reply lands.
        const att = ev.attachment;
        if (
          att &&
          this.live &&
          ev.message_id === this.live.messageId &&
          !this.live.attachments.some((a) => a.id === att.id)
        ) {
          this.live.attachments.push(att);
        }
        break;
      }
      case "status":
        if (
          this.live &&
          (!ev.message_id || ev.message_id === this.live.messageId)
        ) {
          this.live.status = ev.status ?? this.live.status;
          this.live.error = ev.error ?? "";
        }
        break;
      case "done": {
        this.tw?.flush();
        this.twr?.flush();
        const mid = this.live?.messageId;
        if (mid) {
          const idx = this.messages.findIndex((m) => m.id === mid);
          const finalStatus =
            this.live?.status && this.live.status !== "generating"
              ? this.live.status
              : "complete";
          const finalCalls = (this.live?.toolCalls ?? []).map((t) => ({
            provider_call_id: t.call_id,
            name: t.name,
            arguments: t.args,
            turn: t.turn ?? 0,
            // Carry the live results over: the tool messages behind them only
            // arrive with refreshChat, and without them every finished call
            // would flash as interrupted until it lands.
            result: t.result ?? "",
            is_error: !!t.is_error,
            pending: !!t.pending,
          }));
          if (idx >= 0) {
            this.messages[idx] = {
              ...this.messages[idx],
              status: finalStatus,
              content: this.liveContent,
              reasoning: [...(this.live?.reasoningParts ?? [])],
              error: this.live?.error ?? "",
              tool_calls: finalCalls,
              // Keep tool-created files visible until refreshChat lands.
              attachments: [...(this.live?.attachments ?? [])],
              // done carries per-turn usage and is replayed, so stamping it
              // here can't be lost between reconnects.
              ...(ev.prompt_tokens || ev.completion_tokens || ev.duration_ms
                ? {
                    prompt_tokens: ev.prompt_tokens ?? 0,
                    completion_tokens: ev.completion_tokens ?? 0,
                    context_tokens: ev.context_tokens ?? 0,
                    duration_ms: ev.duration_ms ?? 0,
                  }
                : {}),
            };
            this.msgsVersion++;
          }
        }
        this.destroyLive();
        // `continues`: a queued batch is the next reply and its
        // generation_started is right behind this event, so the chat never
        // reads as idle in between.
        if (!ev.continues) {
          this.generating = false;
          if (this.activeChatId)
            this.chatGeneratingIds.delete(this.activeChatId);
        }
        if (ev.prompt_tokens || ev.completion_tokens || ev.duration_ms) {
          const cur = this.chatUsage ?? {
            prompt_tokens: 0,
            completion_tokens: 0,
          };
          this.chatUsage = {
            prompt_tokens: cur.prompt_tokens + (ev.prompt_tokens ?? 0),
            completion_tokens:
              cur.completion_tokens + (ev.completion_tokens ?? 0),
          };
        }
        // Sync persisted state (real seq ordering, tool result messages).
        // Not across a handoff: the next reply is already streaming, and the
        // chain's last done syncs everything.
        if (!ev.continues) this.refreshChat();
        break;
      }
      case "user_message": {
        const m = ev.message;
        if (m && !this.messages.some((x) => x.id === m.id)) {
          this.messages.push(normalizeMessage(m));
          this.msgsVersion++;
        }
        break;
      }
      case "chat_updated": {
        const id = ev.chat_id || this.activeChatId;
        if (ev.chat) {
          const c = normalizeChat(ev.chat);
          this._setTitle(id, c.title);
          this._applyPin(id, c.pinned, c);
        } else {
          this._setTitle(id, ev.title);
        }
        break;
      }
      case "settings_updated": {
        if (ev.chat) {
          this.chat = normalizeChat(ev.chat);
          // Changed on another client: the toggles render from the override
          // map, so follow the server's copy.
          this.chatToolOverrides = { ...(this.chat.tools ?? {}) };
        }
        break;
      }
      case "messages_reset": {
        // History was truncated on another client (edit/resend or regenerate).
        this.refreshChat();
        break;
      }
    }
  }
}

export const app = new AppState();
