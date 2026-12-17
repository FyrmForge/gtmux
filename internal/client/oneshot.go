package client

import (
	"encoding/gob"
	"fmt"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// KillServer shuts the whole daemon down (`gtmux kill-server`). The server
// exits immediately after acking, so a closed connection (no ack read back)
// is success, not failure — only a failure to connect is an error.
func KillServer() error {
	conn, err := dial(machine{})
	if err != nil {
		return err
	}
	defer conn.Close()
	return gob.NewEncoder(conn).Encode(&proto.ClientMsg{KillServer: &proto.KillServerRequest{}})
}

// Upgrade asks the running daemon to re-exec into the currently installed
// binary, keeping every session and pane process alive.
func Upgrade() error {
	_, err := oneShot(machine{}, &proto.ClientMsg{Upgrade: &proto.UpgradeRequest{}})
	return err
}

// Command executes one command-mode command in a session from outside
// (`gtmux run <session> <command...>`).
func Command(session string, args []string) (string, error) {
	return commandOn(machine{}, session, args)
}

// RunOn is Command for a command-line target, which may name another machine.
func RunOn(target string, args []string) (string, error) {
	m, session, err := cliTarget(target)
	if err != nil {
		return "", err
	}
	return commandOn(m, session, args)
}

func commandOn(m machine, session string, args []string) (string, error) {
	ack, err := oneShotMode(m, &proto.ClientMsg{Command: &proto.CommandRequest{Session: session, Args: args}}, isRemote(m))
	if err != nil {
		return "", err
	}
	return ack.Out, nil
}

// oneShot sends a single request that expects a single Ack reply, for
// requests that don't attach a terminal to a session (kill/rename/...).
func oneShot(m machine, msg *proto.ClientMsg) (*proto.Ack, error) {
	return oneShotMode(m, msg, false)
}

// oneShotMode is oneShot, interactive when the ssh login may prompt (CLI use,
// before anything owns the terminal).
func oneShotMode(m machine, msg *proto.ClientMsg, interactive bool) (*proto.Ack, error) {
	reply, err := oneShotReplyMode(m, msg, interactive)
	if err != nil {
		return nil, err
	}
	return reply.Ack, nil
}

// oneShotReply is oneShot returning the whole reply, for requests whose answer
// rides alongside the Ack (Workspace).
func oneShotReply(m machine, msg *proto.ClientMsg) (*proto.ServerMsg, error) {
	return oneShotReplyMode(m, msg, false)
}

// oneShotReplyMode always waits for the reply: closing an ssh connection kills
// ssh at once, so a request that is sent and abandoned can be lost.
func oneShotReplyMode(m machine, msg *proto.ClientMsg, interactive bool) (*proto.ServerMsg, error) {
	conn, err := dialMode(m, interactive)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := gob.NewEncoder(conn).Encode(msg); err != nil {
		return nil, err
	}

	var reply proto.ServerMsg
	if err := gob.NewDecoder(conn).Decode(&reply); err != nil {
		return nil, err
	}
	if reply.Ack == nil {
		return nil, fmt.Errorf("unexpected server reply")
	}
	if !reply.Ack.Ok {
		return nil, fmt.Errorf("%s", reply.Ack.Err)
	}
	return &reply, nil
}
