package lua

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
