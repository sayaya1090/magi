package main

import (
	"context"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/identity"
)

// reachA2A finds a companion's A2A endpoint for hand_off (stage 3 of
// docs/proposals/a2a-companion-delegation-2026-12-08.md).
//
// (nil, nil) means no endpoint, because nothing says where one is. hand_off then says what is
// missing and sends nothing: since the cutover there is no older way to fall back to. Where it is
// looked for, in order:
//
//   - a companion on this machine: the URL its record advertises (daemon.Info.A2A), and failing that
//     the loopback door's address in fleet-listen.addr. The door there presents this machine's own
//     key, and so does this side (D2), so the pin is this machine's fingerprint.
//   - a companion on an admitted machine with an address: that address's /a2a/, pinned to the key
//     that was admitted for it.
//
// A machine reached only over ssh has no endpoint. Work is not handed over ssh any more (5.2), and
// the asker is told that machine has to open --fleet-listen and be admitted with its address.
func reachA2A(_ context.Context, host, socket string) (*a2a.Client, error) {
	cfg := configDirOf()
	return a2aEndpoint(cfg, thisHost(), host, socket)
}

// a2aEndpoint is reachA2A with the configuration directory and this machine's name given.
func a2aEndpoint(cfg, self, host, socket string) (*a2a.Client, error) {
	if answersHere(host, socket) {
		url := ""
		if in, err := daemon.Published(socket); err == nil {
			url = in.A2A
		}
		if url == "" {
			if addr := a2aLoopbackAddr(cfg); addr != "" {
				url = "https://" + addr + a2aPath + a2aName(socket)
			}
		}
		if url == "" {
			return nil, nil
		}
		id, err := identity.Load(cfg, self)
		if err != nil {
			return nil, err
		}
		return a2a.NewClient(url, id.Cert, id.Fingerprint(), identity.FingerprintOf), nil
	}
	peer, ok := peerFor(cfg, host)
	if !ok {
		return nil, nil
	}
	id, err := identity.Load(cfg, self)
	if err != nil {
		return nil, err
	}
	return a2a.NewClient("https://"+peer.Addr+a2aPath+a2aName(socket), id.Cert, peer.Fingerprint, identity.FingerprintOf), nil
}
