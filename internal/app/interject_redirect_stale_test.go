package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestIsExplicitRedirectIntent(t *testing.T) {
	positive := []string{
		"이전 작업 집어치우고 X만 해",
		"아까 거 취소하고 Y만 구현해줘",
		"방향 바꿔서 Z 파일만 고쳐",
		"기존 요청은 그만두고 A만 해줘",
		"하던 거 버리고 테스트부터 돌려",
		"대기열 다 무시하고 지금 이것만 처리해",
		"drop the previous task and just do X",
		"Never mind, focus on Y instead",
		"scratch that, only fix the login bug",
		"cancel the queued request and work on Z",
		"abort what you were doing and write docs",
	}
	for _, tc := range positive {
		if !isExplicitRedirectIntent(tc) {
			t.Errorf("isExplicitRedirectIntent(%q) = false, want true", tc)
		}
	}

	negative := []string{
		"",
		"에러 처리 시 cancel 버튼도 추가해줘",
		"테스트에 skip 옵션도 같이 넣어줘",
		"응답에 타임스탬프 필드도 포함해",
		"also add unit tests for the new endpoint",
		"please format the output as JSON too",
		"make sure we handle context.Canceled cleanly",
		"이전 버전과의 호환성도 유지해줘",
	}
	for _, tc := range negative {
		if isExplicitRedirectIntent(tc) {
			t.Errorf("isExplicitRedirectIntent(%q) = true, want false", tc)
		}
	}
}

func TestApplyInterjectRoutePromotesExplicitRedirectAndDropsStaleQueue(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	a.enqueueInterject(ctx, sid, "m_stale", "B 문서도 같이 정리해줘")
	a.enqueueInterject(ctx, sid, "m_redir", "이전 작업 집어치우고 X만 해")
	a.enqueueInterject(ctx, sid, "m_after", "X 끝나면 결과 요약해줘")

	a.mu.Lock()
	st := a.stateLocked(sid)
	st.councilRejects = 2
	st.councilNoProgress = 2
	st.foldedInterject = []string{"m_old_folded"}
	a.mu.Unlock()

	mid, text := a.resolveRouteTargetForAction(sid, "append", "")
	if mid != "m_redir" {
		t.Fatalf("resolveRouteTargetForAction picked %q (%q), want m_redir", mid, text)
	}

	regrounded := false
	nt, changed := a.applyInterjectRoute(ctx, sid, "append", "A 작업 구현", mid, text, func() { regrounded = true })
	if !changed {
		t.Fatal("expected route change")
	}
	if !regrounded {
		t.Fatal("expected reground to run")
	}
	if nt != "이전 작업 집어치우고 X만 해" {
		t.Fatalf("turnTask = %q, want only redirected request", nt)
	}
	if got := a.turnTaskNow(sid); got != "이전 작업 집어치우고 X만 해" {
		t.Fatalf("turnTaskNow = %q, want only redirected request", got)
	}
	if strings.Contains(nt, "A 작업") || strings.Contains(nt, "B 문서") {
		t.Fatalf("redirected task must not retain prior or stale work: %q", nt)
	}

	a.mu.Lock()
	remaining := append([]pendingInterjection{}, st.pendingInterject...)
	rejects, noProg := st.councilRejects, st.councilNoProgress
	aside := st.asideNoteOnce
	foldedLen := len(st.foldedInterject)
	a.mu.Unlock()

	if len(remaining) != 1 || remaining[0].MsgID != "m_after" {
		t.Fatalf("remaining queue = %+v, want only m_after", remaining)
	}
	if rejects != 0 || noProg != 0 {
		t.Fatalf("council counters not reset: rejects=%d noProgress=%d", rejects, noProg)
	}
	if foldedLen != 0 {
		t.Fatalf("foldedInterject not cleared: len=%d", foldedLen)
	}
	if !strings.Contains(aside, "promoted it from append to redirect") {
		t.Fatalf("expected promotion runtime note in asideNoteOnce, got %q", aside)
	}

	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	ab := abandonedPromptIDs(evs)
	if !ab["m_stale"] {
		t.Fatalf("m_stale should be marked abandoned, got %v", ab)
	}
	if !ab["m_old_folded"] {
		t.Fatalf("m_old_folded should be marked abandoned, got %v", ab)
	}
	if ab["m_redir"] || ab["m_after"] {
		t.Fatalf("m_redir and m_after must not be abandoned, got %v", ab)
	}
}

func TestResolveRouteTargetForActionRedirectPicksNewestWhenIDUnset(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.enqueueInterject(ctx, sid, "m_old", "오래된 작업")
	a.enqueueInterject(ctx, sid, "m_new", "새 작업만 해줘")

	mid, _ := a.resolveRouteTargetForAction(sid, "redirect", "")
	if mid != "m_new" {
		t.Fatalf("redirect with empty idHint picked %q, want m_new", mid)
	}
	midAppend, _ := a.resolveRouteTargetForAction(sid, "append", "")
	if midAppend != "m_old" {
		t.Fatalf("normal append with empty idHint picked %q, want m_old", midAppend)
	}
	midExplicit, _ := a.resolveRouteTargetForAction(sid, "redirect", "m_old")
	if midExplicit != "m_old" {
		t.Fatalf("explicit idHint picked %q, want m_old", midExplicit)
	}
}

func TestCouncilAdviceUsesPendingSameStepRedirectAndFiltersAbandoned(t *testing.T) {
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var gotReq port.DeliberationRequest
	fc := &redirectRecordingCouncil{onDelib: func(r port.DeliberationRequest) {
		mu.Lock()
		gotReq = r
		mu.Unlock()
	}}
	a := closeAfter(t, New(store, completingLLM{}, builtin.Default(), bus.New(), nil, Config{Permission: "allow", Council: fc}))
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.appendPromptText(ctx, sid, event.Actor{Kind: event.ActorUser, ID: "tui"}, "원래 작업 A"); err != nil {
		t.Fatal(err)
	}
	if err := a.appendPromptText(ctx, sid, event.Actor{Kind: event.ActorUser, ID: "tui"}, "오래된 stale 작업 B"); err != nil {
		t.Fatal(err)
	}
	evs, _ := store.Read(ctx, sid, 0)
	var staleID string
	for _, e := range evs {
		if e.Type == event.TypePromptSubmitted {
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) == nil && strings.Contains(partsText(d.Parts), "stale") {
				staleID = d.MessageID
			}
		}
	}
	a.dropQueued(ctx, sid, staleID)

	a.setLiveTurnTask(sid, "원래 작업 A")
	a.enqueueInterject(ctx, sid, "m_redir", "이전 작업 집어치우고 X만 해")
	a.signalTurnControl(sid, func(tc *turnControl) {
		tc.route = "append"
		tc.routeID = "m_redir"
	})

	if _, err := a.councilAdvice(ctx, a.sessionInfo(ctx, sid), nil, 0, "", true); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	req := gotReq
	mu.Unlock()
	if req.Task != "이전 작업 집어치우고 X만 해" {
		t.Fatalf("council Task = %q, want redirected task", req.Task)
	}
	if strings.Contains(req.EvidencePrefix, "stale 작업 B") {
		t.Fatalf("abandoned stale prompt leaked into council EvidencePrefix: %q", req.EvidencePrefix)
	}
}

type redirectRecordingCouncil struct {
	onDelib func(port.DeliberationRequest)
}

func (c *redirectRecordingCouncil) Deliberate(_ context.Context, req port.DeliberationRequest) (council.Deliberation, error) {
	if c.onDelib != nil {
		c.onDelib(req)
	}
	return council.Deliberation{Round: 1, Decision: council.Done}, nil
}

func (c *redirectRecordingCouncil) Advise(context.Context, port.AdviceRequest) (string, error) {
	return "yes", nil
}

func TestPruneSupersededQueuedDropsOlderEntries(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	q := []pendingInterjection{
		{MsgID: "m1", Text: "stale 작업 1"},
		{MsgID: "m2", Text: "stale 작업 2"},
		{MsgID: "m3", Text: "이전 작업 집어치우고 X만 해"},
		{MsgID: "m4", Text: "X 검증 결과도 알려줘"},
	}
	got := a.pruneSupersededQueued(ctx, sid, q)
	if len(got) != 2 || got[0].MsgID != "m3" || got[1].MsgID != "m4" {
		t.Fatalf("pruneSupersededQueued = %+v, want [m3 m4]", got)
	}
	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	ab := abandonedPromptIDs(evs)
	if !ab["m1"] || !ab["m2"] || ab["m3"] || ab["m4"] {
		t.Fatalf("unexpected abandoned set: %v", ab)
	}
}

func TestReviewWaitingAtTurnStartExplicitRedirectReplacesTaskAndRetiresStale(t *testing.T) {
	llm := &startTriageLLM{
		decide: func(waiting string) string {
			return "append"
		},
		steps: [][]port.ProviderEvent{
			{
				{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{
					CallID: "c_ls",
					Name:   "list",
					Args:   json.RawMessage(`{"path":"."}`),
				}},
				{Type: port.ProviderFinish},
			},
			{
				{Type: port.ProviderText, Text: "X만 완료했습니다."},
				{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{
					CallID: "c_council",
					Name:   "council",
					Args:   json.RawMessage(`{"complete":true}`),
				}},
				{Type: port.ProviderFinish},
			},
			textStep("X만 완료했습니다."),
		},
	}
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := builtin.Default()
	builtin.RegisterOrchestration(reg, false)
	var mu sync.Mutex
	var tasks []string
	fc := &redirectRecordingCouncil{onDelib: func(r port.DeliberationRequest) {
		mu.Lock()
		tasks = append(tasks, r.Task)
		mu.Unlock()
	}}
	a := closeAfter(t, New(store, llm, reg, bus.New(), nil, Config{Permission: "allow", Council: fc}))
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	for _, txt := range []string{"오래된 stale 작업", "이전 작업 집어치우고 X만 해"} {
		if err := a.appendPromptText(ctx, sid, event.Actor{Kind: event.ActorUser, ID: "tui"}, txt); err != nil {
			t.Fatal(err)
		}
	}
	evs, _ := store.Read(ctx, sid, 0)
	var ids []string
	for _, e := range evs {
		if e.Type == event.TypePromptSubmitted {
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) == nil {
				ids = append(ids, d.MessageID)
			}
		}
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 seeded prompts, got %d", len(ids))
	}
	a.enqueueInterject(ctx, sid, ids[0], "오래된 stale 작업")
	a.enqueueInterject(ctx, sid, ids[1], "이전 작업 집어치우고 X만 해")
	a.markBoundarySeen(sid)

	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: sid, Actor: event.Actor{Kind: event.ActorUser, ID: "tui"}, Parts: []session.Part{{Kind: session.PartText, Text: "원래 작업 A"}}}); err != nil {
		t.Fatal(err)
	}
	waitRedirectSessionIdle(t, a, sid)

	evs, _ = store.Read(ctx, sid, 0)
	ab := abandonedPromptIDs(evs)
	if !ab[ids[0]] {
		t.Fatalf("stale leftover %q should have been abandoned, got %v", ids[0], ab)
	}
	mu.Lock()
	gotTasks := append([]string{}, tasks...)
	mu.Unlock()
	if len(gotTasks) == 0 {
		t.Fatal("expected council to be invoked")
	}
	for _, tk := range gotTasks {
		if tk != "이전 작업 집어치우고 X만 해" {
			t.Fatalf("council evaluated wrong task: %q", tk)
		}
	}
}

func TestEndToEndInterjectionRedirectPreventsStaleAppendInCouncil(t *testing.T) {
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := builtin.Default()
	builtin.RegisterOrchestration(reg, false)

	var mu sync.Mutex
	var councilTasks []string
	fc := &redirectRecordingCouncil{onDelib: func(r port.DeliberationRequest) {
		mu.Lock()
		councilTasks = append(councilTasks, r.Task)
		mu.Unlock()
	}}

	step1Started := make(chan struct{})
	steersSent := make(chan struct{})
	llm := &redirectE2ELLM{
		step1Started: step1Started,
		steersSent:   steersSent,
	}

	a := closeAfter(t, New(store, llm, reg, bus.New(), nil, Config{Permission: "allow", Council: fc}))
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: sid, Actor: event.Actor{Kind: event.ActorUser, ID: "tui"}, Parts: []session.Part{{Kind: session.PartText, Text: "원래 작업 A 구현해줘"}}}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-step1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("step 1 did not start")
	}

	if err := a.Steer(ctx, command.SubmitPrompt{SessionID: sid, Actor: event.Actor{Kind: event.ActorUser, ID: "tui"}, Parts: []session.Part{{Kind: session.PartText, Text: "stale 큐 작업 B도 처리해줘"}}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Steer(ctx, command.SubmitPrompt{SessionID: sid, Actor: event.Actor{Kind: event.ActorUser, ID: "tui"}, Parts: []session.Part{{Kind: session.PartText, Text: "이전 작업 집어치우고 X만 해"}}}); err != nil {
		t.Fatal(err)
	}
	close(steersSent)

	waitRedirectSessionIdle(t, a, sid)

	mu.Lock()
	gotTasks := append([]string{}, councilTasks...)
	mu.Unlock()
	if len(gotTasks) == 0 {
		t.Fatal("expected council deliberation")
	}
	for _, tk := range gotTasks {
		if tk != "이전 작업 집어치우고 X만 해" {
			t.Fatalf("council task = %q, want ONLY redirected task", tk)
		}
	}
	if a.hasPendingInterject(sid) {
		t.Fatal("expected no leftover pending interjections after redirect")
	}

	evs, err := store.Read(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	var staleID string
	for _, e := range evs {
		if e.Type == event.TypePromptSubmitted {
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) == nil {
				if strings.Contains(partsText(d.Parts), "stale 큐 작업 B") {
					if d.ResurfacedFrom != "" {
						t.Fatalf("stale task B was resurfaced after redirect: %+v", d)
					}
					staleID = d.MessageID
				}
			}
		}
	}
	if staleID == "" {
		t.Fatal("did not find stale task B prompt in store")
	}
	if !abandonedPromptIDs(evs)[staleID] {
		t.Fatalf("stale task B (%s) was not marked abandoned", staleID)
	}
}

type redirectE2ELLM struct {
	mu           sync.Mutex
	step         int
	step1Started chan struct{}
	steersSent   chan struct{}
}

func (l *redirectE2ELLM) StreamChat(_ context.Context, _ port.ChatRequest) (<-chan port.ProviderEvent, error) {
	l.mu.Lock()
	s := l.step
	l.step++
	l.mu.Unlock()

	send := func(evs []port.ProviderEvent) (<-chan port.ProviderEvent, error) {
		ch := make(chan port.ProviderEvent, 8)
		for _, e := range evs {
			ch <- e
		}
		close(ch)
		return ch, nil
	}

	switch s {
	case 0:
		close(l.step1Started)
		<-l.steersSent
		return send([]port.ProviderEvent{
			{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{
				CallID: "c_ls",
				Name:   "list",
				Args:   json.RawMessage(`{"path":"."}`),
			}},
			{Type: port.ProviderFinish},
		})
	case 1:
		return send([]port.ProviderEvent{
			{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{
				CallID: "c_route",
				Name:   "route_interjection",
				Args:   json.RawMessage(`{"action":"append","reason":"user wants X"}`),
			}},
			{Type: port.ProviderFinish},
		})
	case 2:
		return send([]port.ProviderEvent{
			{Type: port.ProviderText, Text: "X 작업만 완료했습니다."},
			{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{
				CallID: "c_council",
				Name:   "council",
				Args:   json.RawMessage(`{"complete":true}`),
			}},
			{Type: port.ProviderFinish},
		})
	default:
		return send(textStep("X 작업만 완료했습니다."))
	}
}

func waitRedirectSessionIdle(t *testing.T, a *App, sid session.SessionID) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		st, _ := a.stateIf(sid)
		idle := st == nil || (st.cancel == nil && len(st.pendingInterject) == 0)
		a.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("session run did not finish")
}
