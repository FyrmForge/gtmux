package client

import (
	"encoding/gob"
	"fmt"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// List asks the server for its live sessions and prints them, one per line.
// target "devbox:" lists that machine; "" is the local one.
func List(target string) error {
	m, _, err := cliTarget(target)
	if err != nil {
		return err
	}
	sessions, err := listSessionsMode(m, isRemote(m))
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Println("no sessions")
		return nil
	}
	for _, s := range sessions {
		fmt.Printf("%s: %d windows\n", s.Name, s.Windows)
	}
	return nil
}

// listSessions asks the server for its live sessions.
func listSessions(m machine) ([]proto.SessionInfo, error) { return listSessionsMode(m, false) }

func listSessionsMode(m machine, interactive bool) ([]proto.SessionInfo, error) {
	conn, err := dialMode(m, interactive)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := gob.NewEncoder(conn).Encode(&proto.ClientMsg{List: &proto.ListRequest{}}); err != nil {
		return nil, err
	}
	var msg proto.ServerMsg
	if err := gob.NewDecoder(conn).Decode(&msg); err != nil {
		return nil, err
	}
	if msg.SessionList == nil {
		return nil, fmt.Errorf("unexpected server reply")
	}
	return msg.SessionList.Sessions, nil
}
