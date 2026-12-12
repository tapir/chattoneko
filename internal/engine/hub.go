// Package engine runs LLM generations: the turn loop, the active-generation
// registry, and the per-chat SSE fan-out hub.
package engine

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"

	"chattoneko/internal/store"
)

// WireEvent is one SSE event as it goes on the wire.
type WireEvent struct {
	Seq int64 `json:"seq,omitempty"`
	// Epoch identifies the hub incarnation that stamped the seq space.
	// Seq is only monotonic within one hub lifetime: pruning a hub and
	// recreating it starts seq over at 1. Clients seeing a new epoch must
	// reset their dedupe baseline, or a stale lastSeq silently drops every
	// event of the next generation.
	Epoch     string `json:"epoch,omitempty"`
	Type      string `json:"type"`
	ChatID    string `json:"chat_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	// Turn is the tool-loop iteration (0-based) an event belongs to:
	// reasoning_delta accumulates into that turn's thinking block, tool_call_*
	// render under it, and turn_complete marks that turn's thinking done.
	Turn      int    `json:"turn,omitempty"`
	Content   string `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Result    string `json:"result,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	Status    string `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
	Title     string `json:"title,omitempty"`
	// Per-turn usage + duration, set on the "done" event.
	PromptTokens     int64          `json:"prompt_tokens,omitempty"`
	ContextTokens    int64          `json:"context_tokens,omitempty"`
	CompletionTokens int64          `json:"completion_tokens,omitempty"`
	DurationMs       int64          `json:"duration_ms,omitempty"`
	Message          *store.Message `json:"message,omitempty"`
	Chat             *store.Chat    `json:"chat,omitempty"`
	// Attachment is set on attachment_created: a tool-generated file was
	// linked to the generating assistant message (download chip in the UI).
	Attachment *store.AttachmentMeta `json:"attachment,omitempty"`
	// Queue is set on queue_updated: the chat's full queue after the change.
	Queue []QueueItem `json:"queue,omitempty"`
	// Continues is set on the done event of a generation that hands off to a
	// queued batch: another generation_started follows immediately, so the
	// client keeps its generating state.
	Continues bool `json:"continues,omitempty"`
	// ChatIDs is set on the global stream's generating_snapshot event.
	ChatIDs []string `json:"chat_ids,omitempty"`
}

const subscriberBuffer = 1024

// chatHub is the per-chat fan-out hub. One generation at a time.
type chatHub struct {
	mu      sync.Mutex
	id      string
	epoch   string // hub incarnation id, stamped on every event (see WireEvent)
	gen     *activeGen
	claimed bool        // generation slot reserved (between ClaimGeneration and StartClaimedGeneration)
	queue   []QueueItem // messages queued for the running generation (never persisted)
	subs    map[int]chan WireEvent
	nextSub int
	seq     int64 // chat-scoped monotonic event sequence; persists across generations
	// global fans sidebar-relevant lifecycle events out to the engine's
	// all-chats stream subscribers (see Engine.deliverGlobal).
	global func(WireEvent)
}

// hubEpochs numbers hub incarnations so clients can detect a seq-space
// reset across hub pruning/recreation.
var hubEpochs atomic.Int64

func newChatHub(id string, global func(WireEvent)) *chatHub {
	return &chatHub{id: id, epoch: strconv.FormatInt(hubEpochs.Add(1), 36), subs: map[int]chan WireEvent{}, global: global}
}

// deliver sends an event to every subscriber; a subscriber whose buffer is
// full is detached (its channel is closed) and must reconnect — the replay
// buffer covers the gap. The event is also fanned out to global (all-chats)
// subscribers, which filter by type. Callers stamp ChatID (publishers must
// set it BEFORE buffering, so replays carry it too).
func (h *chatHub) deliver(ev WireEvent) {
	for id, ch := range h.subs {
		select {
		case ch <- ev:
		default:
			close(ch)
			delete(h.subs, id)
		}
	}
	if h.global != nil {
		h.global(ev)
	}
}

// activeGen tracks one in-flight generation.
type activeGen struct {
	mu        sync.Mutex
	chatID    string
	messageID string
	ctx       context.Context    // generation ctx (child of server ctx)
	cancel    context.CancelFunc // stop/deletion/shutdown only
	buffer    []WireEvent        // generation events only (replayable)
	text      string
	// reasoning holds ONE entry per tool-loop turn, index = turn (an entry is
	// "" when that turn produced no thinking). Guarded by mu; readers clone it.
	reasoning []string
	dirty     bool
	stopped   bool // user requested stop
	deleted   bool // chat was deleted; skip persistence on finalize
	done      bool // finalized; kept briefly for late-subscriber replay (grace period)
	// finished is closed when the turn-loop goroutine exits. CancelAndClaim
	// waits on it so a history rewrite can never race the canceled
	// generation's last DB writes.
	finished chan struct{}
	// attCache memoizes attachment blobs fetched while building provider
	// messages (they don't change mid-generation). Only the runGeneration
	// goroutine touches it — no lock needed.
	attCache map[string]*store.Attachment
	// attSent tracks attachment ids already published as attachment_created
	// (tool-generated files), so scanning after each tool call publishes each
	// file exactly once. Only the runGeneration goroutine touches it.
	attSent map[string]bool
}

// publishGen appends a generation event to the replay buffer with the next
// chat-scoped seq and delivers it. Events are bound to the generation that
// produces them: CancelAndClaim drops the hub reference while the canceled
// turn loop may still be streaming its last events, and those would be stamped
// with the next generation's message id and pollute its replay buffer, so a
// superseded generation's events are suppressed entirely. Caller holds
// chatHub.mu.
func (h *chatHub) publishGen(ag *activeGen, ev WireEvent) {
	if h.gen != ag {
		return
	}
	// Stamped BEFORE buffering so replayed events carry it too — the merged
	// /api/stream routes by chat_id.
	ev.ChatID = h.id
	h.seq++
	ev.Seq = h.seq
	ev.Epoch = h.epoch
	ev.MessageID = ag.messageID
	ag.mu.Lock()
	ag.buffer = append(ag.buffer, ev)
	ag.mu.Unlock()
	h.deliver(ev)
}

// publishChat broadcasts a chat-level event (not replayed, no seq).
// Exception: chat_updated is appended to the grace-period replay buffer with
// a seq, because a rename can land right after done and a subscriber
// reconnecting in that window must not lose it — a dropped chat_updated
// leaves the sidebar title stale until a full reload.
// Caller holds chatHub.mu.
func (h *chatHub) publishChat(ev WireEvent) {
	ev.ChatID = h.id // see publishGen
	ev.Epoch = h.epoch
	if ev.Type == "chat_updated" && h.gen != nil {
		h.seq++
		ev.Seq = h.seq
		h.gen.mu.Lock()
		h.gen.buffer = append(h.gen.buffer, ev)
		h.gen.mu.Unlock()
	}
	h.deliver(ev)
}
