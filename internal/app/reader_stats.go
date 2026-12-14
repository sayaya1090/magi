package app

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/sayaya1090/magi/internal/atomicfile"
)

// One immutable observation per terminal child turn. Never serialize a
// readerRecord here: topic, interpretation and native IDs are private.
type readerStat struct {
	Version      int       `json:"version"`
	Run          string    `json:"run"`
	Key          string    `json:"key"`
	Topic        string    `json:"topic"`
	Areas        []string  `json:"areas,omitempty"`
	Interrupted  bool      `json:"interrupted,omitempty"`
	At           time.Time `json:"at"`
	Reused       bool      `json:"reused"`
	Tokens       *int      `json:"tokens,omitempty"`
	EstimatedUSD *float64  `json:"estimated_usd,omitempty"`
	Evidence     []string  `json:"evidence,omitempty"`
}

func statKey(parts ...string) string { return readerHash(parts)[:24] }

// Use the structured path. A search pattern may itself contain " in ".
func readerArea(workdir, name string, raw json.RawMessage) string {
	var args struct{ Path string }
	if json.Unmarshal(raw, &args) != nil {
		return ""
	}
	path := args.Path
	if filepath.IsAbs(path) {
		rel, err := filepath.Rel(workdir, path)
		if err != nil {
			return ""
		}
		path = rel
	}
	switch name {
	case "read":
		if !filepath.IsLocal(path) {
			return ""
		}
		path = filepath.Dir(path)
	case "list", "grep", "glob":
		if path == "" {
			path = "."
		}
	default:
		return ""
	}
	if !filepath.IsLocal(path) {
		return ""
	}
	return statKey(filepath.Clean(workdir), filepath.Clean(path))
}

func (a *App) publishReaderStat(r readerRecord) {
	if !a.cfg.ExportReaderStats || a.cfg.StoreDir == "" || (r.State != readerCompleted && r.State != readerWaiting && r.State != readerInterrupted) {
		return
	}
	st := readerStat{Version: 1, Run: statKey(r.Owner, r.Run), Key: statKey(r.Owner, r.Ref), Topic: statKey(r.Owner, r.Topic), At: r.Updated.UTC(), Reused: r.Reused}
	st.Interrupted = r.State == readerInterrupted
	st.Areas = r.Areas
	if r.Metrics.TokensKnown {
		tokens := r.Metrics.Input + r.Metrics.Output
		st.Tokens = &tokens
		st.EstimatedUSD = r.EstimatedUSD
	}
	for _, id := range r.Evidence[:min(len(r.Evidence), 8)] {
		st.Evidence = append(st.Evidence, statKey(r.Owner, r.Run, id))
	}
	dir := filepath.Join(a.cfg.StoreDir, "reader-stats-v1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		log.Print("reader stats: directory unavailable")
		return
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return
	}
	b, err := json.Marshal(st)
	if err == nil {
		err = atomicfile.Create(filepath.Join(dir, st.Run+".json"), b, 0600)
	}
	if err != nil && !os.IsExist(err) {
		log.Print("reader stats: could not publish observation")
	}
}
