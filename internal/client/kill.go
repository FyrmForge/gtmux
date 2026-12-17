package client

import (
	"fmt"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// KillSession asks the server to tear down a named session without
// attaching to it.
func KillSession(target string) error {
	m, name, err := cliTarget(target)
	if err != nil {
		return err
	}
	if _, err := oneShotMode(m, &proto.ClientMsg{KillSession: &proto.KillSessionRequest{Name: name}}, isRemote(m)); err != nil {
		return err
	}
	fmt.Printf("killed session %s\n", target)
	return nil
}

// HasSession reports whether a session exists — nil if it does, an error
// otherwise (so the CLI can exit non-zero, tmux has-session's contract). Prints
// nothing: it's a scripting test.
func HasSession(target string) error {
	offerInstall = false // a script test never asks anything
	m, name, err := cliTarget(target)
	if err != nil {
		return err
	}
	_, err = oneShotMode(m, &proto.ClientMsg{HasSession: &proto.HasSessionRequest{Name: name}}, isRemote(m))
	return err
}
