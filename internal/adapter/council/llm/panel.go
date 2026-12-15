package llm

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/jsonx"
	"github.com/sayaya1090/magi/internal/port"
)

// The council asks ONE call for all three judgements instead of three calls for one each.
//
// The reason is measured, not aesthetic. Across four benchmark arms the council's cache ratio
// ranked exactly inversely with the number of member polls, with no exceptions: 24 polls gave
// 6.28, 30 gave 4.55, 39 gave 3.85, 42 gave 2.85. Each additional poll cost about one CLI scaffold
// (~46K written, ~48.5K measured) on assembled evidence and about a whole conversation (~79K) on
// context — because every member opens its own backend session and reads nothing from cache. The
// polls are the council's entire cost, and two of every three are re-sending the same evidence.
//
// What is given up is that the three judgements are no longer independent draws: one forward pass
// writes all of them, and a verdict written after another can lean on it. That is the property the
// council exists for, so the prompt spends its words defending it — and on the arm that decided
// this, the defence held: the members split within a single reply more often than they had in any
// split-call arm (four convenings of nine, against three, two, and none), one lens abstained rather
// than agree, and the round twice refused a done. The independence the split shape bought was
// largely notional anyway: at temperature 0 on the same evidence it had produced 18 identical
// verdicts out of 18.
//
// Everything downstream is unchanged — the same three council.Verdict values come out, with the
// same members, lenses and fields, so the tally, the rebuttal round, the events and the UI cannot
// tell the difference.

// panelSchema is one verdict per lens, in a named array. The per-verdict field order is the same
// as the single-member schema's and for the same reason: the walk is written before the decision
// it is supposed to support.
const panelSchema = `{"verdicts":[` +
	`{"member":"<name>","lens":"<lens>",` +
	`"checks":["<requirement> - SATISFIED|UNSATISFIED|BLOCKED - <verbatim fragment, or NO-EVIDENCE>", "..."],` +
	`"decision":"done|continue|abstain","rationale":"qualitative assessment: evidence, limitations and uncertainty; no numeric confidence or score",` +
	`"feedback":"the specific gap (only if continue)",` +
	`"needs_person":"only if continue AND the gap is something only the person can supply; otherwise empty",` +
	`"cite":"verbatim fragment of what you were shown, or NO-EVIDENCE"}` +
	`, ...one object for EACH lens listed above, in that order...]}`

const panelKeepField = `,"keep":"what's already correct through your lens — advisory, optional"`

// panelRoster names the lenses and their routes: the part that was per-request in the split shape
// and is now a list inside one request.
func panelRoster(members []council.Member, suiteWalk bool) string {
	var b strings.Builder
	b.WriteString("THE COUNCIL — you are writing the verdict of EACH of these, one after another:\n")
	for _, m := range members {
		fmt.Fprintf(&b, "\n• %s — lens %q: %s\n  ROUTE: %s\n", m.Name, m.Lens, lensOf(m),
			council.RouteWith(m.Lens, suiteWalk))
	}
	return b.String()
}

// panelIndependence is the whole cost of this shape, spent on defending against it.
//
// Three separate calls could not copy from each other because none of them could see the others.
// One call can, and the cheapest thing a model can do here is decide once and dress the decision
// three ways. So the instruction asks for the expensive thing explicitly and names the tell.
const panelIndependence = "These are THREE JUDGEMENTS, not one judgement written three times. Take them in " +
	"order, and finish each one — its own requirements walk, in its own route's order, its own citation — " +
	"before you begin the next. Do not let a verdict you have already written settle a later one: a lens " +
	"that walks the same requirements in the same order and cites the same fragment as an earlier lens has " +
	"not been applied, it has been echoed. Where two lenses do reach the same conclusion, they must reach it " +
	"from different evidence, and each must say which evidence. Disagreement between your own lenses is a " +
	"normal and useful outcome — record it rather than smoothing it away; a lens that cannot find grounds of " +
	"its own should abstain, not agree.\n\n"

// panelBody is the part of the panel prompt that is about the council rather than about the
// evidence: who is in it, that their judgements are three and not one, and that the round will be
// closed in a second message.
func panelBody(members []council.Member, suiteWalk bool) string {
	return panelRoster(members, suiteWalk) + "\n" + councilRouteCaveat + panelIndependence + panelSynthesis
}

// panelPromptFor renders the whole panel system prompt. Named so a test can read what is actually
// sent rather than re-assemble it and check its own assembly.
func panelPromptFor(members []council.Member, keep, suiteWalk bool) string {
	return panelBody(members, suiteWalk) + orientAssembled + fmt.Sprintf(councilCore, keepClauseFor(keep)) +
		fmt.Sprintf(councilGrounds, citeNoEvidence, panelSchemaFor(keep))
}

// panelSchemaFor is the reply shape, with the advisory keep field when it was asked for.
func panelSchemaFor(keep bool) string {
	if !keep {
		return panelSchema
	}
	return strings.Replace(panelSchema, `"cite":"verbatim fragment of what you were shown, or NO-EVIDENCE"}`,
		`"cite":"verbatim fragment of what you were shown, or NO-EVIDENCE"`+panelKeepField+`}`, 1)
}

// samePanelBackend reports whether one call can carry every member's judgement. It cannot when the
// members are pinned to different backends or models: that is a deliberate configuration — a weak
// model and a strong one judging the same work — and folding it into one request would silently
// answer with whichever backend the first member happened to name. Those councils keep the
// per-member shape and pay for it, which is the right trade when the whole point is that the
// members are not the same judge.
func samePanelBackend(members []council.Member) bool { return council.OnePanel(members) }

// panelSynthesis warns that the round is not over when the verdicts are.
const panelSynthesis = "When all three verdicts are written you will be asked one more question about them.\n\n"

// panelCloseAsk is the second call, and it has to be a DIFFERENT question over DIFFERENT material
// or it will only ratify.
//
// It also has to be asked NEUTRALLY, and the first three versions were not. They opened "now close
// the round" — and close is a finishing word. The clamp above means this call can only ever change
// an outcome in one direction, toward continue; framed as a closing, the one thing it is able to do
// is the one thing it has been nudged away from doing. Both answers are named here, and neither is
// presented as the point of asking.
//
// Two versions established that by failing. The first was handed the same system prompt and the same
// evidence — the agent's report included — and asked to conclude again from what it had just
// concluded from: eleven convenings, not one disagreement. The second took the report off the table
// and gave it a mechanical job, naming the deciding walk item: four convenings, still not one
// disagreement. Reframing a reader does not give it anything new to read.
//
// So it is given the one VIEW nobody else has. The three walks are written in sequence and no author
// sees the others; this call sees all three at once, which makes three defects visible that are
// invisible from inside any one of them — a contradiction between two readings of the same output, a
// requirement no walk covered at all, and a value accepted for its provenance that is wrong on its
// face. The third is the one the measurements kept pointing at: across every arm, the walks checked
// where a number came from and nobody ever asked whether the number could be right.
//
// That third faculty then failed on its first real test, and the two traps written into it are the
// two ways it failed. Handed a fit whose two parameters were both off by the same factor, the close
// called them "self-consistent" and passed — reading the very symptom of a common upstream error as
// evidence against one. And it accepted the agent's account of why the numbers looked wrong (that
// the axis was not literal), which had by then been repeated inside a lens's walk and so arrived
// wearing a lens's authority rather than the agent's. Both are named now, because the model found
// both on its own and will find them again.
const panelCloseAsk = "── ACROSS THE WALKS ──\n" +
	"The three walks are written. Each was written without sight of the other two; you are the first reader " +
	"to see them together, and that view is the whole reason there is a question left to ask.\n" +
	"The question is NOT whether to wrap this up. It is what the three walks, read against each other, " +
	"actually add up to — which may be that the task is finished, and may be that something in them is still " +
	"open. Both answers are ordinary. Neither is the outcome you are here to produce.\n" +
	"The agent's own report is above you and is NOT evidence here. It is the claim under examination; it had " +
	"whatever weight it deserves inside the walks. Do not re-read it to decide this — a summary that reads as " +
	"complete reads that way whether or not the work is. Judge on what the TOOLS RETURNED and on what the " +
	"three walks say.\n" +
	"Read the walks ACROSS each other and look for the three things only that view shows:\n" +
	"1. CONTRADICTION — two lenses reading the SAME evidence to opposite marks, one SATISFIED and one " +
	"UNSATISFIED. At least one of them is wrong, and a round cannot finish on a contradiction it has not " +
	"resolved: say which reading the tool output actually supports, and if you cannot, continue.\n" +
	"2. GAP — a requirement the TASK states that appears in NO walk. Three lenses can each cover a part and " +
	"together miss one, and no member can see this because no member sees the other walks. A requirement " +
	"nobody walked has not been judged, and it is not satisfied by their silence.\n" +
	"3. A VALUE THAT IS WRONG ON ITS FACE — an item marked SATISFIED because the right command ran and " +
	"produced a number, where the NUMBER ITSELF is not one the task's subject admits: a measured constant " +
	"far outside its known range, a count that cannot be that large, a duration that cannot be that short, " +
	"a converged fit whose parameters sit nowhere near the thing being fitted. A well-sourced wrong answer " +
	"is still wrong.\n" +
	"   The correctness lens is asked to check this, so here you are checking whether it DID. Read its walk: " +
	"if every item it wrote is about where a value came from — a real command, a real input, a matching " +
	"table entry — then it walked PROVENANCE and stopped, and the values themselves are still unexamined by " +
	"anyone. Its SATISFIED marks do not cover a question it did not ask.\n" +
	"   Two answers will be offered for why a suspect value is fine, and both are traps — including when a " +
	"lens has already written one of them into its walk. The first is CONSISTENCY: values derived from the " +
	"same input agree with each other whether that input was read correctly or not, so their agreement is not evidence of anything: if two of them are " +
	"off from what the subject admits by the SAME factor, that agreement is the SYMPTOM of one common " +
	"cause — a unit, a column, an index read as a coordinate — and the more exactly they agree the stronger " +
	"the case that a single thing upstream is wrong. Never write that a suspect value is fine because it is " +
	"self-consistent, or because a ratio between two suspect values comes out right.\n" +
	"   The second is the AGENT'S OWN EXPLANATION of why the number looks wrong — that the axis is not what " +
	"it appears to be, that the units are implicit, that the scale is arbitrary. That explanation is part of " +
	"the CLAIM under examination, not a resolution of it, and it does not stop being the agent's claim " +
	"because a lens repeated it in a walk. Accept it only where a TOOL RETURNED something showing it is " +
	"true; otherwise the item is unresolved and the round continues.\n" +
	"Then say what they add up to. Do not count votes:\n" +
	"- any UNSATISFIED item, or one settled only by NO-EVIDENCE where the task called for evidence, or a " +
	"contradiction, a gap, or an implausible value → continue, and name it;\n" +
	"- ONE lens finding such an item is enough even when the other two found nothing: two lenses not noticing " +
	"a defect is not evidence that there is none, and a requirement the task states is not carried or " +
	"cancelled by a show of hands;\n" +
	"- a lens asking for proof of something the TASK never required is not a defect and must not hold the " +
	"round — that is the churn the rules forbid;\n" +
	"- a BLOCKED item is re-checked here, not taken on trust: it stands only if a tool result in the record " +
	"shows the absence, the search covered the whole workspace and the obvious variants and alternatives, " +
	"the agent has no means left to produce or obtain the thing missing (a tool result shows the means " +
	"refused, or the run waits on another person), whatever the task asked for, the report says plainly it " +
	"was not done, and nothing was invented or overwritten to fill the gap. If any lens marked the same item " +
	"UNSATISFIED and named an avenue still untried, or you can name one yourself from what the tools " +
	"returned, the item is open → continue, and name that avenue;\n" +
	"- everything walked and each item either satisfied by tool results or BLOCKED under every condition " +
	"above, and nothing implausible → done. An honest \"this cannot be done here\", proven, is a finished " +
	"turn: another round cannot change the environment.\n" +
	"If the walks disagree and what the tools returned cannot say which is right, CONTINUE: one more turn " +
	"costs a turn, a wrong done costs the task.\n" +
	"Reply with ONLY this JSON object, no prose, no code fence:\n" +
	`{"rationale":"what decides it: the walk item and whose lens, or the contradiction/gap/implausible value",` +
	`"decision":"done|continue","feedback":"what must happen next (only if continue)",` +
	`"needs_person":"only if continue AND what is missing is something only the person can supply; otherwise empty"}`

// panelClose is the round's own conclusion, separate from its three verdicts.
type panelClose struct {
	Decision    council.Decision
	Rationale   string
	Feedback    string
	NeedsPerson string
}

// closeReply is the second call's answer. `rationale` leads and `decision` follows it, for the
// reason the walk leads the verdict: what is written first is what the rest is written to fit.
type closeReply struct {
	Rationale jsonx.Text `json:"rationale"`
	Decision  jsonx.Text `json:"decision"`
	Feedback  jsonx.Text `json:"feedback"`
	// NeedsPerson: see memberReply. The close follows the same rule as the members.
	NeedsPerson jsonx.Text `json:"needs_person"`
}

// closeOf reads the round's conclusion. An absent or unreadable one is NOT a done: it is nothing at
// all, and the tally then decides alone — the conclusion may only ever ADD a reason to continue.
func closeOf(text string) panelClose {
	for _, js := range jsonx.Objects(text) {
		var r closeReply
		// RECOGNISED, not merely present. decisionOf's default is `continue`, which is the safe
		// side for a member (an ambiguous vote must not finish) and the destructive side here:
		// the close is clamped so it can only ever turn a done into a continue, so an
		// unrecognised word ("complete", "finished", "pass") silently overturned a unanimous
		// done and handed the agent feedback saying nothing was wrong. An unreadable close is
		// what this function's own comment says it is — nothing at all.
		if !jsonx.Unmarshal(js, &r) {
			continue
		}
		dec, known := decisionWord(strings.TrimSpace(string(r.Decision)))
		if known {
			return panelClose{
				Decision:    dec,
				Rationale:   strings.TrimSpace(string(r.Rationale)),
				Feedback:    strings.TrimSpace(string(r.Feedback)),
				NeedsPerson: needsPersonOf(dec, string(r.NeedsPerson)),
			}
		}
	}
	return panelClose{}
}

// panelVerdict is one entry of the reply. Every field is a tolerant type for the same reason the
// single-member reply's are: a verdict that was cast must not be lost to the shape of a field.
type panelVerdict struct {
	Member    jsonx.Text `json:"member"`
	Lens      jsonx.Text `json:"lens"`
	Checks    jsonx.Text `json:"checks"`
	Decision  jsonx.Text `json:"decision"`
	Rationale jsonx.Text `json:"rationale"`
	Feedback  jsonx.Text `json:"feedback"`
	Keep      jsonx.Text `json:"keep"`
	Cite      jsonx.Text `json:"cite"`
	// NeedsPerson: see memberReply.
	NeedsPerson jsonx.Text `json:"needs_person"`
}

type panelReply struct {
	Verdicts []panelVerdict `json:"verdicts"`
}

// parsePanel pulls the verdicts out of a reply, tolerating the two shapes a model sends when it
// ignores the wrapper: a bare array, and the array under some other key.
//
// Both tolerances were dead for their whole life. jsonx.Objects returns only `{…}` spans, so a
// bare `[…]` reply arrived as its individual verdict objects — none of which carries a `verdicts`
// key — and the "bare array" branch was handed an object, which can never unmarshal into a slice.
// Since the schema shown to the model IS the wrapper, dropping it is the likeliest deviation
// there is, and the cost was the whole council: three abstains at once and a round resolved on no
// information.
func parsePanel(text string) ([]panelVerdict, bool) {
	for _, js := range jsonx.Objects(text) {
		var r panelReply
		if jsonx.Unmarshal(js, &r) && len(r.Verdicts) > 0 {
			return r.Verdicts, true
		}
		// The array under some other key ("council", "members", …): any key whose value reads as
		// verdicts will do — the wrapper's NAME was never the contract, its shape is.
		var loose map[string][]panelVerdict
		if jsonx.Unmarshal(js, &loose) {
			for _, vs := range loose {
				if len(vs) > 0 {
					return vs, true
				}
			}
		}
	}
	// A bare array is an ARRAY span, which the object extractor above cannot see at all.
	for _, js := range jsonx.BalancedArrays(text) {
		var bare []panelVerdict
		if jsonx.Unmarshal(js, &bare) && len(bare) > 0 {
			return bare, true
		}
	}
	// Nothing whole. Keep whatever arrived before the defect — with three verdicts in one reply the
	// alternative is not a worse council, it is NO council: every member abstains at once and the
	// quorum rule resolves the round to continue on no information at all.
	for _, js := range jsonx.Objects(text) {
		cut, ok := jsonx.SalvagePrefix(js)
		if !ok {
			continue
		}
		var r panelReply
		if jsonx.Unmarshal(cut, &r) && len(r.Verdicts) > 0 {
			fmt.Fprintf(os.Stderr, "magi: a council panel reply was cut off; kept %d verdict(s) from its prefix "+
				"(the last one is %q — fields after the defect are missing, so its grounds may be partial)\n",
				len(r.Verdicts), strings.TrimSpace(string(r.Verdicts[len(r.Verdicts)-1].Lens)))
			return r.Verdicts, true
		}
	}
	return nil, false
}

// panelUnanswered is the placeholder rationale a slot carries until somebody's verdict lands in
// it. One spelling, because two fallback passes and the deadline sweep all ask "has anybody
// landed here" by recognising it.
const panelUnanswered = "the council panel did not return a verdict for this lens"

// pollPanel runs the whole council in one call and returns one verdict per member, in member
// order. A member the reply did not speak for comes back as an abstain that says so, which the
// tally already knows how to handle — the round is never silently decided by a short reply.
func (c *Council) pollPanel(ctx context.Context, req port.DeliberationRequest, members []council.Member) ([]council.Verdict, panelClose) {
	out := make([]council.Verdict, len(members))
	for i, m := range members {
		out[i] = council.Verdict{Member: m.Name, Lens: m.Lens, Weight: m.Weight,
			Decision: council.Abstain, Silent: true,
			Rationale: panelUnanswered}
	}
	model := req.DefaultModel
	providerName := ""
	if len(members) > 0 {
		providerName = members[0].Provider
		if members[0].Model != "" {
			model = members[0].Model
		}
	}
	if model == "" {
		model = c.model
	}
	provider := c.resolve(providerName)
	if provider == nil {
		for i := range out {
			out[i].Rationale = "no council backend resolved"
		}
		return out, panelClose{}
	}

	// The judging instruction is the same text every other shape uses; only the roster and the
	// independence clause are added, and the identity line is replaced by the roster. Built by
	// panelPromptFor and nothing else, so the prompt the tests read is the one that is sent — this
	// line used to repeat the expression, and the tests were reading a copy of it.
	sys := panelPromptFor(members, req.Keep, req.SuiteWalk)
	user := evidence(req)
	sys = withLangNote(sys, req.Task)
	if req.EvidencePrefix != "" {
		user += "\n\n# Judging instructions\n" + sys
		sys = cacheSystem
	}

	// Shared panel reasoning is displayed once, explicitly labelled as shared. Keep each
	// call separate so a silent retry or closing call cannot erase the earlier reasoning.
	var thought string
	defer func() {
		if thought != "" && len(out) > 0 {
			out[0].Thought = "Council panel (shared reasoning, not this member's vote):\n" + thought
		}
	}()
	// lastCut is how the most recent stream ended, when magi ended it. The retry below consults it —
	// see worthRetrying (#182): a model that was running away runs away again.
	var lastCut error
	send := func(msgs []session.Message) (string, error) {
		started := time.Now()
		stream, err := provider.StreamChat(ctx, port.ChatRequest{
			Model: model, System: sys,
			Messages:    msgs,
			CachePrefix: req.EvidencePrefix,
			Params:      map[string]any{"temperature": 0.0},
		})
		if err != nil {
			return "", err
		}
		text, reasoning, cut := drain(stream, started)
		lastCut = cut // why THIS stream ended, for the retry decision below (worthRetrying)
		if cut != nil {
			cutOff("a council panel reply", text, reasoning, cut)
		}
		if next := thoughtText(reasoning); next != "" {
			if thought != "" {
				thought += "\n\n--- next panel call ---\n"
			}
			thought += next
		}
		return text, nil
	}
	msg := func(role session.Role, text string) session.Message {
		return session.Message{Role: role, Parts: []session.Part{{Kind: session.PartText, Text: text}}}
	}
	ask := func(u string) (string, error) { return send([]session.Message{msg(session.RoleUser, u)}) }

	raw, err := ask(user)
	if err != nil {
		for i := range out {
			out[i].Rationale = "council unavailable: " + err.Error()
		}
		return out, panelClose{}
	}
	vs, ok := parsePanel(raw)
	if !ok {
		noteUnparsed("the council panel's verdicts (every lens recorded as an abstain)", raw)
		first := raw
		if !worthRetrying(lastCut) {
			// Nothing to gain: magi ended that stream for a model running away, and the same evidence
			// to the same backend runs away again. This is the eight minutes #182 reported — the
			// retry's own deadline, spent on a call that could not succeed.
			noteNoRetry("the council panel", lastCut)
		} else if retry, rerr := ask(user + councilRetryReminderFor(raw, panelShapeAsk)); rerr == nil {
			raw = retry
			vs, ok = parsePanel(raw)
		} else {
			// A retry that never completed is a different fact from a reply that could not be
			// read, and the round's own wording only says the latter.
			fmt.Fprintf(os.Stderr, "magi: the council panel's retry call failed: %v\n", rerr)
		}
		if !ok {
			// A reply this cannot read as verdicts is still the model's ANSWER, and throwing it
			// away is not neutral: the round becomes three abstains with nothing to show, and a
			// caller that reads prose — the irreversible-command gate asks a plain yes/no and
			// decides on the text — is handed silence where a decision was in fact made.
			//
			// Observed (cobol-modernization, 2026-08-23): asked whether `rm -rf /tmp/t2` was
			// required, the reply walked all three of the question's conditions, proposed the safer
			// equivalent, and closed "no, it should not run in this form" — 1,154 bytes of exactly
			// what was asked for, discarded because it carried no JSON.
			//
			// It rides as the CLOSE's rationale, which is the field for "what this round concluded"
			// and is reported whether or not it moved anything. Decision stays empty on purpose:
			// unread verdicts must not become a vote, so the tally still decides alone.
			prose := strings.TrimSpace(raw)
			if prose == "" {
				prose = strings.TrimSpace(first)
			}
			// Nothing readable came back, so every lens below is about to be a silent abstain.
			// What the model was thinking is the only account of why — and on a reply that was
			// reasoning-only, it is the only thing that came back at all.
			return out, panelClose{Rationale: prose}
		}
	}
	// The round's own conclusion, asked as a second turn of the SAME exchange so the backend reads
	// the whole prefix from cache. A failure here is not an outcome: the tally still decides.
	var cl panelClose
	if closeRaw, cerr := send([]session.Message{
		msg(session.RoleUser, user), msg(session.RoleAssistant, raw), msg(session.RoleUser, panelCloseAsk),
	}); cerr == nil {
		if cl = closeOf(closeRaw); cl.Decision == "" {
			noteUnparsed("the council's closing decision (the tally decides alone)", closeRaw)
		}
	} else {
		fmt.Fprintf(os.Stderr, "magi: the council's closing call failed (%v); the tally decides alone\n", cerr)
	}
	// Match by name, then by lens, then by position: a model that renames a member has still cast
	// its votes, and losing the whole round over a label is the failure this is guarding against.
	used := make([]bool, len(vs))
	// unfilled says a slot still holds the placeholder — nobody's verdict has landed in it. The
	// lens pass used to ask "is it an abstain with a rationale", which a member who GENUINELY
	// abstained also answers, so a real abstain could be overwritten by an unrelated verdict that
	// happened to share the lens. One test, used by both fallback passes.
	unfilled := func(i int) bool {
		// Silent is the precise form of this question: set on every placeholder, cleared the
		// moment somebody's verdict lands. The sentence was spoofable — a member whose own
		// rationale opened with it had their vote overwritten by an unrelated one.
		return out[i].Silent
	}
	take := func(i int, j int) {
		v := vs[j]
		used[j] = true
		// Somebody spoke for this lens: the slot is no longer a verdict nobody gave. Left set,
		// every panel verdict shipped silent:true — breaking the contract that the mark rides
		// only beside an abstain nobody chose, and making three screens (TUI, web, IDE) draw a
		// spoken verdict as "no answer".
		out[i].Silent = false
		// A verdict that states no decision is not a vote. decisionOf's default would enter it as
		// a `continue` — a member who never judged, rendered on three screens as one who weighed
		// the work and rejected it, and under a unanimous rule enough to flip the round. The
		// single-member path already refuses exactly this (parseReply); the panel path counted
		// it. Not Silent either: somebody DID answer, they just did not decide.
		if dec, known := decisionWord(strings.TrimSpace(string(v.Decision))); known {
			out[i].Decision = dec
		} else {
			out[i].Decision = council.Abstain
		}
		out[i].Rationale = string(v.Rationale)
		out[i].Feedback = string(v.Feedback)
		out[i].Keep = string(v.Keep)
		out[i].NeedsPerson = needsPersonOf(out[i].Decision, string(v.NeedsPerson))
		out[i].Cite = strings.TrimSpace(string(v.Cite))
		if w := strings.TrimSpace(string(v.Checks)); w != "" {
			fmt.Fprintf(os.Stderr, "magi: council %s (%s) walked: %s\n", out[i].Member, out[i].Lens, clipWalk(w))
		} else {
			fmt.Fprintf(os.Stderr, "magi: council %s (%s) sent no requirements walk\n", out[i].Member, out[i].Lens)
		}
	}
	for i, m := range members {
		for j, v := range vs {
			if !used[j] && strings.EqualFold(strings.TrimSpace(string(v.Member)), m.Name) {
				take(i, j)
				break
			}
		}
	}
	for i, m := range members {
		if !unfilled(i) {
			continue
		}
		for j, v := range vs {
			if !used[j] && strings.EqualFold(strings.TrimSpace(string(v.Lens)), m.Lens) {
				take(i, j)
				break
			}
		}
	}
	filledLens := map[string]bool{}
	for i, m := range members {
		if !unfilled(i) {
			filledLens[strings.ToLower(strings.TrimSpace(m.Lens))] = true
		}
	}
	for i := range members {
		if !unfilled(i) {
			continue
		}
		for j := range vs {
			// Position is the last resort and its justification is RENAMING — "a model that
			// renames a member has still cast its votes". A leftover whose own lens names a slot
			// somebody already filled is not a rename, it is a duplicate reading, and crediting
			// it to the lens that never answered is the echo the prompt warns against, converted
			// into a vote.
			if lens := strings.ToLower(strings.TrimSpace(string(vs[j].Lens))); lens != "" && filledLens[lens] {
				continue
			}
			if !used[j] {
				take(i, j)
				break
			}
		}
	}
	return out, cl
}

// closeSaid is the closing call in the words the agent should read: the diagnosis first, then what
// it asks for. Both, when both exist — the rationale says what is wrong and the feedback says what
// to do about it, and a turn that is handed only the second one is being told to act without being
// told why, which is how an agent ends up addressing a complaint it had to guess at.
func closeSaid(cl panelClose) string {
	parts := make([]string, 0, 2)
	for _, s := range []string{cl.Rationale, cl.Feedback} {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(parts, s) {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}
