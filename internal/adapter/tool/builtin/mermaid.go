package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/diagram"
	"github.com/sayaya1090/magi/internal/port"
)

// Mermaid prepares a portable diagram. Parsing and layout happen in the client.
type Mermaid struct{ Preview bool }

func (m Mermaid) ReadOnly() bool { return !m.Preview }

func (m Mermaid) Name() string {
	if m.Preview {
		return "diagram_preview"
	}
	return "diagram"
}
func (m Mermaid) Description() string {
	if m.Preview {
		return "Create an offline interactive Mermaid HTML preview for this local terminal. Return ONLY the preview link and a short explanation to the user; never print the Mermaid source. Browser capability is checked before this tool is offered and again at execution."
	}
	return "Prepare a Mermaid diagram for relationships, ordering, or causation (2+ steps: architecture, flows, sequences, states, root-cause chains, multi-file changes, comparisons). Return the fenced diagram. Put each element's details in descriptions (keyed by visible label or 'A → B' / 'A → B: message') for hover (i) badges; surrounding prose states only the conclusion and must not repeat descriptions. Validates limits/policy only (client checks syntax). Load skill visual-explanation for UML guidance. Optional: colors, flows, flowControl, triggers, links, animate."
}
func (Mermaid) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"source":{"type":"string","description":"Mermaid source without fences; plain labels only (no HTML/URLs/click/config)."},"descriptions":{"type":"object","additionalProperties":{"type":"string"},"description":"Where each element's details go: exact label or 'A → B' / 'A → B: message' -> hover (i) note; keep labels unique."},"colors":{"type":"object","additionalProperties":{"type":"string"},"description":"Node label -> Material role (primary|secondary|tertiary|error|neutral) or #RRGGBB."},"flows":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"Flowchart case name -> ordered node labels (2-50, max 20 cases) to animate."},"links":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"Node label -> linked node labels (1-50) animated together on select."},"triggers":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"Flow case -> node labels whose selection also toggles that case."},"flowControl":{"type":"string","enum":["radio","checkbox","dropdown"],"description":"Case picker UI (default radio)."},"animate":{"type":"boolean","description":"Animate flowchart data-flow arrows."}},"required":["title","source"],"additionalProperties":false}`)
}

// diagramColour is a node colour: a Material palette role the client paints from the person's theme,
// or a #RRGGBB code for the rare node that needs a specific colour.
var diagramColour = regexp.MustCompile(`^(primary|secondary|tertiary|error|neutral|#[0-9A-Fa-f]{6})$`)

var diagramUnsafe = regexp.MustCompile("(?im)%%\\s*\\{|^\\s*---|^\\s*click\\s|<\\s*/?\\s*[a-z]|https?://|```")

func (m Mermaid) Execute(ctx context.Context, raw json.RawMessage, env port.ToolEnv) (session.ToolResult, error) {
	var args struct {
		Title        string              `json:"title"`
		Source       string              `json:"source"`
		Descriptions map[string]string   `json:"descriptions"`
		Colors       map[string]string   `json:"colors"`
		Flows        map[string][]string `json:"flows"`
		FlowControl  string              `json:"flowControl"`
		Triggers     map[string][]string `json:"triggers"`
		Links        map[string][]string `json:"links"`
		Animate      bool                `json:"animate"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return errResult("", "invalid diagram arguments"), nil
	}
	args.Title = strings.TrimSpace(args.Title)
	args.Title = strings.NewReplacer("[", "(", "]", ")", "\n", " ", "\r", " ").Replace(args.Title)
	args.Source = strings.TrimSpace(args.Source)
	if args.Title == "" || args.Source == "" || len(args.Title) > 200 || len(args.Source) > 24000 || diagramUnsafe.MatchString(args.Source) {
		return errResult("", "Provide a title (1–200 bytes) and plain Mermaid source (1–24000 bytes), without fences, HTML, links, click directives or configuration."), nil
	}
	if len(args.Descriptions) > 100 {
		return errResult("", "Provide at most 100 node descriptions."), nil
	}
	for label, description := range args.Descriptions {
		if strings.TrimSpace(label) == "" || len(label) > 200 || len(description) > 2000 || diagramUnsafe.MatchString(label+"\n"+description) {
			return errResult("", "Use plain node labels (1–200 bytes) and descriptions (at most 2000 bytes), without HTML, links or directives."), nil
		}
	}
	if len(args.Descriptions) > 0 {
		metadata, err := json.Marshal(args.Descriptions)
		if err != nil {
			return errResult("", "Could not encode node descriptions."), nil
		}
		args.Source += "\n%% magi-descriptions " + string(metadata)
	}
	if len(args.Colors) > 100 {
		return errResult("", "Provide at most 100 node colours."), nil
	}
	for label, colour := range args.Colors {
		if strings.TrimSpace(label) == "" || len(label) > 200 || diagramUnsafe.MatchString(label) || !diagramColour.MatchString(colour) {
			return errResult("", "Colour each node label (1–200 bytes) with a palette role — primary, secondary, tertiary, error or neutral — or, only when a specific colour is required, #RRGGBB."), nil
		}
	}
	if len(args.Colors) > 0 {
		metadata, err := json.Marshal(args.Colors)
		if err != nil {
			return errResult("", "Could not encode node colours."), nil
		}
		args.Source += "\n%% magi-colors " + string(metadata)
	}
	if len(args.Flows) > 20 {
		return errResult("", "Provide at most 20 flow cases."), nil
	}
	for name, path := range args.Flows {
		ok := strings.TrimSpace(name) != "" && len(name) <= 100 && !diagramUnsafe.MatchString(name) && len(path) >= 2 && len(path) <= 50
		for _, label := range path {
			if strings.TrimSpace(label) == "" || len(label) > 200 || diagramUnsafe.MatchString(label) {
				ok = false
			}
		}
		if !ok {
			return errResult("", "Name each flow case (1-100 bytes) and list 2-50 exact node labels it passes through, in order, without HTML, links or directives."), nil
		}
	}
	switch args.FlowControl {
	case "", "radio", "checkbox", "dropdown":
	default:
		return errResult("", "flowControl is radio, checkbox or dropdown."), nil
	}
	if len(args.Flows) > 0 {
		metadata, err := json.Marshal(args.Flows)
		if err != nil {
			return errResult("", "Could not encode flow cases."), nil
		}
		args.Source += "\n%% magi-flows " + string(metadata)
		if args.FlowControl != "" && args.FlowControl != "radio" {
			args.Source += "\n%% magi-flow-control " + args.FlowControl
		}
	}
	for name, labels := range args.Triggers {
		if _, ok := args.Flows[name]; !ok || len(labels) == 0 || len(labels) > 50 {
			return errResult("", "Each trigger names a flow case from flows and lists 1-50 node labels that turn it on."), nil
		}
		for _, label := range labels {
			if strings.TrimSpace(label) == "" || len(label) > 200 || diagramUnsafe.MatchString(label) {
				return errResult("", "Each trigger names a flow case from flows and lists 1-50 node labels that turn it on."), nil
			}
		}
	}
	if len(args.Triggers) > 0 {
		metadata, err := json.Marshal(args.Triggers)
		if err != nil {
			return errResult("", "Could not encode flow triggers."), nil
		}
		args.Source += "\n%% magi-flow-triggers " + string(metadata)
	}
	if len(args.Links) > 100 {
		return errResult("", "Provide at most 100 node links."), nil
	}
	for label, others := range args.Links {
		ok := strings.TrimSpace(label) != "" && len(label) <= 200 && !diagramUnsafe.MatchString(label) && len(others) >= 1 && len(others) <= 50
		for _, o := range others {
			if strings.TrimSpace(o) == "" || len(o) > 200 || diagramUnsafe.MatchString(o) {
				ok = false
			}
		}
		if !ok {
			return errResult("", "Link each node label (1-200 bytes) to 1-50 other node labels, without HTML, links or directives."), nil
		}
	}
	if len(args.Links) > 0 {
		metadata, err := json.Marshal(args.Links)
		if err != nil {
			return errResult("", "Could not encode node links."), nil
		}
		args.Source += "\n%% magi-links " + string(metadata)
	}
	if args.Animate {
		args.Source += "\n%% magi-animate"
	}
	if len(args.Source) > 24000 {
		return errResult("", "Diagram including descriptions exceeds 24000 bytes."), nil
	}
	if !m.Preview {
		return okText("", fmt.Sprintf("Prepared for client rendering (syntax has not been parsed). Include this diagram verbatim, preserving its metadata comments. Around it, state only the conclusion and what the diagram as a whole shows; each element's details are in descriptions, so do not repeat them in prose:\n\n```mermaid\n%s\n```", args.Source)), nil
	}
	if !DiagramBrowserAvailable(ctx) {
		return errResult("", "Local browser preview is unavailable. Explain in text; do not claim a preview was opened."), nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return errResult("", err.Error()), nil
	}
	dir = filepath.Join(dir, "magi", "diagrams")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return errResult("", err.Error()), nil
	}
	f, err := os.CreateTemp(dir, "diagram-*.html")
	if err != nil {
		return errResult("", err.Error()), nil
	}
	path := f.Name()
	_, writeErr := f.WriteString(diagram.HTML(args.Title, args.Source))
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		failure := errors.Join(writeErr, closeErr)
		if removeErr := os.Remove(path); removeErr != nil {
			failure = errors.Join(failure, fmt.Errorf("remove incomplete preview %s: %w", path, removeErr))
		}
		return errResult("", "Could not save preview: "+failure.Error()), nil
	}
	link := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
	return okText("", fmt.Sprintf("[%s](%s)\nLocal HTML preview saved; it has not been opened. Show this link and a short explanation only. Source copying is available inside the preview.", args.Title, link)), nil
}

// Fail closed: a GUI session and a known installed browser are required. An opener
// executable alone says nothing about whether anyone can view its window.
func DiagramBrowserAvailable(ctx context.Context) bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("CI") != "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.CommandContext(ctx, "/usr/bin/stat", "-f", "%Su", "/dev/console").Output()
		if err != nil || strings.TrimSpace(string(out)) != os.Getenv("USER") {
			return false
		}
		return exec.CommandContext(ctx, "/usr/bin/open", "-Ra", "Safari").Run() == nil
	case "linux":
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return false
		}
		if _, err := exec.LookPath("xdg-open"); err != nil {
			return false
		}
		out, err := exec.CommandContext(ctx, "xdg-settings", "get", "default-web-browser").Output()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			return false
		}
		for _, name := range []string{"firefox", "chromium", "chromium-browser", "google-chrome"} {
			if _, err := exec.LookPath(name); err == nil {
				return true
			}
		}
	}
	return false // other platforms remain hidden until their GUI probe is implemented
}
