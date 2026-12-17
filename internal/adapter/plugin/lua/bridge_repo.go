package lua

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/sayaya1090/magi/internal/atomicfile"
	"github.com/sayaya1090/magi/internal/port"
	lua "github.com/yuin/gopher-lua"
)

// resolveRepo maps a relative path under routines/ or skills/ into the
// plugin's repository-shared directory inside dataDir. It never escapes that
// directory and returns false when the current workspace is not a verified git
// repository or no data dir is configured.
func (p *plugin) resolveRepo(rel string) (string, bool) {
	if p.host == nil || p.host.dataDir == "" {
		return "", false
	}
	repoID := port.RepositoryID(p.env.Workdir)
	if repoID == "" {
		return "", false
	}
	if rel == "" || filepath.IsAbs(rel) || strings.ContainsRune(rel, 0) {
		return "", false
	}
	clean := filepath.Clean(rel)
	sep := string(filepath.Separator)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+sep) {
		return "", false
	}
	if clean != "routines" && !strings.HasPrefix(clean, "routines"+sep) &&
		clean != "skills" && !strings.HasPrefix(clean, "skills"+sep) {
		return "", false
	}
	base := filepath.Clean(filepath.Join(p.host.dataDir, "plugin-data", p.name, "repos", repoID))
	abs := filepath.Clean(filepath.Join(base, clean))
	r, err := filepath.Rel(base, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+sep) {
		return "", false
	}
	target := abs
	if _, lerr := os.Lstat(abs); lerr != nil {
		target = filepath.Dir(abs)
	}
	if realBase, e1 := filepath.EvalSymlinks(base); e1 == nil {
		if realTarget, e2 := filepath.EvalSymlinks(target); e2 == nil {
			if rr, rerr := filepath.Rel(realBase, realTarget); rerr != nil || rr == ".." ||
				strings.HasPrefix(rr, ".."+sep) {
				return "", false
			}
		}
	}
	return abs, true
}

func (p *plugin) bridgeRepoReadFile(L *lua.LState) int {
	p.requireCap(L, "history")
	rel := L.CheckString(1)
	abs, ok := p.resolveRepo(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSRead(rel) {
		return fail(L, "permission denied: fs:read "+rel)
	}
	b, err := atomicfile.ReadFile(abs)
	if err != nil {
		return fail(L, err.Error())
	}
	L.Push(lua.LString(string(b)))
	return 1
}

func (p *plugin) bridgeRepoListFiles(L *lua.LState) int {
	p.requireCap(L, "history")
	rel := L.CheckString(1)
	abs, ok := p.resolveRepo(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSRead(rel) {
		return fail(L, "permission denied: fs:read "+rel)
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return fail(L, err.Error())
	}
	out := L.NewTable()
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out.Append(lua.LString(name))
	}
	L.Push(out)
	return 1
}

func (p *plugin) bridgeRepoWriteFile(L *lua.LState) int {
	p.requireCap(L, "history")
	rel := L.CheckString(1)
	content := L.CheckString(2)
	abs, ok := p.resolveRepo(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSWrite(rel) {
		return fail(L, "permission denied: fs:write "+rel)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return fail(L, err.Error())
	}
	write := atomicfile.Write
	if L.OptBool(3, false) {
		write = atomicfile.Create
	}
	if err := write(abs, []byte(content), 0o600); err != nil {
		return fail(L, err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}

func (p *plugin) bridgeRepoRemoveFile(L *lua.LState) int {
	p.requireCap(L, "history")
	rel := L.CheckString(1)
	abs, ok := p.resolveRepo(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSWrite(rel) {
		return fail(L, "permission denied: fs:write "+rel)
	}
	var err error
	if L.OptBool(2, false) {
		err = os.Remove(abs)
	} else {
		err = os.RemoveAll(abs)
	}
	if err != nil && !os.IsNotExist(err) {
		return fail(L, err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}
