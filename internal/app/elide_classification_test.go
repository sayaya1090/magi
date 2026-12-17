package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/model"
	"github.com/sayaya1090/magi/internal/core/session"
)

func elideCallWithArgs(t *testing.T, msgID, callID, name, rawArgs string) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.PartAppendedData{
		MessageID: msgID,
		Role:      session.RoleAssistant,
		Part: session.Part{
			Kind: session.PartToolCall,
			ToolCall: &session.ToolCall{
				CallID: callID,
				Name:   name,
				Args:   json.RawMessage(rawArgs),
			},
		},
	})
	return event.Event{Type: event.TypePartAppended, Data: d}
}

func elideResultEvent(t *testing.T, callID, content string, isErr, mayHaveRun bool) event.Event {
	t.Helper()
	raw, _ := json.Marshal(content)
	d, _ := json.Marshal(event.PartAppendedData{
		MessageID: "m_" + callID,
		Role:      session.RoleTool,
		Part: session.Part{
			Kind: session.PartToolResult,
			ToolResult: &session.ToolResult{
				CallID:     callID,
				Content:    raw,
				IsError:    isErr,
				MayHaveRun: mayHaveRun,
			},
		},
	})
	return event.Event{Type: event.TypePartAppended, Data: d}
}

func elideSystemNote(t *testing.T, text string) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "sys_" + newID(),
		Parts:     []session.Part{{Kind: session.PartText, Text: text}},
	})
	return event.Event{
		Type:  event.TypePromptSubmitted,
		Actor: event.Actor{Kind: event.ActorSystem, ID: "loop"},
		Data:  d,
	}
}

func elideErrorEvent(t *testing.T, msg string) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.ErrorData{Message: msg, Code: "provider"})
	return event.Event{
		Type:  event.TypeError,
		Actor: event.Actor{Kind: event.ActorSystem, ID: "loop"},
		Data:  d,
	}
}

func elideAbandonedEvent(t *testing.T, promptID string) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.PromptAbandonedData{MsgID: promptID})
	return event.Event{
		Type:  event.TypePromptAbandoned,
		Actor: event.Actor{Kind: event.ActorSystem, ID: "loop"},
		Data:  d,
	}
}

func elideSystemTeardownFinish(t *testing.T) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.TurnFinishedData{})
	return event.Event{
		Type:  event.TypeTurnFinished,
		Actor: event.Actor{Kind: event.ActorSystem, ID: "loop"},
		Data:  d,
	}
}

func elideUnverifiedFinish(t *testing.T) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.TurnFinishedData{
		Usage:      event.Usage{In: 1000, Out: 50},
		Unverified: true,
		Reason:     "stopped before finishing",
	})
	return event.Event{
		Type:  event.TypeTurnFinished,
		Actor: event.Actor{Kind: event.ActorAgent, ID: "a"},
		Data:  d,
	}
}

func elideResolvedEvent(t *testing.T, callID, verdict string) event.Event {
	t.Helper()
	d, _ := json.Marshal(event.ToolResolvedData{CallID: callID, Verdict: verdict})
	return event.Event{
		Type:  event.TypeToolResolved,
		Actor: event.Actor{Kind: event.ActorUser, ID: "user"},
		Data:  d,
	}
}

func seedWithActors(t *testing.T, a *App, sid session.SessionID, evs ...event.Event) []event.Event {
	t.Helper()
	cd, _ := json.Marshal(event.SessionCreatedData{Agent: "a"})
	if err := a.appendFact(context.Background(), sid, event.TypeSessionCreated,
		event.Actor{Kind: event.ActorSystem, ID: "app"}, cd); err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		actor := e.Actor
		if actor.Kind == "" {
			if e.Type == event.TypePromptSubmitted {
				actor = event.Actor{Kind: event.ActorUser, ID: "user"}
			} else {
				actor = event.Actor{Kind: event.ActorAgent, ID: "a"}
			}
		}
		if err := a.appendFact(context.Background(), sid, e.Type, actor, e.Data); err != nil {
			t.Fatal(err)
		}
	}
	out, err := a.store.Read(context.Background(), sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func elidedCallIDs(evs []event.Event) map[string]bool {
	out := map[string]bool{}
	for _, ev := range evs {
		if ev.Type != event.TypeResultElided {
			continue
		}
		var d event.ResultElidedData
		if json.Unmarshal(ev.Data, &d) == nil && d.CallID != "" {
			out[d.CallID] = true
		}
	}
	return out
}

func TestElideRejectsWhitespaceAndPunctuationOnlyResponses(t *testing.T) {
	a, sid := elideApp(t)
	big := strings.Repeat("alpha_payload ", 350)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "inspect build"),
		elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/alpha"}`),
		elideResultEvent(t, "c1", big, false, false),
		elideText(t, "t1", "   \n\t  "),
		elideCallWithArgs(t, "a2", "c2", "bash", `{"command":"go test ./pkg/beta"}`),
		elideResultEvent(t, "c2", big, false, false),
		elideText(t, "t2", "..."),
		elideResultEvent(t, "c3", big, false, false), // newest — exempt
	)
	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
	if n != 0 || covered {
		t.Fatalf("whitespace/punctuation-only text must not mark results digested: n=%d covered=%v", n, covered)
	}
}

func TestElideTextlessToolCallSeparatesDeliveredFromEvidenced(t *testing.T) {
	a, sid := elideApp(t)
	big := strings.Repeat("build_log_entry ", 300)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "run checks"),
		// c1 is a non-read-only bash result followed only by a text-less tool call (plus whitespace).
		elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./internal/alpha"}`),
		elideResultEvent(t, "c1", "PASS internal/alpha/alpha_runner.go\n"+big, false, false),
		elideText(t, "a2", "   \n"),
		elideCallWithArgs(t, "a2", "c2", "read", `{"path":"internal/beta/beta.go"}`),
		elideResultEvent(t, "c2", big, false, false),
		elideCallWithArgs(t, "a3", "c3", "read", `{"path":"internal/gamma/gamma.go"}`),
		elideResultEvent(t, "c3", big, false, false),
		elideCallWithArgs(t, "a4", "c4", "read", `{"path":"internal/delta/delta.go"}`),
		elideResultEvent(t, "c4", big, false, false),
		elideCallWithArgs(t, "a5", "c5", "read", `{"path":"internal/eps/eps.go"}`),
		elideResultEvent(t, "c5", big, false, false),
		elideCallWithArgs(t, "a6", "c6", "read", `{"path":"internal/zeta/zeta.go"}`),
		elideResultEvent(t, "c6", big, false, false),
	)
	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
	if n != 1 || !covered {
		t.Fatalf("expected 1 old read-only look elided via tier 2, got n=%d covered=%v", n, covered)
	}
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)
	if elided["c1"] {
		t.Fatal("c1 (bash) followed only by whitespace + tool call must not be treated as evidenced")
	}
	if !elided["c2"] {
		t.Fatalf("c2 (oldest delivered read-only look) should be elided in tier 2; got %v", elided)
	}
	for _, id := range []string{"c3", "c4", "c5", "c6"} {
		if elided[id] {
			t.Errorf("%s should be protected (fresh looks + newest batch)", id)
		}
	}
}

func TestElideParallelBatchDistinguishesEvidencedAndRederivable(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" filler_line", 400)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "inspect alpha and beta"),
		// Parallel batch of two bash calls: only alpha is summarized in the follow-up text.
		elideCallWithArgs(t, "a1", "b_alpha", "bash", `{"command":"go test ./pkg/alpha"}`),
		elideCallWithArgs(t, "a1", "b_beta", "bash", `{"command":"go test ./pkg/beta"}`),
		elideResultEvent(t, "b_alpha", "AlphaWorker passed 12 cases\n"+pad, false, false),
		elideResultEvent(t, "b_beta", "BetaScheduler reported latency drift\n"+pad, false, false),
		elideText(t, "a2", "pkg/alpha의 AlphaWorker 테스트가 12건 모두 통과했습니다."),
		// Newest parallel batch: both results must be protected together.
		elideCallWithArgs(t, "a2", "last_1", "read", `{"path":"pkg/last_one.go"}`),
		elideCallWithArgs(t, "a2", "last_2", "read", `{"path":"pkg/last_two.go"}`),
		elideResultEvent(t, "last_1", pad, false, false),
		elideResultEvent(t, "last_2", pad, false, false),
	)

	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 5000)
	if n != 1 || covered {
		t.Fatalf("only b_alpha has preserved evidence (b_beta is unevidenced bash, last_1/last_2 are newest batch): n=%d covered=%v", n, covered)
	}
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)
	if !elided["b_alpha"] {
		t.Fatalf("b_alpha should be elided because follow-up text preserved its evidence; got %v", elided)
	}
	for _, id := range []string{"b_beta", "last_1", "last_2"} {
		if elided[id] {
			t.Errorf("%s must stay protected", id)
		}
	}
}

func TestElideParallelBatchBothEvidencedAndReadOnlyFallback(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" sample_data", 400)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "compare files"),
		// Older parallel batch: one read-only look (unevidenced) + one bash (evidenced).
		elideCallWithArgs(t, "a1", "r_old", "read", `{"path":"internal/old/config.toml"}`),
		elideCallWithArgs(t, "a1", "b_explained", "bash", `{"command":"go test ./internal/sync"}`),
		elideResultEvent(t, "r_old", "timeout = 30s\n"+pad, false, false),
		elideResultEvent(t, "b_explained", "SyncEngine passed\n"+pad, false, false),
		// Explains b_explained, omits r_old.
		elideText(t, "a2", "internal/sync의 SyncEngine 테스트가 통과했습니다."),
		// Three fresh read-only looks + newest result so r_old falls beyond keepFreshLooks.
		elideCallWithArgs(t, "a2", "r_f1", "read", `{"path":"internal/a.go"}`),
		elideResultEvent(t, "r_f1", pad, false, false),
		elideCallWithArgs(t, "a3", "r_f2", "read", `{"path":"internal/b.go"}`),
		elideResultEvent(t, "r_f2", pad, false, false),
		elideCallWithArgs(t, "a4", "r_f3", "read", `{"path":"internal/c.go"}`),
		elideResultEvent(t, "r_f3", pad, false, false),
		elideCallWithArgs(t, "a5", "r_last", "read", `{"path":"internal/d.go"}`),
		elideResultEvent(t, "r_last", pad, false, false),
	)

	// Target needs ~2 results: tier 1 takes b_explained (evidenced), tier 2 takes r_old (re-derivable read-only).
	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 2000)
	if n != 2 || !covered {
		t.Fatalf("expected b_explained (tier 1) + r_old (tier 2), got n=%d covered=%v", n, covered)
	}
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)
	if !elided["b_explained"] || !elided["r_old"] {
		t.Fatalf("expected both b_explained and r_old elided, got %v", elided)
	}
	for _, id := range []string{"r_f1", "r_f2", "r_f3", "r_last"} {
		if elided[id] {
			t.Errorf("fresh/newest read-only result %s must be spared", id)
		}
	}
}

func TestElideProtectsUnresolvedErrorsUntilResolved(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" trace_line", 400)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "run tests"),
		// Unresolved bash error — even when explained, stays protected.
		elideCallWithArgs(t, "a1", "err_unresolved", "bash", `{"command":"go test ./pkg/broken"}`),
		elideResultEvent(t, "err_unresolved", "FAIL TestBrokenAuth\n"+pad, true, false),
		elideText(t, "a2", "pkg/broken의 TestBrokenAuth가 실패했습니다."),
		// Unresolved read-only error — stays protected in tier 2 too.
		elideCallWithArgs(t, "a2", "read_err", "read", `{"path":"pkg/missing.go"}`),
		elideResultEvent(t, "read_err", "open pkg/missing.go: no such file\n"+pad, true, false),
		// Resolved bash error — later matching command succeeds.
		elideCallWithArgs(t, "a3", "err_resolved", "bash", `{"command":"go test ./pkg/fixed"}`),
		elideResultEvent(t, "err_resolved", "FAIL TestFixedCache\n"+pad, true, false),
		elideText(t, "a4", "pkg/fixed의 TestFixedCache 실패를 확인했습니다."),
		elideCallWithArgs(t, "a4", "ok_retry", "bash", `{"command":"go test ./pkg/fixed"}`),
		elideResultEvent(t, "ok_retry", "PASS TestFixedCache\n"+pad, false, false),
		elideText(t, "a5", "pkg/fixed의 TestFixedCache가 이제 통과했습니다."),
		// Uncertain MayHaveRun call resolved by human vs unresolved.
		elideCallWithArgs(t, "a5", "uncertain_open", "bash", `{"command":"./deploy-a.sh"}`),
		elideResultEvent(t, "uncertain_open", "cut mid-run deploy-a.sh\n"+pad, false, true),
		elideText(t, "a6", "deploy-a.sh 실행 여부가 불확실합니다."),
		elideCallWithArgs(t, "a6", "uncertain_done", "bash", `{"command":"./deploy-b.sh"}`),
		elideResultEvent(t, "uncertain_done", "cut mid-run deploy-b.sh\n"+pad, false, true),
		elideResolvedEvent(t, "uncertain_done", "ran"),
		elideText(t, "a7", "deploy-b.sh는 실행 완료로 확인됐습니다."),
		// Extra fresh reads + newest result so tier 2 would otherwise touch read_err.
		elideCallWithArgs(t, "a7", "r1", "read", `{"path":"p1.go"}`),
		elideResultEvent(t, "r1", pad, false, false),
		elideCallWithArgs(t, "a8", "r2", "read", `{"path":"p2.go"}`),
		elideResultEvent(t, "r2", pad, false, false),
		elideCallWithArgs(t, "a9", "r3", "read", `{"path":"p3.go"}`),
		elideResultEvent(t, "r3", pad, false, false),
		elideCallWithArgs(t, "a10", "newest", "read", `{"path":"p4.go"}`),
		elideResultEvent(t, "newest", pad, false, false),
	)

	n, _ := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 10000)
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)

	if n != 3 {
		t.Fatalf("expected err_resolved, ok_retry, and uncertain_done elided (3), got n=%d elided=%v", n, elided)
	}
	for _, want := range []string{"err_resolved", "ok_retry", "uncertain_done"} {
		if !elided[want] {
			t.Errorf("expected %s to be elided once resolved; elided=%v", want, elided)
		}
	}
	for _, keep := range []string{"err_unresolved", "read_err", "uncertain_open", "r1", "r2", "r3", "newest"} {
		if elided[keep] {
			t.Errorf("expected %s to remain protected; elided=%v", keep, elided)
		}
	}
}

func TestElideInvalidatesCutRetryAndCancelledResponses(t *testing.T) {
	pad := strings.Repeat(" log_payload", 400)

	t.Run("cut_stream_without_committed_retry_protects_result", func(t *testing.T) {
		a, sid := elideApp(t)
		evs := seedWithActors(t, a, sid,
			userPromptEvt(t, "u1", "check logs"),
			elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/net"}`),
			elideResultEvent(t, "c1", "NetDialer output\n"+pad, false, false),
			elideText(t, "a2", "NetDialer 결과를 보면..."),
			elideSystemNote(t, cutByLostStreamNote),
			// Next result appears without any committed follow-up for c1.
			elideResultEvent(t, "c2", pad, false, false),
		)
		n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
			event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
		if n != 0 || covered {
			t.Fatalf("cut partial text must not mark c1 committed/evidenced: n=%d covered=%v", n, covered)
		}
	})

	t.Run("cut_stream_followed_by_committed_retry_elides_result", func(t *testing.T) {
		a, sid := elideApp(t)
		evs := seedWithActors(t, a, sid,
			userPromptEvt(t, "u1", "check logs"),
			elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/net"}`),
			elideResultEvent(t, "c1", "NetDialer output\n"+pad, false, false),
			elideText(t, "a2", "NetDialer 결과를 보면..."),
			elideSystemNote(t, cutByOutputCapNote),
			elideText(t, "a3", "NetDialer 테스트가 모두 통과했습니다."),
			elideCallWithArgs(t, "a3", "c2", "bash", `{"command":"go test ./pkg/http"}`),
			elideResultEvent(t, "c2", pad, false, false),
		)
		n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
			event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
		if n != 1 || !covered {
			t.Fatalf("committed retry after cut should make c1 eligible: n=%d covered=%v", n, covered)
		}
	})

	t.Run("provider_error_and_cancellation_invalidate_partial_text", func(t *testing.T) {
		a, sid := elideApp(t)
		evs := seedWithActors(t, a, sid,
			userPromptEvt(t, "u1", "check alpha"),
			elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/alpha"}`),
			elideResultEvent(t, "c1", "AlphaEngine output\n"+pad, false, false),
			elideText(t, "a2", "AlphaEngine 결과를 정리하다가 중단"),
			elideErrorEvent(t, "502 bad gateway"),
			elideAbandonedEvent(t, "u1"),
			elideSystemTeardownFinish(t),
			// User starts a new unrelated prompt and assistant replies without citing AlphaEngine.
			userPromptEvt(t, "u2", "check unrelated beta"),
			elideText(t, "a3", "beta 쪽만 따로 살펴보겠습니다."),
			elideCallWithArgs(t, "a3", "c2", "bash", `{"command":"go test ./pkg/beta"}`),
			elideResultEvent(t, "c2", pad, false, false),
		)
		n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
			event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
		if n != 0 || covered {
			t.Fatalf("cancelled partial text + unrelated next-turn reply must not mark c1 evidenced: n=%d covered=%v", n, covered)
		}
	})

	t.Run("unverified_turn_finish_does_not_commit_open_response", func(t *testing.T) {
		a, sid := elideApp(t)
		evs := seedWithActors(t, a, sid,
			userPromptEvt(t, "u1", "check alpha"),
			elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/alpha"}`),
			elideResultEvent(t, "c1", "AlphaEngine output\n"+pad, false, false),
			elideText(t, "a2", "AlphaEngine 진행 중"),
			elideUnverifiedFinish(t),
			elideResultEvent(t, "c2", pad, false, false),
		)
		n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
			event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 900)
		if n != 0 || covered {
			t.Fatalf("unverified finish must not commit open response: n=%d covered=%v", n, covered)
		}
	})
}

func TestElideDoesNotEmitEventsWithinBudget(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" within_budget", 350)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "inspect"),
		elideCallWithArgs(t, "a1", "c1", "bash", `{"command":"go test ./pkg/alpha"}`),
		elideResultEvent(t, "c1", "AlphaCheck ok\n"+pad, false, false),
		elideText(t, "a2", "pkg/alpha의 AlphaCheck가 통과했습니다."),
		elideCallWithArgs(t, "a2", "c2", "read", `{"path":"pkg/beta.go"}`),
		elideResultEvent(t, "c2", pad, false, false),
	)

	n, covered := a.elideResultsToTarget(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), 0, 0)
	if n != 0 || !covered {
		t.Fatalf("overTokens=0 must not elide anything: n=%d covered=%v", n, covered)
	}

	// Also verify maybeCompact stays quiet when tokens are comfortably within budget.
	reg := model.NewRegistry()
	reg.Register(model.Info{ID: "m", ContextWindow: 100000, Tools: true})
	a.cfg.Models = reg
	a.cfg.CompactRatio = 0.8
	a.tools = builtin.NewRegistry()
	s := session.Session{ID: sid, Model: session.ModelRef{Model: "m"}}
	agent := AgentSpec{Name: "a"}
	if a.maybeCompact(context.Background(), s, agent, event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), "sys") {
		t.Fatal("maybeCompact should not compact or elide within budget")
	}
	after, _ := a.store.Read(context.Background(), sid, 0)
	if len(elidedCallIDs(after)) != 0 {
		t.Fatalf("within budget must append zero TypeResultElided events, got %v", elidedCallIDs(after))
	}
}

func TestElideParallelBatchBothResultsEvidencedInSingleReply(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" parallel_body", 400)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "inspect both services"),
		elideCallWithArgs(t, "a1", "svc_a", "bash", `{"command":"go test ./svc/auth"}`),
		elideCallWithArgs(t, "a1", "svc_b", "bash", `{"command":"go test ./svc/billing"}`),
		elideResultEvent(t, "svc_a", "AuthHandler passed\n"+pad, false, false),
		elideResultEvent(t, "svc_b", "BillingLedger passed\n"+pad, false, false),
		elideText(t, "a2", "svc/auth의 AuthHandler와 svc/billing의 BillingLedger가 모두 통과했습니다."),
		elideCallWithArgs(t, "a2", "newest", "read", `{"path":"README.md"}`),
		elideResultEvent(t, "newest", pad, false, false),
	)

	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 2000)
	if n != 2 || !covered {
		t.Fatalf("both parallel results were evidenced in the follow-up reply: n=%d covered=%v", n, covered)
	}
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)
	if !elided["svc_a"] || !elided["svc_b"] || elided["newest"] {
		t.Fatalf("expected svc_a and svc_b elided and newest spared, got %v", elided)
	}
}

func TestElideParallelBatchSharedOnlyAnchorsDoNotFalselyMatch(t *testing.T) {
	a, sid := elideApp(t)
	pad := strings.Repeat(" shared_line", 400)
	evs := seedWithActors(t, a, sid,
		userPromptEvt(t, "u1", "run checks on shared pkg"),
		// b_vet has a unique anchor (vet_marker); b_base shares all its anchors with b_vet.
		elideCallWithArgs(t, "a1", "b_base", "bash", `{"command":"go test ./pkg/shared"}`),
		elideCallWithArgs(t, "a1", "b_vet", "bash", `{"command":"go vet ./pkg/shared"}`),
		elideResultEvent(t, "b_base", "pkg/shared ok\n"+pad, false, false),
		elideResultEvent(t, "b_vet", "pkg/shared vet_marker ok\n"+pad, false, false),
		// Reply cites only the shared path + vet_marker, not anything unique to b_base.
		elideText(t, "a2", "pkg/shared에서 vet_marker를 확인했습니다."),
		elideCallWithArgs(t, "a2", "newest", "read", `{"path":"README.md"}`),
		elideResultEvent(t, "newest", pad, false, false),
	)

	n, covered := a.elideRecentResults(context.Background(), session.Session{ID: sid},
		event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, 5000)
	if n != 1 || covered {
		t.Fatalf("only b_vet has a unique matched anchor; b_base shares all anchors and must stay protected: n=%d covered=%v", n, covered)
	}
	evs, _ = a.store.Read(context.Background(), sid, 0)
	elided := elidedCallIDs(evs)
	if !elided["b_vet"] || elided["b_base"] || elided["newest"] {
		t.Fatalf("expected only b_vet elided, got %v", elided)
	}
}
