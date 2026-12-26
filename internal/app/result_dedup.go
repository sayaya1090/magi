package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sayaya1090/magi/internal/core/session"
)

const (
	dedupRefPrefix   = "[same result as earlier "
	dedupMinSavings  = 64
	elideStubPrefix  = "[tool result elided to keep the conversation inside the context window ("
	capTruncMarker   = "\n\n…[output truncated: showing "
	capOmitPrefix    = "[result omitted: "
	capOmitCapSuffix = "-byte result cap"
)

type toolResultDedupKey struct {
	toolName      string
	args          string
	isError       bool
	advisory      bool
	contentLen    int
	contentHash   [sha256.Size]byte
	contentSHA256 string
}

// dedupToolResults replaces repeated identical read-only tool results in msgs
// with a compact reference to the first visible occurrence in the same request.
//
// The event log and council always keep the full canonical result of every call;
// this transform operates strictly on a freshly reconstructed model-request view
// before result previews are rendered. If compaction, elision, or a checkpoint
// removes the earlier call from msgs, the later call becomes the first visible
// occurrence and keeps its full content.
func (a *App) dedupToolResults(msgs []session.Message) dedupStats {
	return dedupToolResultsWith(msgs, a.toolReadOnly)
}

type dedupStats struct {
	Candidates   int
	Deduplicated int
	SavedBytes   int
}

func dedupToolResultsWith(msgs []session.Message, readOnly func(string) bool) dedupStats {
	var stats dedupStats
	if readOnly == nil {
		return stats
	}
	type callInfo struct {
		name string
		args string
	}
	calls := map[string]callInfo{}
	seen := map[toolResultDedupKey]string{}

	for i := range msgs {
		m := &msgs[i]
		for j := range m.Parts {
			p := &m.Parts[j]
			if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant && c.Parent == "" {
				calls[c.CallID] = callInfo{
					name: c.Name,
					args: dedupCanonicalArgs(c.Args),
				}
				continue
			}
			r := p.ToolResult
			if r == nil || m.Role != session.RoleTool {
				continue
			}
			if r.Background || r.MayHaveRun || len(r.Images) > 0 || len(r.Content) == 0 {
				continue
			}
			info, ok := calls[r.CallID]
			if !ok || !readOnly(info.name) {
				continue
			}
			if !isFullComparableResult(r) {
				continue
			}
			stats.Candidates++
			key := toolResultDedupKey{
				toolName:      info.name,
				args:          info.args,
				isError:       r.IsError,
				advisory:      r.Advisory,
				contentLen:    len(r.Content),
				contentHash:   sha256.Sum256(r.Content),
				contentSHA256: r.ContentSHA256,
			}
			firstCallID, duplicate := seen[key]
			if !duplicate {
				seen[key] = r.CallID
				continue
			}
			if firstCallID == r.CallID {
				continue
			}
			ref := dedupReference(info.name, firstCallID, len(r.Content))
			if len(ref)+dedupMinSavings > len(r.Content) {
				continue
			}
			cp := *r
			cp.Content = ref
			cp.ContentSHA256 = ""
			p.ToolResult = &cp
			stats.Deduplicated++
			stats.SavedBytes += len(r.Content) - len(ref)
		}
	}
	return stats
}

func dedupCanonicalArgs(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}
	return canonicalArgs(trimmed)
}

// dedupReferencedCalls returns the set of earlier call IDs currently referenced
// by deduplicated tool results in msgs. Elision skips these anchor calls so
// removing an anchor cannot immediately re-expand a later duplicate for zero
// net savings.
func dedupReferencedCalls(msgs []session.Message) map[string]bool {
	var refs map[string]bool
	for _, m := range msgs {
		for _, p := range m.Parts {
			r := p.ToolResult
			if r == nil || len(r.Content) == 0 {
				continue
			}
			var text string
			if json.Unmarshal(r.Content, &text) != nil || !strings.HasPrefix(text, dedupRefPrefix) {
				continue
			}
			rest := strings.TrimPrefix(text, dedupRefPrefix)
			_, afterCall, ok := strings.Cut(rest, " call ")
			if !ok {
				continue
			}
			callID, _, ok := strings.Cut(afterCall, " (")
			if !ok || callID == "" {
				continue
			}
			if refs == nil {
				refs = map[string]bool{}
			}
			refs[callID] = true
		}
	}
	return refs
}

func dedupReference(toolName, firstCallID string, origBytes int) json.RawMessage {
	b, _ := json.Marshal(fmt.Sprintf(
		"%s%s call %s (%d bytes) — unchanged; refer to that result above]",
		dedupRefPrefix, toolName, firstCallID, origBytes,
	))
	return b
}

// isFullComparableResult reports whether r carries a complete, verifiable
// result suitable for exact equality comparison and as a visible reference target.
//
// Results that have already been elided, previewed, deduplicated (e.g. inside a
// checkpoint snapshot), or truncated without a full pre-cap SHA-256 digest are
// excluded so equality is never decided from a truncated prefix.
func isFullComparableResult(r *session.ToolResult) bool {
	var text string
	if json.Unmarshal(r.Content, &text) == nil {
		if strings.HasPrefix(text, elideStubPrefix) {
			return false
		}
		if strings.HasPrefix(text, dedupRefPrefix) {
			return false
		}
		if strings.HasPrefix(text, foldedStubPrefix) || strings.HasPrefix(text, "[JSON Preview:") {
			return false
		}
		if strings.Contains(text, "\n[Preview ") && strings.Contains(text, "recall_context topic ") {
			return false
		}
		if r.ContentSHA256 == "" {
			if isCappedToolResult(r.Content) || strings.Contains(text, capTruncMarker) {
				return false
			}
			if strings.HasPrefix(text, capOmitPrefix) && strings.Contains(text, capOmitCapSuffix) {
				return false
			}
		}
		return true
	}
	// Non-JSON raw bytes truncated by capToolResult without a full-content digest.
	if r.ContentSHA256 == "" && bytes.Contains(r.Content, []byte(capTruncMarker)) {
		return false
	}
	return true
}
