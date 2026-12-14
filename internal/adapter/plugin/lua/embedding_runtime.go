package lua

import (
	_ "embed"

	lua "github.com/yuin/gopher-lua"
)

// Shared provisioning is compiled into the host. Never load workspace Lua or
// enable require. Network, command and process bridges still check the caller.
//
//go:embed embedding_runtime.lua
var embeddingRuntime string

func bridgeEmbeddingRuntime(L *lua.LState) int {
	flag := L.CheckFunction(1)
	fn, err := L.LoadString(embeddingRuntime)
	if err != nil {
		L.RaiseError("embedding runtime: %v", err)
	}
	L.Push(fn)
	L.Push(flag)
	L.Call(1, 1)
	return 1
}
