package engine

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"chattoneko/internal/store"
)

// Queued message kinds.
const (
	// QueueSteer is injected at the next turn boundary of the tool loop.
	QueueSteer = "steer"
	// QueueFollowUp goes out only once the response has fully ended.
	QueueFollowUp = "follow_up"
)

// ErrNoGeneration is returned by Enqueue when the chat has no running
// generation. Handlers map it to HTTP 409.
var ErrNoGeneration = errors.New("no active generation for this chat")

// QueueItem is a message queued while a generation runs. It lives in memory
// only: a stopped or failed generation discards the queue.
type QueueItem struct {
	ID          string                 `json:"id"`
	Kind        string                 `json:"kind"`
	Content     string                 `json:"content"`
	Attachments []store.AttachmentMeta `json:"attachments"`
}

// handoff is a queued batch turned into rows: the merged user message plus
// the generation prepared to answer it.
type handoff struct {
	user *store.Message
	ag   *activeGen
}

// Enqueue adds an item to the chat's queue and returns the queue after the
// insert. It returns ErrNoGeneration when the chat's generation has already
// ended.
func (e *Engine) Enqueue(chatID string, item QueueItem) ([]QueueItem, error) {
	h := e.hubIfExists(chatID)
	if h == nil {
		return nil, ErrNoGeneration
	}
	item.ID = uuid.NewString()
	if item.Attachments == nil {
		item.Attachments = []store.AttachmentMeta{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !genActive(h) {
		return nil, ErrNoGeneration
	}
	h.queue = append(h.queue, item)
	h.publishQueue()
	return queueCopy(h.queue), nil
}

// Dequeue removes one queued item and drops the attachments it carried. False
// when that id is not queued.
func (e *Engine) Dequeue(chatID, itemID string) bool {
	h := e.hubIfExists(chatID)
	if h == nil {
		return false
	}
	h.mu.Lock()
	idx := slices.IndexFunc(h.queue, func(it QueueItem) bool { return it.ID == itemID })
	if idx < 0 {
		h.mu.Unlock()
		return false
	}
	item := h.queue[idx]
	h.queue = slices.Delete(h.queue, idx, idx+1)
	h.publishQueue()
	h.mu.Unlock()
	e.cleanQueueAttachments([]QueueItem{item})
	return true
}

// Queue returns the chat's queued messages in order; never nil.
func (e *Engine) Queue(chatID string) []QueueItem {
	h := e.hubIfExists(chatID)
	if h == nil {
		return []QueueItem{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return queueCopy(h.queue)
}

// cleanQueueAttachments drops the blobs of items that will never be sent.
// Every queued attachment is still unlinked, so an empty message id is what
// hits. Best-effort and detached from the generation ctx: a stop or a shutdown
// must not leave the blobs behind.
func (e *Engine) cleanQueueAttachments(items []QueueItem) {
	ctx := context.WithoutCancel(e.serverCtx)
	for _, it := range items {
		for _, a := range it.Attachments {
			if err := e.store.DeleteAttachment(ctx, a.ID, ""); err != nil {
				slog.Debug("engine: delete queued attachment", "attachment", a.ID, "error", err)
			}
		}
	}
}

func queueCopy(q []QueueItem) []QueueItem {
	out := make([]QueueItem, len(q))
	copy(out, q)
	return out
}

// mergeQueueContent joins a batch into one user message, skipping items
// without text (an attachment-only item still contributes its files).
func mergeQueueContent(batch []QueueItem) string {
	parts := make([]string, 0, len(batch))
	for _, it := range batch {
		if strings.TrimSpace(it.Content) == "" {
			continue
		}
		parts = append(parts, it.Content)
	}
	return strings.Join(parts, "\n\n")
}

// takeQueue removes every item of one kind, preserving the order of the rest,
// and publishes the new queue when it took something. Caller holds h.mu.
func (h *chatHub) takeQueue(kind string) []QueueItem {
	if len(h.queue) == 0 {
		return nil
	}
	batch := make([]QueueItem, 0, len(h.queue))
	rest := make([]QueueItem, 0, len(h.queue))
	for _, it := range h.queue {
		if it.Kind == kind {
			batch = append(batch, it)
			continue
		}
		rest = append(rest, it)
	}
	if len(batch) == 0 {
		return nil
	}
	h.queue = rest
	h.publishQueue()
	return batch
}

// takeSteer removes the queued steer items. Caller holds h.mu.
func (h *chatHub) takeSteer() []QueueItem {
	return h.takeQueue(QueueSteer)
}

// takeBatch removes the next batch to send: every steer item when any is
// queued, else every follow_up item. Caller holds h.mu.
func (h *chatHub) takeBatch() []QueueItem {
	if batch := h.takeSteer(); batch != nil {
		return batch
	}
	return h.takeQueue(QueueFollowUp)
}

// publishQueue tells subscribers the chat's full queue. It rides the
// generation stream so a reconnecting subscriber gets the current queue from
// the replay; with no generation there is nothing to attach it to. Caller holds
// h.mu.
func (h *chatHub) publishQueue() {
	ev := WireEvent{Type: "queue_updated", Queue: queueCopy(h.queue)}
	if h.gen == nil {
		h.publishChat(ev)
		return
	}
	h.publishGen(h.gen, ev)
}
