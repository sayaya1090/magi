package a2a

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

// EventStreamType is the Content-Type of a streaming response (spec 9.1, 9.4.2).
const EventStreamType = "text/event-stream"

// WriteEvent writes one stream event: a JSON-RPC response whose result is ev, as one SSE event
// (spec 9.4.2). Every event of a stream carries the id of the request that opened it.
func WriteEvent(w io.Writer, id json.RawMessage, ev StreamResponse) error {
	b, err := json.Marshal(Answer(id, ev))
	if err != nil {
		return err
	}
	// json.Marshal writes no newline, and a newline inside the data is what would end the event
	// early; encoding/json escapes the ones inside strings, so the whole response is one line.
	_, err = w.Write(append(append([]byte("data: "), b...), '\n', '\n'))
	return err
}

// ReadEvents reads an SSE stream into the data of its events, in order.
//
// The part of the SSE format this binding uses: data lines, joined by newlines when an event has
// several, an empty line ending an event, comments (":") and other fields skipped.
func ReadEvents(r io.Reader) ([]json.RawMessage, error) {
	var out []json.RawMessage
	var data []string
	flush := func() {
		if len(data) > 0 {
			out = append(out, json.RawMessage(strings.Join(data, "\n")))
			data = nil
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := sc.Err(); err != nil {
		return out, err
	}
	flush()
	return out, nil
}
