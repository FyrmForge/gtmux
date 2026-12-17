package client

import (
	"fmt"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// RenameSession asks the server to rename a session.
// oldTarget may name another machine; the new name is plain, on that machine.
func RenameSession(oldTarget, newName string) error {
	m, oldName, err := cliTarget(oldTarget)
	if err != nil {
		return err
	}
	if _, err := oneShotMode(m, &proto.ClientMsg{RenameSession: &proto.RenameSessionRequest{Old: oldName, New: newName}}, isRemote(m)); err != nil {
		return err
	}
	fmt.Printf("renamed session %s -> %s\n", oldTarget, newName)
	return nil
}
