package lua

import (
	"path"
	"strings"

	lua "github.com/yuin/gopher-lua"
	"mvdan.cc/sh/v3/syntax"
)

// Describe complete foreground statements that operate on one identifiable file.
// Paths are returned to the observer for equality within a turn. Neither raw paths
// nor other observed operands belong in a generated routine.
func shellFileOperations(L *lua.LState) int {
	source := L.CheckString(1)
	if len(source) > 65536 {
		return 0
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return 0
	}
	rows := L.NewTable()
	// Relative paths from two shells only identify the same file under the same directory.
	cwd := "."
	vars := map[string]string{}
	for _, stmt := range tree.Stmts {
		if rows.Len() >= 8 {
			break
		}
		c, ok := stmt.Cmd.(*syntax.CallExpr)
		if ok && (stmt.Background || stmt.Negated || len(stmt.Redirs) > 0) {
			vars = map[string]string{}
			cwd = ""
			continue
		}
		if ok && len(c.Args) > 0 {
			switch c.Args[0].Lit() {
			case "exit", "exec", "return":
				L.Push(rows)
				return 1
			}
		}
		if ok && len(c.Args) == 0 {
			for _, a := range c.Assigns {
				if a.Name != nil {
					delete(vars, a.Name.Value)
					if !a.Append && a.Index == nil && a.Array == nil && a.Value != nil {
						vars[a.Name.Value] = shellOperandLiteral(a.Value)
					}
				}
			}
			continue
		}
		if ok && len(c.Args) > 0 && c.Args[0].Lit() == "cd" {
			cwd = ""
			if len(c.Args) == 2 {
				cwd = fileOperationWord(c.Args[1], vars)
				if !path.IsAbs(cwd) {
					cwd = ""
				}
			}
			continue
		}
		var calls []*syntax.CallExpr
		pipeline := literalPipeline(stmt, &calls)
		if pipeline && len(calls) >= 1 && len(calls) <= 4 {
			if row := filePipelineLayout(L, calls, cwd, vars); row != nil {
				rows.Append(row)
			}
		}
		if !ok && !pipeline {
			cwd = ""
			vars = map[string]string{}
		}
	}
	L.Push(rows)
	return 1
}

func filePipelineLayout(L *lua.LState, calls []*syntax.CallExpr, cwd string, vars map[string]string) *lua.LTable {
	stages := L.NewTable()
	file := ""
	slots := 0
	for _, call := range calls {
		if len(call.Args) > 12 {
			return nil
		}
		exe := call.Args[0].Lit()
		stage := L.NewTable()
		stage.Append(lua.LString(exe))
		options := true
		for i, arg := range call.Args[1:] {
			word := fileOperationWord(arg, vars)
			if word == "" || strings.ContainsAny(word, "\x00\r\n") {
				return nil
			}
			switch {
			case options && (word == "--" || shellOption.MatchString(word)):
				stage.Append(lua.LString(word))
				options = word != "--"
			case strings.HasPrefix(word, "-"):
				return nil
			case fileOperationPath(word):
				resolved := word
				if !path.IsAbs(resolved) {
					if cwd == "" {
						return nil
					}
					resolved = path.Join(cwd, word)
				}
				if file != "" && file != resolved {
					return nil
				}
				file = resolved
				stage.Append(lua.LNumber(0))
			default:
				// A free first operand may select the executable's subcommand. Never open it
				// as a substitution slot, and never persist a guessed subcommand.
				if i == 0 && shellName.MatchString(word) {
					return nil
				}
				slots++
				stage.Append(lua.LNumber(slots))
			}
		}
		stages.Append(stage)
	}
	// A single bare file operand is already cheaper to write directly, and pure
	// file-reading/line-slicing pipelines duplicate the built-in read tool.
	if file == "" || slots > 3 || (len(calls) == 1 && (slots == 0 || len(calls[0].Args) < 4)) || isPureFileRangePipeline(calls) {
		return nil
	}
	row := L.NewTable()
	row.RawSetString("file", lua.LString(file))
	row.RawSetString("stages", stages)
	return row
}

func isPureFileRangePipeline(calls []*syntax.CallExpr) bool {
	if len(calls) == 0 {
		return false
	}
	hasReader := false
	for _, call := range calls {
		exe := call.Args[0].Lit()
		switch exe {
		case "cat", "nl", "head", "tail", "less", "more":
			hasReader = true
		case "sed":
			// Treat sed print-only slicing (-n) as a plain file-range reader.
			sliceOnly := false
			for _, arg := range call.Args[1:] {
				w := arg.Lit()
				if w == "-n" || w == "--quiet" || w == "--silent" || (strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.Contains(w[1:], "n")) {
					sliceOnly = true
				}
				if w == "-i" || strings.HasPrefix(w, "-i") || (strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.Contains(w[1:], "i")) {
					return false
				}
			}
			if !sliceOnly {
				return false
			}
			hasReader = true
		case "cut":
			// Pure width truncation (-c) after a file-range reader is still a file-range read.
			if !hasReader {
				return false
			}
			charOnly := false
			for _, arg := range call.Args[1:] {
				w := arg.Lit()
				if w == "-c" || strings.HasPrefix(w, "-c") {
					charOnly = true
				}
				if w == "-f" || strings.HasPrefix(w, "-f") || w == "-d" || strings.HasPrefix(w, "-d") {
					return false
				}
			}
			if !charOnly {
				return false
			}
		default:
			return false
		}
	}
	return hasReader
}

func fileOperationWord(w *syntax.Word, vars map[string]string) string {
	if s := shellOperandLiteral(w); s != "" {
		if strings.ContainsAny(s, "*?`") {
			return ""
		}
		return s
	}
	if len(w.Parts) != 1 {
		return ""
	}
	var part syntax.WordPart = w.Parts[0]
	if q, ok := part.(*syntax.DblQuoted); ok && len(q.Parts) == 1 {
		part = q.Parts[0]
	}
	if v, ok := part.(*syntax.ParamExp); ok && v.Short {
		return vars[v.Param.Value]
	}
	return ""
}

func fileOperationPath(word string) bool {
	return (strings.Contains(word, "/") || path.Ext(word) != "") && !strings.ContainsAny(word, " \\*?[]{}$|:;'\")(")
}
