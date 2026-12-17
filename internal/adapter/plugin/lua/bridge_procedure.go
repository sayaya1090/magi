package lua

import (
	"strconv"
	"strings"

	"github.com/sayaya1090/magi/internal/port"
	lua "github.com/yuin/gopher-lua"
	"github.com/yuin/gopher-lua/parse"
)

// Only share structural evidence. Require the reverse pointer of a linked worktree.
func repositoryID(wd string) string {
	return port.RepositoryID(wd)
}

func (p *plugin) bridgeRepositoryID(L *lua.LState) int {
	p.requireCap(L, "history")
	L.Push(lua.LString(repositoryID(p.env.Workdir)))
	return 1
}

// Only parameterize literal assignments. Tokenization discards comments and
// distinguishes data from operators, identifiers and the names of called tools.
func scriptTemplate(src string) (string, map[string]string) {
	if len(src) > 32768 || strings.Contains(src, "\x00") {
		return "", nil
	}
	if _, err := parse.Parse(strings.NewReader(src), "routine"); err != nil {
		return "", nil
	}
	sc := parse.NewScanner(strings.NewReader(src), "routine")
	lex := &parse.Lexer{}
	var tokens []string
	var codeText strings.Builder
	line := 0
	values := map[string]string{}
	for {
		tok, err := sc.Scan(lex)
		if err != nil {
			return "", nil
		}
		if tok.Type == parse.EOF {
			break
		}
		lex.PrevTokenType = tok.Type
		word := tok.Str
		if tok.Type == parse.TIdent && word == "input" {
			return "", nil
		}
		if tok.Type == parse.TString {
			n := len(tokens)
			if n >= 2 && tokens[n-1] == "=" && (tokens[n-2] == "path" || tokens[n-2] == "pattern" || n >= 3 && tokens[n-3] == "local") {
				key := tokens[n-2]
				if _, exists := values[key]; exists {
					key += strconv.Itoa(n)
				}
				if len(values) >= 6 || len(word) > 2048 {
					return "", nil
				}
				values[key] = word
				word = "input." + key
			} else {
				// Reject unbound string data (including embedded shell commands and
				// credentials). Keep only delimiters, tool names and short print labels.
				call := n >= 2 && tokens[n-1] == "(" && (tokens[n-2] == "call_tool" || tokens[n-2] == "print")
				if len(word) > 32 || strings.ContainsAny(word, "\x00\r\n") {
					return "", nil
				}
				for _, r := range word {
					if strings.ContainsRune(" ,.:|/-", r) {
						continue
					}
					if !call || !(r >= 'a' && r <= 'z' || r == '_') {
						return "", nil
					}
				}
				word = strconv.Quote(word)
			}
		}
		if len(tokens) > 0 {
			if tok.Pos.Line != line {
				codeText.WriteByte('\n')
			} else {
				codeText.WriteByte(' ')
			}
		}
		line = tok.Pos.Line
		codeText.WriteString(word)
		tokens = append(tokens, word)
	}
	if len(values) == 0 {
		return "", nil
	}
	code := codeText.String()
	if _, err := parse.Parse(strings.NewReader(code), "routine"); err != nil {
		return "", nil
	}
	return code, values
}

func (p *plugin) bridgeScriptTemplate(L *lua.LState) int {
	p.requireCap(L, "call_tools")
	script, values := scriptTemplate(L.CheckString(1))
	if script == "" {
		return 0
	}
	args := L.NewTable()
	for k, v := range values {
		args.RawSetString(k, lua.LString(v))
	}
	L.Push(lua.LString(script))
	L.Push(args)
	return 2
}
