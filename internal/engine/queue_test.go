package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"chattoneko/internal/attach"
	"chattoneko/internal/mcphub"
	"chattoneko/internal/provider"
	"chattoneko/internal/store"
)

// turnGateProvider streams one text per StreamChat call and holds the round
// open until the test closes release, so a test can enqueue while a generation
// sits inside its final turn.
type turnGateProvider struct {
	texts   []string
	started chan struct{}
	release chan struct{}
	calls   int
}

func (g *turnGateProvider) StreamChat(_ context.Context, _ []provider.Message, _ []provider.Tool, _ provider.GenParams) (*provider.EventStream, error) {
	text := g.texts[g.calls]
	g.calls++
	es := provider.NewEventStream(16, nil)
	go func() {
		es.Publish(provider.StreamEvent{Kind: provider.EventTextDelta, Text: text})
		select {
		case g.started <- struct{}{}:
		default:
		}
		<-g.release
		es.Publish(provider.StreamEvent{Kind: provider.EventDone, Finish: "stop"})
		es.Finish(nil)
	}()
	return es, nil
}

func blockingEcho() *blockingTool {
	return &blockingTool{
		entry:    mcphub.Entry{Display: "echo", Description: "d", Server: "s", DefaultEnabled: true},
		started:  make(chan string, 1),
		released: make(chan struct{}),
	}
}

// plainAnswer is one provider round that ends without tool calls.
func plainAnswer(text string) []provider.StreamEvent {
	return []provider.StreamEvent{
		{Kind: provider.EventTextDelta, Text: text},
		{Kind: provider.EventDone, Finish: "stop"},
	}
}

// events drains a subscriber until the done event of the generation with id
// stopAfter (any generation when it is "").
func events(t *testing.T, ch <-chan WireEvent, stop func(WireEvent) bool) []WireEvent {
	t.Helper()
	var out []WireEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("subscriber channel closed; events so far: %+v", out)
			}
			out = append(out, ev)
			if stop(ev) {
				return out
			}
		case <-timeout:
			t.Fatalf("timeout waiting for events; got %+v", out)
		}
	}
}

func indexOfEvent(evs []WireEvent, match func(WireEvent) bool) int {
	return slices.IndexFunc(evs, match)
}

// A steer batch is injected at the turn boundary: the running provider turn is
// never cut short, the generation ends complete, and a new generation answers
// the merged user message in the same slot.
func TestSteerAtTurnBoundaryStartsNextGeneration(t *testing.T) {
	ctx := context.Background()
	prov := &scriptedProvider{scripts: [][]provider.StreamEvent{
		toolRound("call_1"),
		plainAnswer("b-answer"),
	}}
	tool := blockingEcho()
	eng, st, _ := testEngine(t, prov, tool)
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	att, err := st.CreateAttachment(ctx, chatID, "notes.txt", attach.KindText, "text/plain", 3, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}

	ch, unsub := eng.Subscribe(chatID, 0, "")
	defer unsub()

	amA, err := eng.startGeneration(ctx, chatID)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-tool.started
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueSteer, Content: "first"}); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}
	if _, err := eng.Enqueue(chatID, QueueItem{
		Kind: QueueSteer, Content: "second", Attachments: []store.AttachmentMeta{*att},
	}); err != nil {
		t.Fatalf("enqueue second: %v", err)
	}
	close(tool.released)

	// user, assistant A, tool result, merged steer, assistant B
	var msgs []*store.Message
	waitFor(t, "handoff generation complete", 5*time.Second, func() bool {
		var err error
		msgs, err = st.ListMessages(ctx, chatID)
		return err == nil && len(msgs) == 5 && msgs[4].Status == store.StatusComplete
	})
	if got := prov.callIndex; got != 2 {
		t.Fatalf("StreamChat calls = %d, want 2", got)
	}
	if msgs[1].ID != amA.ID || msgs[1].Status != store.StatusComplete || len(msgs[1].ToolCalls) != 1 {
		t.Fatalf("assistant A wrong: %+v", msgs[1])
	}
	merged := msgs[3]
	if merged.Role != store.RoleUser || merged.Content != "first\n\nsecond" {
		t.Fatalf("merged steer message = %+v", merged)
	}
	if len(merged.Attachments) != 1 || merged.Attachments[0].ID != att.ID {
		t.Fatalf("merged steer attachments = %+v", merged.Attachments)
	}
	if msgs[4].Content != "b-answer" {
		t.Fatalf("assistant B content = %q", msgs[4].Content)
	}

	// The provider saw the merged message as the last one of B's first request.
	req := prov.requests[1]
	last := req[len(req)-1]
	if last.Role != "user" || !strings.HasPrefix(last.Content, "first\n\nsecond") ||
		!strings.Contains(last.Content, att.ID) {
		t.Fatalf("B's request did not end on the merged steer message: %+v", last)
	}

	// Wire: A's done promises a continuation and B's start carries the merged
	// user message, immediately after it.
	evs := events(t, ch, func(ev WireEvent) bool {
		return ev.Type == "done" && ev.MessageID != amA.ID
	})
	doneA := indexOfEvent(evs, func(ev WireEvent) bool {
		return ev.Type == "done" && ev.MessageID == amA.ID
	})
	if doneA < 0 {
		t.Fatalf("A's done event missing: %+v", evs)
	}
	if !evs[doneA].Continues {
		t.Fatalf("A's done must set continues: %+v", evs[doneA])
	}
	next := evs[doneA+1]
	if next.Type != "generation_started" || next.MessageID == amA.ID || next.Message == nil {
		t.Fatalf("done{continues} not followed by the next generation_started: %+v", next)
	}
	if next.Message.Content != "first\n\nsecond" || len(next.Message.Attachments) != 1 {
		t.Fatalf("generation_started message = %+v", next.Message)
	}
	if last := evs[len(evs)-1]; last.Type != "done" || last.Continues {
		t.Fatalf("B's done must not continue: %+v", last)
	}
	var emptyQueueEvent bool
	for _, ev := range evs {
		if ev.Type == "queue_updated" && len(ev.Queue) == 0 && ev.Seq < evs[doneA].Seq {
			emptyQueueEvent = true
		}
	}
	if !emptyQueueEvent {
		t.Fatalf("taking the batch must publish the drained queue: %+v", evs)
	}
	if q := eng.Queue(chatID); len(q) != 0 {
		t.Fatalf("queue not empty after the handoff: %+v", q)
	}
}

// A follow_up waits for the response to end completely: the generation runs
// every tool turn first, and only then does its batch start a new generation.
func TestFollowUpWaitsForResponseEnd(t *testing.T) {
	ctx := context.Background()
	prov := &scriptedProvider{scripts: [][]provider.StreamEvent{
		toolRound("call_1"),
		plainAnswer("a-final"),
		plainAnswer("b-final"),
	}}
	tool := blockingEcho()
	eng, st, _ := testEngine(t, prov, tool)
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}

	amA, err := eng.startGeneration(ctx, chatID)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-tool.started
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueFollowUp, Content: "and then?"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	close(tool.released)

	var msgs []*store.Message
	waitFor(t, "follow-up generation complete", 5*time.Second, func() bool {
		var err error
		msgs, err = st.ListMessages(ctx, chatID)
		return err == nil && len(msgs) == 5 && msgs[4].Status == store.StatusComplete
	})
	// A ran both of its turns before the follow-up went out.
	if msgs[1].ID != amA.ID || msgs[1].Content != "a-final" || len(msgs[1].ToolCalls) != 1 {
		t.Fatalf("assistant A did not finish its tool loop first: %+v", msgs[1])
	}
	if msgs[3].Role != store.RoleUser || msgs[3].Content != "and then?" {
		t.Fatalf("follow-up message = %+v", msgs[3])
	}
	if msgs[4].Content != "b-final" {
		t.Fatalf("assistant B content = %q", msgs[4].Content)
	}
	if got := prov.callIndex; got != 3 {
		t.Fatalf("StreamChat calls = %d, want 3", got)
	}
}

// With both kinds queued when a generation ends on its final text turn, the
// steer batch goes first and the follow-ups stay queued for the generation
// after it.
func TestSteerBatchGoesBeforeQueuedFollowUps(t *testing.T) {
	ctx := context.Background()
	prov := &turnGateProvider{
		texts:   []string{"a-text", "b-text", "c-text"},
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	eng, st, _ := testEngine(t, prov, &fakeMCP{})
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	ch, unsub := eng.Subscribe(chatID, 0, "")
	defer unsub()

	if _, err := eng.startGeneration(ctx, chatID); err != nil {
		t.Fatalf("start: %v", err)
	}
	<-prov.started // A is inside its final turn, so no turn boundary will come
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueSteer, Content: "steer"}); err != nil {
		t.Fatalf("enqueue steer: %v", err)
	}
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueFollowUp, Content: "follow"}); err != nil {
		t.Fatalf("enqueue follow-up: %v", err)
	}
	close(prov.release)

	var msgs []*store.Message
	waitFor(t, "chain complete", 5*time.Second, func() bool {
		var err error
		msgs, err = st.ListMessages(ctx, chatID)
		return err == nil && len(msgs) == 6 && msgs[5].Status == store.StatusComplete
	})
	// user, A, steer user, B, follow-up user, C
	want := []string{"go", "a-text", "steer", "b-text", "follow", "c-text"}
	for i, m := range msgs {
		if m.Content != want[i] {
			t.Fatalf("history[%d] = %q, want %q (full: %+v)", i, m.Content, want[i], want)
		}
	}

	evs := events(t, ch, func(ev WireEvent) bool {
		return ev.Type == "done" && ev.MessageID == msgs[5].ID
	})
	var continues []bool
	for _, ev := range evs {
		if ev.Type == "done" {
			continues = append(continues, ev.Continues)
		}
	}
	if want := []bool{true, true, false}; !slices.Equal(continues, want) {
		t.Fatalf("done continues = %v, want %v", continues, want)
	}
	var startMessages []string
	for _, ev := range evs {
		if ev.Type == "generation_started" && ev.Message != nil {
			startMessages = append(startMessages, ev.Message.Content)
		}
	}
	if want := []string{"steer", "follow"}; !slices.Equal(startMessages, want) {
		t.Fatalf("generation_started messages = %v, want %v", startMessages, want)
	}
	if q := eng.Queue(chatID); len(q) != 0 {
		t.Fatalf("queue not empty at the end: %+v", q)
	}
}

// A stopped generation discards the whole queue: nothing was sent, so nothing
// may start afterwards.
func TestStopDiscardsQueue(t *testing.T) {
	ctx := context.Background()
	prov := &scriptedProvider{scripts: [][]provider.StreamEvent{
		toolRound("call_1"),
		plainAnswer("never"),
	}}
	tool := blockingEcho()
	eng, st, _ := testEngine(t, prov, tool)
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	att, err := st.CreateAttachment(ctx, chatID, "notes.txt", attach.KindText, "text/plain", 3, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	ch, unsub := eng.Subscribe(chatID, 0, "")
	defer unsub()

	amA, err := eng.startGeneration(ctx, chatID)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-tool.started
	if _, err := eng.Enqueue(chatID, QueueItem{
		Kind: QueueSteer, Content: "queued", Attachments: []store.AttachmentMeta{*att},
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if !eng.StopGeneration(chatID) {
		t.Fatal("stop: no active generation")
	}
	close(tool.released)

	waitFor(t, "generation stopped", 5*time.Second, func() bool {
		m, err := st.GetMessage(ctx, amA.ID)
		return err == nil && m.Status == store.StatusStopped
	})
	msgs, err := st.ListMessages(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("a discarded queue must not persist anything: %+v", msgs)
	}
	if q := eng.Queue(chatID); len(q) != 0 {
		t.Fatalf("queue survived a stop: %+v", q)
	}
	if _, err := st.GetAttachment(ctx, att.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("discarded attachment blob survived: %v", err)
	}

	evs := events(t, ch, func(ev WireEvent) bool {
		return ev.Type == "done"
	})
	var drained bool
	for _, ev := range evs {
		if ev.Type == "queue_updated" && len(ev.Queue) == 0 {
			drained = true
		}
		if ev.Type == "generation_started" && ev.Message != nil {
			t.Fatalf("a discarded queue must not start a generation: %+v", ev)
		}
	}
	if !drained {
		t.Fatalf("discard must publish an empty queue: %+v", evs)
	}
	if last := evs[len(evs)-1]; last.Continues {
		t.Fatalf("done must not continue after a stop: %+v", last)
	}
	if eng.HasActiveGeneration(chatID) {
		t.Fatal("a new generation started after the stop")
	}
}

// A failed generation discards the queue too.
func TestFailedGenerationDiscardsQueue(t *testing.T) {
	ctx := context.Background()
	prov := &scriptedProvider{scripts: [][]provider.StreamEvent{
		toolRound("call_1"),
		{
			{Kind: provider.EventTextDelta, Text: "partial answer"},
			{Kind: provider.EventDone, Finish: "length"},
		},
	}}
	tool := blockingEcho()
	eng, st, _ := testEngine(t, prov, tool)
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	ch, unsub := eng.Subscribe(chatID, 0, "")
	defer unsub()

	amA, err := eng.startGeneration(ctx, chatID)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-tool.started
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueFollowUp, Content: "queued"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	close(tool.released)

	waitFor(t, "generation failed", 5*time.Second, func() bool {
		m, err := st.GetMessage(ctx, amA.ID)
		return err == nil && m.Status == store.StatusFailed
	})
	msgs, err := st.ListMessages(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("a discarded queue must not persist anything: %+v", msgs)
	}
	if q := eng.Queue(chatID); len(q) != 0 {
		t.Fatalf("queue survived a failure: %+v", q)
	}
	evs := events(t, ch, func(ev WireEvent) bool {
		return ev.Type == "done"
	})
	if last := evs[len(evs)-1]; last.Continues {
		t.Fatalf("done must not continue after a failure: %+v", last)
	}
}

// Enqueue requires a running generation; dequeue drops exactly the named item.
func TestEnqueueDequeueQueue(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := testEngine(t, &blockingProvider{prefix: "x"}, &fakeMCP{})
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueSteer, Content: "early"}); !errors.Is(err, ErrNoGeneration) {
		t.Fatalf("enqueue on an idle chat = %v, want ErrNoGeneration", err)
	}

	if _, err := eng.startGeneration(ctx, chatID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := eng.Enqueue("nope", QueueItem{Kind: QueueSteer, Content: "x"}); !errors.Is(err, ErrNoGeneration) {
		t.Fatalf("enqueue on an unknown chat = %v, want ErrNoGeneration", err)
	}
	att, err := st.CreateAttachment(ctx, chatID, "notes.txt", attach.KindText, "text/plain", 3, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	queue, err := eng.Enqueue(chatID, QueueItem{
		Kind: QueueSteer, Content: "one", Attachments: []store.AttachmentMeta{*att},
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if len(queue) != 1 || queue[0].ID == "" || queue[0].Kind != QueueSteer || queue[0].Content != "one" {
		t.Fatalf("enqueue result = %+v", queue)
	}
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueFollowUp, Content: "two"}); err != nil {
		t.Fatalf("enqueue second: %v", err)
	}
	if q := eng.Queue(chatID); len(q) != 2 {
		t.Fatalf("queue = %+v", q)
	}

	if eng.Dequeue(chatID, "no-such-id") {
		t.Fatal("dequeue of an unknown id reported success")
	}
	if !eng.Dequeue(chatID, queue[0].ID) {
		t.Fatal("dequeue of a queued id failed")
	}
	q := eng.Queue(chatID)
	if len(q) != 1 || q[0].Content != "two" {
		t.Fatalf("queue after dequeue = %+v", q)
	}
	if _, err := st.GetAttachment(ctx, att.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("dequeued attachment blob survived: %v", err)
	}
	if eng.Dequeue(chatID, queue[0].ID) {
		t.Fatal("dequeue of an already removed id reported success")
	}

	if !eng.StopGeneration(chatID) {
		t.Fatal("stop: no active generation")
	}
	waitFor(t, "generation stopped", 5*time.Second, func() bool {
		return !eng.HasActiveGeneration(chatID)
	})
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueSteer, Content: "late"}); !errors.Is(err, ErrNoGeneration) {
		t.Fatalf("enqueue after the end = %v, want ErrNoGeneration", err)
	}
}

// A history rewrite takes the slot, so the queue of the generation it stops is
// discarded with it.
func TestCancelAndClaimDiscardsQueue(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := testEngine(t, &blockingProvider{prefix: "x"}, &fakeMCP{})
	chatID := newTestChat(t, st)
	if _, err := st.CreateMessage(ctx, store.NewMessageParams{
		ChatID: chatID, Role: store.RoleUser, Status: store.StatusComplete, Content: "go",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.startGeneration(ctx, chatID); err != nil {
		t.Fatalf("start: %v", err)
	}
	ch, unsub := eng.Subscribe(chatID, 0, "")
	defer unsub()
	if _, err := eng.Enqueue(chatID, QueueItem{Kind: QueueSteer, Content: "queued"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if err := eng.CancelAndClaim(chatID); err != nil {
		t.Fatalf("cancel and claim: %v", err)
	}
	defer eng.ReleaseClaim(chatID)
	if q := eng.Queue(chatID); len(q) != 0 {
		t.Fatalf("queue survived a history rewrite: %+v", q)
	}
	evs := events(t, ch, func(ev WireEvent) bool {
		return ev.Type == "queue_updated" && len(ev.Queue) == 0
	})
	if len(evs) == 0 {
		t.Fatal("no queue_updated published")
	}
}

func TestMergeQueueContent(t *testing.T) {
	tests := []struct {
		name  string
		batch []QueueItem
		want  string
	}{
		{name: "empty batch", batch: nil, want: ""},
		{name: "one item", batch: []QueueItem{{Content: "a"}}, want: "a"},
		{
			name:  "paragraph break between items",
			batch: []QueueItem{{Content: "first"}, {Content: "second"}},
			want:  "first\n\nsecond",
		},
		{
			name:  "blank items are skipped",
			batch: []QueueItem{{Content: "first"}, {Content: "  \n "}, {Content: "second"}},
			want:  "first\n\nsecond",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mergeQueueContent(tt.batch); got != tt.want {
				t.Fatalf("mergeQueueContent = %q, want %q", got, tt.want)
			}
		})
	}
}
