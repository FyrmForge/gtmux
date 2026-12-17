package client

import (
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// Proxy is `gtmux proxy`: the far end of an ssh connection. It makes sure the
// local daemon runs, announces the wire version, hands over this machine's
// environment, then pipes stdin/stdout to the daemon until either side closes.
// Nothing but the handshake line and the daemon's bytes may reach stdout.
func Proxy() error {
	if err := ensureServer(); err != nil {
		return err
	}
	conn, err := net.Dial("unix", proto.SockPath())
	if err != nil {
		return fmt.Errorf("connect to gtmux server: %w", err)
	}
	defer conn.Close()
	// Announce the lower of this binary's version and the daemon's: a daemon
	// older than the installed binary would drop the connection on ProxyEnv.
	ver := min(proto.Version, daemonVersion())
	if _, err := fmt.Fprintf(os.Stdout, "%s%d\n", handshakePrefix, ver); err != nil {
		return err
	}
	if ver != proto.Version {
		return nil // the client reads the mismatch and hangs up
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	// A one-shot encoder: the peer's own gob stream follows on a new decoder.
	if err := gob.NewEncoder(conn).Encode(&proto.ClientMsg{ProxyEnv: &proto.ProxyEnv{Env: env}}); err != nil {
		return err
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(conn, os.Stdin); done <- struct{}{} }()
	go func() { io.Copy(os.Stdout, conn); done <- struct{}{} }()
	<-done
	return nil
}

// probeTimeout bounds the daemon version question.
var probeTimeout = 2 * time.Second

// daemonVersion asks the local daemon which wire version it speaks. 0 when it
// does not answer in time: a daemon that predates the question hangs up.
func daemonVersion() int {
	conn, err := net.DialTimeout("unix", proto.SockPath(), probeTimeout)
	if err != nil {
		return 0
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(probeTimeout))
	if gob.NewEncoder(conn).Encode(&proto.ClientMsg{Caps: &proto.CapsRequest{}}) != nil {
		return 0
	}
	var reply proto.ServerMsg
	if gob.NewDecoder(conn).Decode(&reply) != nil || reply.Ack == nil || !reply.Ack.Ok {
		return 0
	}
	n, _ := strconv.Atoi(reply.Ack.Out)
	return n
}
