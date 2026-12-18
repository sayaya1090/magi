package lua

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sayaya1090/magi/internal/port"
	glua "github.com/yuin/gopher-lua"
)

func TestRepositoryIDRequiresLinkedWorktreeBacklink(t *testing.T) {
	root, linked := t.TempDir(), t.TempDir()
	real, _ := filepath.EvalSymlinks(linked)
	git := filepath.Join(root, ".git")
	dir := filepath.Join(git, "worktrees", "feature")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(git, "HEAD"), "ref: refs/heads/main")
	write(filepath.Join(linked, ".git"), "gitdir: "+dir)
	if repositoryID(linked) != "" {
		t.Fatal("missing backlink accepted")
	}
	write(filepath.Join(dir, "gitdir"), filepath.Join(real, ".git"))
	if repositoryID(root) == "" || repositoryID(linked) != repositoryID(root) {
		t.Fatal("linked checkout missed")
	}
}

func TestStoreCacheRefreshAndSeparateObservationFile(t *testing.T) {
	h := &Host{dataDir: t.TempDir()}
	a, b := &plugin{host: h, name: "probe"}, &plugin{host: h, name: "probe"}
	if err := a.writeStoreValue("k", "aa", nil); err != nil {
		t.Fatal(err)
	}
	if a.readStore()["k"] != "aa" {
		t.Fatal("missing initial state")
	}
	if err := b.writeStoreValue("k", "bb", nil); err != nil {
		t.Fatal(err)
	}
	if a.readStore()["k"] != "bb" {
		t.Fatal("stale same-size snapshot")
	}
	key := "../observation"
	if err := a.writePartition(key, "one"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(b.partitionPath(key)); err != nil || string(data) != "\"one\"" || filepath.Dir(b.partitionPath(key)) != a.storePath()+".d" {
		t.Fatal("partition", err)
	}
	if _, found := a.readStore()[key]; found {
		t.Fatal("partition rewrote configuration")
	}
}

func TestScriptTemplateRejectsUnboundData(t *testing.T) {
	if code, _ := scriptTemplate(`local path="here"; call_tool("write",{path=path,content="sensitive"})`); code != "" {
		t.Fatal(code)
	}
	code, args := scriptTemplate(`-- secret
 local path="data"; call_tool("read",{path=path})`)
	if args["path"] != "data" || strings.Contains(code, "secret") || strings.Contains(code, "data") {
		t.Fatal(code)
	}
}

func TestStoreUpdateSerializesConcurrentPartitionWrites(t *testing.T) {
	h := &Host{dataDir: t.TempDir()}
	const workers = 8
	const perWorker = 5
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			p := &plugin{host: h, name: "dummy-plug"}
			L := newSandbox()
			defer L.Close()
			p.L = L
			installBridge(p)
			for i := 0; i < perWorker; i++ {
				code := `local ok, err = magi.store_update("routine_index:shared", function(cur)
					cur = type(cur) == "table" and cur or {}
					cur.count = (tonumber(cur.count) or 0) + 1
					cur["k_` + string(rune('a'+id)) + `_` + string(rune('0'+i)) + `"] = true
					return cur, true
				end, true)
				assert(ok, tostring(err))`
				if err := L.DoString(code); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	p := &plugin{host: h, name: "dummy-plug"}
	L := newSandbox()
	defer L.Close()
	p.L = L
	installBridge(p)
	if err := L.DoString(`local v = magi.store_get("routine_index:shared", nil, true)
		assert(type(v) == "table" and v.count == 40, "got count=" .. tostring(v and v.count))
		local keys = 0
		for k in pairs(v) do if k ~= "count" then keys = keys + 1 end end
		assert(keys == 40, "got keys=" .. tostring(keys))`); err != nil {
		t.Fatal(err)
	}
}

func TestRepoFileBridgeEnforcesScopeAndContainment(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := t.TempDir()

	makePlugin := func(wd string) (*plugin, *glua.LState) {
		p := &plugin{
			host:  &Host{dataDir: dataDir},
			name:  "dummy-plug",
			perms: parsePerms([]string{"fs:read", "fs:write"}),
			caps:  map[string]bool{"history": true},
			env:   port.ToolEnv{Workdir: wd},
		}
		L := newSandbox()
		p.L = L
		installBridge(p)
		return p, L
	}

	_, lRoot := makePlugin(root)
	defer lRoot.Close()
	if err := lRoot.DoString(`assert(magi.repo_write_file("routines/demo/routine.md", "body"))
		assert(magi.repo_read_file("routines/demo/routine.md") == "body")
		local ok = magi.repo_write_file("../escape.txt", "bad")
		assert(ok == nil, "path escape allowed")
		local ok2 = magi.repo_write_file("other/file.txt", "bad")
		assert(ok2 == nil, "disallowed top-level dir allowed")`); err != nil {
		t.Fatal(err)
	}

	_, lOther := makePlugin(other)
	defer lOther.Close()
	if err := lOther.DoString(`assert(magi.repo_read_file("routines/demo/routine.md") == nil)`); err != nil {
		t.Fatal(err)
	}

	_, lPlain := makePlugin(plain)
	defer lPlain.Close()
	if err := lPlain.DoString(`local ok = magi.repo_write_file("routines/demo/routine.md", "bad")
		assert(ok == nil, "non-git repo write allowed")`); err != nil {
		t.Fatal(err)
	}
}
