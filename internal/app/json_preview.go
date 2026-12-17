package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	jsonPreviewBudget        = 3072
	jsonPreviewMaxDepth      = 4
	jsonPreviewMaxArrayTop   = 3
	jsonPreviewMaxArrayDeep  = 2
	jsonPreviewMaxObjectKeys = 24
	jsonPreviewScalarCap     = 240
	jsonPreviewStringHead    = 160
	jsonPreviewInlineMaxSize = 160
	jsonPreviewFooterLimit   = 12
)

type jsonKind uint8

const (
	jsonValNull jsonKind = iota
	jsonValBool
	jsonValNumber
	jsonValString
	jsonValArray
	jsonValObject
)

type jsonField struct {
	key string
	val jsonNode
}

type jsonNode struct {
	kind    jsonKind
	boolVal bool
	numVal  json.Number
	strVal  string
	elems   []jsonNode
	fields  []jsonField
	rawSize int
}

func (n jsonNode) isCompactScalar() bool {
	switch n.kind {
	case jsonValNull, jsonValBool, jsonValNumber:
		return true
	case jsonValString:
		return len(n.strVal) <= jsonPreviewScalarCap
	default:
		return false
	}
}

func (n jsonNode) isCompactComposite() bool {
	if n.rawSize > jsonPreviewInlineMaxSize {
		return false
	}
	switch n.kind {
	case jsonValArray:
		for _, el := range n.elems {
			if !el.isCompactScalar() {
				return false
			}
		}
		return true
	case jsonValObject:
		for _, f := range n.fields {
			if !f.val.isCompactScalar() {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func appendEncodedJSONString(buf *bytes.Buffer, s string) {
	// Encode without escaping <, >, & so diffs, URLs, and HTML stay legible.
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		buf.WriteString(strconv.Quote(s))
		return
	}
	b := tmp.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	buf.Write(b)
}

func encodedJSONStringSize(s string) int {
	var buf bytes.Buffer
	appendEncodedJSONString(&buf, s)
	return buf.Len()
}

func (n jsonNode) marshalJSON(buf *bytes.Buffer) {
	switch n.kind {
	case jsonValNull:
		buf.WriteString("null")
	case jsonValBool:
		if n.boolVal {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case jsonValNumber:
		buf.WriteString(string(n.numVal))
	case jsonValString:
		appendEncodedJSONString(buf, n.strVal)
	case jsonValArray:
		buf.WriteByte('[')
		for i, el := range n.elems {
			if i > 0 {
				buf.WriteByte(',')
			}
			el.marshalJSON(buf)
		}
		buf.WriteByte(']')
	case jsonValObject:
		buf.WriteByte('{')
		for i, f := range n.fields {
			if i > 0 {
				buf.WriteByte(',')
			}
			appendEncodedJSONString(buf, f.key)
			buf.WriteByte(':')
			f.val.marshalJSON(buf)
		}
		buf.WriteByte('}')
	}
}

func parseJSONDocument(data []byte) (jsonNode, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	node, err := parseJSONValue(dec)
	if err != nil {
		return jsonNode{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return jsonNode{}, fmt.Errorf("unexpected trailing token")
	}
	return node, nil
}

func parseJSONValue(dec *json.Decoder) (jsonNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return jsonNode{}, err
	}
	return parseJSONFromToken(dec, tok)
}

func parseJSONFromToken(dec *json.Decoder, tok json.Token) (jsonNode, error) {
	switch v := tok.(type) {
	case nil:
		return jsonNode{kind: jsonValNull, rawSize: 4}, nil
	case bool:
		sz := 5
		if v {
			sz = 4
		}
		return jsonNode{kind: jsonValBool, boolVal: v, rawSize: sz}, nil
	case json.Number:
		return jsonNode{kind: jsonValNumber, numVal: v, rawSize: len(v)}, nil
	case string:
		return jsonNode{kind: jsonValString, strVal: v, rawSize: encodedJSONStringSize(v)}, nil
	case json.Delim:
		switch v {
		case '[':
			var elems []jsonNode
			size := 2
			for dec.More() {
				el, err := parseJSONValue(dec)
				if err != nil {
					return jsonNode{}, err
				}
				if len(elems) > 0 {
					size++
				}
				size += el.rawSize
				elems = append(elems, el)
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim(']') {
				return jsonNode{}, fmt.Errorf("expected ]")
			}
			return jsonNode{kind: jsonValArray, elems: elems, rawSize: size}, nil
		case '{':
			var fields []jsonField
			size := 2
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return jsonNode{}, err
				}
				key, ok := kTok.(string)
				if !ok {
					return jsonNode{}, fmt.Errorf("expected object key")
				}
				val, err := parseJSONValue(dec)
				if err != nil {
					return jsonNode{}, err
				}
				if len(fields) > 0 {
					size++
				}
				size += encodedJSONStringSize(key) + 1 + val.rawSize
				fields = append(fields, jsonField{key: key, val: val})
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim('}') {
				return jsonNode{}, fmt.Errorf("expected }")
			}
			return jsonNode{kind: jsonValObject, fields: fields, rawSize: size}, nil
		default:
			return jsonNode{}, fmt.Errorf("unexpected delimiter %v", v)
		}
	default:
		return jsonNode{}, fmt.Errorf("unexpected token %T", tok)
	}
}

// extractMCPJSON unwraps either structured JSON (object/array) or a JSON string
// whose decoded text is a valid JSON object/array. Pre-storage truncated results
// (capToolResult) are always rejected so we never emit an unrecoverable recall link.
func extractMCPJSON(raw json.RawMessage) ([]byte, bool) {
	if len(raw) <= previewThreshold || isCappedToolResult(raw) {
		return nil, false
	}
	var wrapped string
	if json.Unmarshal(raw, &wrapped) == nil {
		trimmed := strings.TrimSpace(wrapped)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return nil, false
		}
		doc := []byte(trimmed)
		if !json.Valid(doc) {
			return nil, false
		}
		return doc, true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	if !json.Valid(trimmed) {
		return nil, false
	}
	return trimmed, true
}

func escapeJSONPointerToken(tok string) string {
	tok = strings.ReplaceAll(tok, "~", "~0")
	return strings.ReplaceAll(tok, "/", "~1")
}

func unescapeJSONPointerToken(tok string) string {
	tok = strings.ReplaceAll(tok, "~1", "/")
	return strings.ReplaceAll(tok, "~0", "~")
}

func childPointer(parent, token string) string {
	return parent + "/" + escapeJSONPointerToken(token)
}

func displayPointer(ptr string) string {
	if ptr == "" {
		return "root"
	}
	return "#" + ptr
}

type omittedEntry struct {
	ptr     string
	summary string
}

type jsonPreviewBuilder struct {
	topic   string
	budget  int
	omitted []omittedEntry
}

func (b *jsonPreviewBuilder) addOmitted(ptr, summary string) {
	b.omitted = append(b.omitted, omittedEntry{ptr: ptr, summary: summary})
}

func previewJSON(doc []byte, topic string) string {
	root, err := parseJSONDocument(doc)
	if err != nil || (root.kind != jsonValObject && root.kind != jsonValArray) {
		return ""
	}
	b := &jsonPreviewBuilder{
		topic:  topic,
		budget: jsonPreviewBudget,
	}
	previewNode := b.build(root, "", 0, b.budget)
	if len(b.omitted) == 0 {
		return ""
	}
	var rendered bytes.Buffer
	writeIndentedJSON(&rendered, previewNode, 0)

	var out strings.Builder
	fmt.Fprintf(&out,
		"[JSON Preview: %d bytes (structure preserved). recall_context topic %q for full JSON, or append \"#/path\" (RFC 6901 JSON Pointer; array slice \"#/items/3:10\").]\n",
		len(doc), topic)
	out.Write(rendered.Bytes())
	out.WriteByte('\n')
	fmt.Fprintf(&out, "[Omitted paths (%d): ", len(b.omitted))
	shown := min(len(b.omitted), jsonPreviewFooterLimit)
	for i := 0; i < shown; i++ {
		if i > 0 {
			out.WriteString(", ")
		}
		entry := b.omitted[i]
		fmt.Fprintf(&out, "%s (%s)", displayPointer(entry.ptr), entry.summary)
	}
	if len(b.omitted) > shown {
		fmt.Fprintf(&out, ", +%d more", len(b.omitted)-shown)
	}
	out.WriteString("]")
	return out.String()
}

func (b *jsonPreviewBuilder) build(n jsonNode, ptr string, depth, limit int) jsonNode {
	switch n.kind {
	case jsonValNull, jsonValBool, jsonValNumber:
		b.budget -= n.rawSize
		return n
	case jsonValString:
		if len(n.strVal) <= jsonPreviewScalarCap && n.rawSize <= limit {
			b.budget -= n.rawSize
			return n
		}
		headLimit := jsonPreviewStringHead
		if limit > 0 && limit/2 < headLimit {
			headLimit = max(48, limit/2)
		}
		head := truncateContextBytes(n.strVal, headLimit)
		lines := lineCount(n.strVal)
		var desc string
		if lines > 1 {
			desc = fmt.Sprintf("string, %dB, %d lines", len(n.strVal), lines)
		} else {
			desc = fmt.Sprintf("string, %dB", len(n.strVal))
		}
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("%s… [omitted %s; %s]", head, desc, displayPointer(ptr))
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		return jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}
	case jsonValArray:
		return b.buildArray(n, ptr, depth, limit)
	case jsonValObject:
		return b.buildObject(n, ptr, depth, limit)
	default:
		return n
	}
}

func (b *jsonPreviewBuilder) buildArray(n jsonNode, ptr string, depth, limit int) jsonNode {
	if len(n.elems) == 0 {
		b.budget -= 2
		return n
	}
	if depth >= jsonPreviewMaxDepth {
		if n.isCompactComposite() && n.rawSize <= limit && n.rawSize <= b.budget {
			b.budget -= n.rawSize
			return n
		}
		desc := fmt.Sprintf("array, %d items, %dB", len(n.elems), n.rawSize)
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("[… %s; %s]", desc, displayPointer(ptr))
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		return jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}
	}
	if limit < 80 || b.budget < 80 {
		desc := fmt.Sprintf("array, %d items, %dB", len(n.elems), n.rawSize)
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("[… %s; %s]", desc, displayPointer(ptr))
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		return jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}
	}
	maxItems := jsonPreviewMaxArrayTop
	if depth >= 2 {
		maxItems = jsonPreviewMaxArrayDeep
	}
	maxItems = min(maxItems, len(n.elems))

	var kept []jsonNode
	spent := 2
	for i := 0; i < maxItems; i++ {
		rem := min(limit-spent, b.budget)
		if i > 0 && rem < 96 {
			break
		}
		perItem := rem
		if left := maxItems - i; left > 1 && perItem > 180 {
			perItem = max(160, rem/left)
		}
		before := b.budget
		el := b.build(n.elems[i], ptr+"/"+strconv.Itoa(i), depth+1, perItem)
		delta := before - b.budget
		if delta <= 0 {
			delta = el.rawSize
		}
		spent += delta + 1
		kept = append(kept, el)
	}
	if len(kept) < len(n.elems) {
		missing := len(n.elems) - len(kept)
		desc := fmt.Sprintf("array, %d/%d shown, %d omitted", len(kept), len(n.elems), missing)
		b.addOmitted(ptr, desc)
		var hint string
		if ptr == "" {
			hint = fmt.Sprintf("full topic or #/%d:%d", len(kept), len(n.elems))
		} else {
			hint = fmt.Sprintf("#%s or #%s/%d:%d", ptr, ptr, len(kept), len(n.elems))
		}
		stub := fmt.Sprintf("... (%d more of %d items omitted; %s)", missing, len(n.elems), hint)
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		kept = append(kept, jsonNode{kind: jsonValString, strVal: stub, rawSize: cost})
	}
	b.budget -= 2
	return jsonNode{kind: jsonValArray, elems: kept, rawSize: spent}
}

func (b *jsonPreviewBuilder) buildObject(n jsonNode, ptr string, depth, limit int) jsonNode {
	if len(n.fields) == 0 {
		b.budget -= 2
		return n
	}
	if depth >= jsonPreviewMaxDepth {
		if n.isCompactComposite() && n.rawSize <= limit && n.rawSize <= b.budget {
			b.budget -= n.rawSize
			return n
		}
		desc := fmt.Sprintf("object, %d keys, %dB", len(n.fields), n.rawSize)
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("{… %s; %s}", desc, displayPointer(ptr))
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		return jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}
	}
	if limit < 80 || b.budget < 80 {
		desc := fmt.Sprintf("object, %d keys, %dB", len(n.fields), n.rawSize)
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("{… %s; %s}", desc, displayPointer(ptr))
		cost := encodedJSONStringSize(stub)
		b.budget -= cost
		return jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}
	}

	// Reserve budget for compact scalar fields first (status, errors, IDs, counts)
	// without hardcoding any field names, so preceding large arrays/strings cannot
	// starve trailing metadata scalars.
	avail := min(limit, b.budget)
	scalarCost := 0
	scalarSlots := 0
	compositeCount := 0
	for _, f := range n.fields {
		if f.val.isCompactScalar() {
			if scalarSlots < jsonPreviewMaxObjectKeys {
				fCost := encodedJSONStringSize(f.key) + 3 + f.val.rawSize
				if scalarCost+fCost <= avail*3/4 || scalarSlots < 6 {
					scalarCost += fCost
					scalarSlots++
				}
			}
		} else {
			compositeCount++
		}
	}
	reservedScalar := min(scalarCost, avail)
	compositeBudget := max(0, avail-reservedScalar)
	compositeSlotCap := max(0, jsonPreviewMaxObjectKeys-scalarSlots)

	var kept []jsonField
	spent := 2
	scalarsKept := 0
	compositesKept := 0
	compositesRemaining := compositeCount
	omittedKeys := 0
	for _, f := range n.fields {
		fPtr := childPointer(ptr, f.key)
		keyCost := encodedJSONStringSize(f.key) + 3
		if f.val.isCompactScalar() {
			if len(kept) >= jsonPreviewMaxObjectKeys || (scalarsKept >= 6 && spent+keyCost+f.val.rawSize > avail) {
				omittedKeys++
				continue
			}
			before := b.budget
			val := b.build(f.val, fPtr, depth+1, f.val.rawSize)
			b.budget -= keyCost
			delta := before - b.budget
			spent += delta
			scalarsKept++
			kept = append(kept, jsonField{key: f.key, val: val})
			continue
		}
		if len(kept) >= jsonPreviewMaxObjectKeys || compositesKept >= compositeSlotCap {
			omittedKeys++
			compositesRemaining--
			continue
		}
		share := compositeBudget
		if compositesRemaining > 1 && share > 160 {
			share = max(140, compositeBudget/compositesRemaining)
		}
		before := b.budget
		val := b.build(f.val, fPtr, depth+1, share)
		b.budget -= keyCost
		delta := before - b.budget
		if delta <= 0 {
			delta = keyCost + val.rawSize
		}
		spent += delta
		compositeBudget = max(0, compositeBudget-delta)
		compositesKept++
		compositesRemaining--
		kept = append(kept, jsonField{key: f.key, val: val})
	}
	if omittedKeys > 0 {
		desc := fmt.Sprintf("object, %d/%d keys shown, %d omitted", len(kept), len(n.fields), omittedKeys)
		b.addOmitted(ptr, desc)
		stub := fmt.Sprintf("%d more keys of %d total omitted; %s", omittedKeys, len(n.fields), displayPointer(ptr))
		cost := encodedJSONStringSize(stub) + 10
		b.budget -= cost
		kept = append(kept, jsonField{key: "...", val: jsonNode{kind: jsonValString, strVal: stub, rawSize: cost}})
	}
	b.budget -= 2
	return jsonNode{kind: jsonValObject, fields: kept, rawSize: spent}
}

func writeIndentedJSON(buf *bytes.Buffer, n jsonNode, indent int) {
	switch n.kind {
	case jsonValNull, jsonValBool, jsonValNumber, jsonValString:
		n.marshalJSON(buf)
	case jsonValArray:
		if len(n.elems) == 0 {
			buf.WriteString("[]")
			return
		}
		buf.WriteString("[\n")
		for i, el := range n.elems {
			writeIndent(buf, indent+1)
			writeIndentedJSON(buf, el, indent+1)
			if i+1 < len(n.elems) {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		writeIndent(buf, indent)
		buf.WriteByte(']')
	case jsonValObject:
		if len(n.fields) == 0 {
			buf.WriteString("{}")
			return
		}
		buf.WriteString("{\n")
		for i, f := range n.fields {
			writeIndent(buf, indent+1)
			appendEncodedJSONString(buf, f.key)
			buf.WriteString(": ")
			writeIndentedJSON(buf, f.val, indent+1)
			if i+1 < len(n.fields) {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		writeIndent(buf, indent)
		buf.WriteByte('}')
	}
}

func writeIndent(buf *bytes.Buffer, level int) {
	for i := 0; i < level; i++ {
		buf.WriteString("  ")
	}
}

// selectJSONOutput resolves an RFC 6901 JSON Pointer selector (starting with '/')
// or falls back to line/literal selection (#Lstart-end, #find=literal).
// Array nodes also accept a trailing start:end slice token (e.g. /items/3:10).
func selectJSONOutput(doc []byte, selector string) (string, error) {
	if !strings.HasPrefix(selector, "/") {
		text := string(doc)
		if strings.HasPrefix(selector, "find=") && !bytes.Contains(doc, []byte("\n")) {
			var indented bytes.Buffer
			if json.Indent(&indented, doc, "", "  ") == nil {
				text = indented.String()
			}
		}
		return selectOutput(text, selector)
	}
	root, err := parseJSONDocument(doc)
	if err != nil {
		return "", fmt.Errorf("stored output is not valid JSON: %w", err)
	}
	tokens := strings.Split(selector[1:], "/")
	cur := root
	for idx, rawTok := range tokens {
		tok := unescapeJSONPointerToken(rawTok)
		switch cur.kind {
		case jsonValObject:
			found := false
			for _, f := range cur.fields {
				if f.key == tok {
					cur = f.val
					found = true
					break
				}
			}
			if !found {
				return "", fmt.Errorf("JSON pointer %q: key %q not found", selector, tok)
			}
		case jsonValArray:
			if startStr, endStr, isSlice := strings.Cut(tok, ":"); isSlice {
				if idx != len(tokens)-1 {
					return "", fmt.Errorf("JSON pointer %q: array slice %q must be the final segment", selector, tok)
				}
				start, err1 := parseArrayIndex(startStr)
				end, err2 := parseArrayIndex(endStr)
				if err1 != nil || err2 != nil || start >= len(cur.elems) || end <= start {
					return "", fmt.Errorf("JSON pointer %q: invalid slice %q for array of length %d", selector, tok, len(cur.elems))
				}
				end = min(end, len(cur.elems))
				cur = jsonNode{kind: jsonValArray, elems: cur.elems[start:end]}
				continue
			}
			i, err := parseArrayIndex(tok)
			if err != nil || i >= len(cur.elems) {
				return "", fmt.Errorf("JSON pointer %q: index %q out of range (len %d)", selector, tok, len(cur.elems))
			}
			cur = cur.elems[i]
		default:
			return "", fmt.Errorf("JSON pointer %q: cannot traverse into scalar at %q", selector, tok)
		}
	}
	if cur.kind == jsonValString {
		return cur.strVal, nil
	}
	var buf bytes.Buffer
	cur.marshalJSON(&buf)
	return buf.String(), nil
}

func parseArrayIndex(s string) (int, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, fmt.Errorf("invalid array index %q", s)
	}
	i, err := strconv.Atoi(s)
	if err != nil || i < 0 {
		return 0, fmt.Errorf("invalid array index %q", s)
	}
	return i, nil
}
