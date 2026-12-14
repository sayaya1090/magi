package layered

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/port"
)

// Optional external paraphrase set. The production path never reads a fixture.
func TestRecallEvaluation(t *testing.T) {
	path := os.Getenv("MAGI_RECALL_EVAL")
	if path == "" {
		t.Skip("set MAGI_RECALL_EVAL to a recall-eval dataset.json")
	}
	var data struct {
		Notes []struct {
			ID, Description, Body string
			Questions             map[string]string
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &data); err != nil || len(data.Notes) == 0 {
		t.Fatal("invalid evaluation data", err)
	}
	s := New(t.TempDir(), "", "")
	ctx := context.Background()
	for _, n := range data.Notes {
		_, err := s.ApplyExperience(ctx, port.ExperienceChange{ObjectID: n.ID, OperationID: "op" + n.ID, ObservationID: "obs" + n.ID, Owner: "plugin:engram", Kind: "memory", State: "active", Memory: &port.Memory{Text: n.Body, Description: n.Description}, Source: "plugin:engram"})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"explicit", "prompt"} {
		retrieve := s.Retrieve
		if mode == "prompt" {
			retrieve = s.RetrieveForPrompt
		}
		for _, k := range []string{"ko", "en", "indirect"} {
			one, three, five, empty, total := 0, 0, 0, 0, 0
			for _, n := range data.Notes {
				q := n.Questions[k]
				if q == "" {
					t.Fatal("missing question", k, n.ID)
				}
				ms, _, err := retrieve(ctx, q, nil)
				if err != nil {
					t.Fatal(err)
				}
				total += len(ms)
				if len(ms) == 0 {
					empty++
				}
				for i, m := range ms {
					if strings.Contains(m.ID, "managed:"+n.ID+"@") {
						if i == 0 {
							one++
						}
						if i < 3 {
							three++
						}
						five++
						break
					}
				}
			}
			t.Logf("%s %s n=%d hit1=%d hit3=%d hit5=%d empty=%d candidates=%d", mode, k, len(data.Notes), one, three, five, empty, total)
		}
	}
}
