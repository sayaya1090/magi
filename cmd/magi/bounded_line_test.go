package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// The headless stream is a JSON fact per LINE, and nothing bounded a line.
//
// Measured 2026-08-18: a run at the model's own default reasoning depth emitted one
// `part.appended` of 142,410 bytes. The reader on the other end — asyncio's readline, which is what
// anything driving a container through a pipe tends to use — raised "Separator is not found, and
// chunk exceed the limit" and the whole trial died with it. The JSON was valid. It was one line too
// long to be read as a line.
func TestALongReasoningPartStaysOneReadableLine(t *testing.T) {
	huge := strings.Repeat("thinking about the metacircular evaluator. ", 4000) // ~168 KB
	d, err := json.Marshal(event.PartAppendedData{
		MessageID: "m_1", Role: session.RoleAssistant,
		Part: session.Part{Kind: session.PartReasoning, Text: huge},
	})
	if err != nil {
		t.Fatal(err)
	}
	e := event.Event{Type: event.TypePartAppended, Data: d}

	b, err := json.Marshal(boundedForLine(e))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxJSONLine {
		t.Errorf("the line is %d bytes; the bound is %d", len(b), maxJSONLine)
	}
	// Still one line — a clip that introduced a newline would split one fact into two.
	if strings.Contains(string(b), "\n") {
		t.Error("the clipped event carries a raw newline")
	}
	// Still the same fact, readable by the same consumer.
	var back event.Event
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("the clipped event is no longer valid JSON: %v", err)
	}
	var got event.PartAppendedData
	if err := json.Unmarshal(back.Data, &got); err != nil {
		t.Fatalf("the payload no longer parses: %v", err)
	}
	// The cut is in the text, not in a flag beside it: a consumer that shows the field would
	// otherwise present a truncation as the model's own words trailing off.
	if !strings.Contains(got.Part.Text, "cut so this stays one readable line") {
		t.Error("the cut is silent, so the reasoning reads as if it simply stopped")
	}
	if !strings.Contains(got.Part.Text, "the log has all of it") {
		t.Error("the note does not say where the rest is")
	}
}

// Everything that already fits crosses unchanged. A bound that rewrote ordinary events would put a
// second version of the log on the wire.
func TestAnEventThatFitsIsUntouched(t *testing.T) {
	d, _ := json.Marshal(event.PartAppendedData{
		MessageID: "m_1", Role: session.RoleAssistant,
		Part: session.Part{Kind: session.PartReasoning, Text: "short thought"},
	})
	e := event.Event{Type: event.TypePartAppended, Data: d}
	if got := boundedForLine(e); string(got.Data) != string(e.Data) {
		t.Error("an event well under the bound was rewritten")
	}
}

// Only reasoning is shortened. A tool result is capped where it is produced and a text part is the
// answer itself; mangling either to fit a line would be losing the thing the run is for.
func TestOnlyReasoningIsShortened(t *testing.T) {
	huge := strings.Repeat("x", maxJSONLine*2)
	for _, kind := range []session.PartKind{session.PartText, session.PartToolResult} {
		d, _ := json.Marshal(event.PartAppendedData{
			MessageID: "m_1", Role: session.RoleAssistant,
			Part: session.Part{Kind: kind, Text: huge},
		})
		e := event.Event{Type: event.TypePartAppended, Data: d}
		if got := boundedForLine(e); len(got.Data) != len(e.Data) {
			t.Errorf("a %s part was shortened; only reasoning may be", kind)
		}
	}
}

// Council members emit an unbounded reasoning stream in CouncilVerdictData.Thought — measured
// 133-151 KB on reasoning models, which blows past asyncio's 64 KiB StreamReader limit on
// `magi -p --output json`. Clip only Thought and leave every verdict field intact.
func TestALongCouncilVerdictThoughtStaysOneReadableLine(t *testing.T) {
	huge := strings.Repeat("checking the polymorph dihedral fit against TB3_Conf_Answers.csv. ", 2400) // ~153 KB
	want := event.CouncilVerdictData{
		Round:     1,
		Member:    "Melchior",
		Lens:      "correctness",
		Decision:  "continue",
		Rationale: "F-test p-value shows cos1 term is not significant",
		Feedback:  "Compare cos^2 against 2-term Fourier fit before finalizing",
		Cite:      "TB3_Conf_Answers.csv",
		Keep:      "CSV header and row order",
		Thought:   huge,
	}
	d, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	e := event.Event{Type: event.TypeCouncilVerdict, Data: d}

	b, err := json.Marshal(boundedForLine(e))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxJSONLine {
		t.Errorf("the line is %d bytes; the bound is %d", len(b), maxJSONLine)
	}
	if strings.Contains(string(b), "\n") {
		t.Error("the clipped event carries a raw newline")
	}
	var back event.Event
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("the clipped event is no longer valid JSON: %v", err)
	}
	var got event.CouncilVerdictData
	if err := json.Unmarshal(back.Data, &got); err != nil {
		t.Fatalf("the payload no longer parses: %v", err)
	}
	if got.Round != want.Round || got.Member != want.Member || got.Lens != want.Lens ||
		got.Decision != want.Decision || got.Rationale != want.Rationale ||
		got.Feedback != want.Feedback || got.Cite != want.Cite || got.Keep != want.Keep {
		t.Fatalf("verdict metadata was altered: got=%+v want=%+v", got, want)
	}
	if !strings.Contains(got.Thought, "cut so this stays one readable line") {
		t.Error("the cut is silent, so the council thought reads as if it simply stopped")
	}
	if !strings.Contains(got.Thought, "the log has all of it") {
		t.Error("the note does not say where the rest is")
	}
}

func TestAShortCouncilVerdictIsUntouched(t *testing.T) {
	d, _ := json.Marshal(event.CouncilVerdictData{
		Round: 1, Member: "Casper", Decision: "done", Thought: "short check",
	})
	e := event.Event{Type: event.TypeCouncilVerdict, Data: d}
	if got := boundedForLine(e); string(got.Data) != string(e.Data) {
		t.Error("a council verdict under the bound was rewritten")
	}
}

// Multi-byte UTF-8 and heavy JSON escaping (< -> \u003c is 6x) must still stay valid UTF-8 and
// within maxJSONLine rather than overflowing the wire bound after marshaling.
func TestClippedReasoningStaysValidUTF8AndUnderBoundEvenWithHeavyEscaping(t *testing.T) {
	// 2-byte prefix shifts 3-byte UTF-8 runes so byte offset maxJSONLine/2 (16384) lands mid-rune.
	midRuneUTF8 := "ab" + strings.Repeat("가", maxJSONLine)
	// '<' expands 6x as \u003c in encoding/json, so keeping maxJSONLine/2 raw bytes overflows 3x.
	heavyEscape := strings.Repeat("<", maxJSONLine)
	cases := []struct {
		name  string
		event event.Event
		text  func(json.RawMessage) string
	}{
		{
			name: "part.appended/mid-rune-utf8",
			event: func() event.Event {
				d, _ := json.Marshal(event.PartAppendedData{
					MessageID: "m_1", Role: session.RoleAssistant,
					Part: session.Part{Kind: session.PartReasoning, Text: midRuneUTF8},
				})
				return event.Event{Type: event.TypePartAppended, Data: d}
			}(),
			text: func(raw json.RawMessage) string {
				var d event.PartAppendedData
				_ = json.Unmarshal(raw, &d)
				return d.Part.Text
			},
		},
		{
			name: "part.appended/heavy-escape",
			event: func() event.Event {
				d, _ := json.Marshal(event.PartAppendedData{
					MessageID: "m_1", Role: session.RoleAssistant,
					Part: session.Part{Kind: session.PartReasoning, Text: heavyEscape},
				})
				return event.Event{Type: event.TypePartAppended, Data: d}
			}(),
			text: func(raw json.RawMessage) string {
				var d event.PartAppendedData
				_ = json.Unmarshal(raw, &d)
				return d.Part.Text
			},
		},
		{
			name: "council.verdict/mid-rune-utf8",
			event: func() event.Event {
				d, _ := json.Marshal(event.CouncilVerdictData{
					Round: 1, Member: "Melchior", Decision: "done", Thought: midRuneUTF8,
				})
				return event.Event{Type: event.TypeCouncilVerdict, Data: d}
			}(),
			text: func(raw json.RawMessage) string {
				var d event.CouncilVerdictData
				_ = json.Unmarshal(raw, &d)
				return d.Thought
			},
		},
		{
			name: "council.verdict/heavy-escape",
			event: func() event.Event {
				d, _ := json.Marshal(event.CouncilVerdictData{
					Round: 1, Member: "Melchior", Decision: "done", Thought: heavyEscape,
				})
				return event.Event{Type: event.TypeCouncilVerdict, Data: d}
			}(),
			text: func(raw json.RawMessage) string {
				var d event.CouncilVerdictData
				_ = json.Unmarshal(raw, &d)
				return d.Thought
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(boundedForLine(tc.event))
			if err != nil {
				t.Fatal(err)
			}
			if len(b) > maxJSONLine {
				t.Errorf("marshaled line is %d bytes; bound is %d", len(b), maxJSONLine)
			}
			var back event.Event
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatalf("invalid JSON: %v", err)
			}
			got := tc.text(back.Data)
			if !utf8.ValidString(got) {
				t.Error("clipped text is not valid UTF-8")
			}
			if strings.ContainsRune(got, utf8.RuneError) {
				t.Error("clipped text split a UTF-8 rune into replacement character")
			}
		})
	}
}
