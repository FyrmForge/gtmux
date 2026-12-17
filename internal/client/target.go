package client

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// target is a parsed machine:session[:%pane] argument. Current means no
// machine was named, so it is the machine the client is attached to.
type target struct {
	Machine machine
	Current bool
	Session string
	Pane    string
}

var paneSuffix = regexp.MustCompile(`:(%\d+)$`)

// parseTarget implements decision 4 of REMOTE_PLAN.md. localHas reports
// whether a local session has that exact name. sshHost allows an unlisted
// first part to be an ssh host (CLI only).
func parseTarget(s string, hosts []machine, localHas func(string) bool, sshHost bool) (target, error) {
	var t target
	if m := paneSuffix.FindStringSubmatch(s); m != nil {
		t.Pane = m[1]
		s = strings.TrimSuffix(s, ":"+m[1])
	}
	head, rest, hasColon := strings.Cut(s, ":")
	switch {
	case !hasColon:
		t.Current, t.Session = true, s
	case head == "local":
		t.Session = rest
	case findHost(hosts, head) != nil:
		if h := findHost(hosts, head); !h.Self {
			t.Machine = *h
		}
		t.Session = rest
	case localHas(s):
		t.Session = s
	case sshHost:
		if head == "" || strings.HasPrefix(head, "-") {
			return target{}, fmt.Errorf("bad host %q", head)
		}
		t.Machine = machine{Name: head, Host: head}
		t.Session = rest
	default:
		t.Current, t.Session = true, s
	}
	return t, nil
}

func findHost(hosts []machine, name string) *machine {
	for i := range hosts {
		if hosts[i].Name == name {
			return &hosts[i]
		}
	}
	return nil
}

// cliTarget resolves a command-line target to a machine and the session name
// on it. Without a ':' it is a plain local name and the config is not read.
func cliTarget(arg string) (machine, string, error) {
	m, name, _, err := cliTargetX(arg)
	return m, name, err
}

// cliTargetX is cliTarget that also says whether the argument named a machine
// (explicit), which beats new_session_host.
func cliTargetX(arg string) (m machine, name string, explicit bool, err error) {
	if !strings.Contains(arg, ":") {
		return machine{}, arg, false, nil
	}
	cfg, binds := config.LoadClient(config.ClientConfigPath())
	binds.Close()
	// Asks the local daemon directly and quietly: none running just means no.
	localHas := func(name string) bool {
		_, err := oneShotMode(machine{}, &proto.ClientMsg{HasSession: &proto.HasSessionRequest{Name: name}}, false)
		return err == nil
	}
	t, err := parseTarget(arg, cfg.Hosts, localHas, true)
	if err != nil {
		return machine{}, "", false, err
	}
	if t.Pane != "" {
		if t.Current { // a local session whose name happens to end like a pane id
			return machine{}, arg, false, nil
		}
		return machine{}, "", false, fmt.Errorf("%s: a pane is not a valid target here, name a session", arg)
	}
	return t.Machine, t.Session, !t.Current, nil
}

// cliNewHost is where a session made from the command line opens: the
// new_session_host machine, with "current" meaning this one. Inside a gtmux
// pane the command acts on the pane's own server as it always has.
func cliNewHost() machine {
	if inGtmuxPane() {
		return machine{}
	}
	cfg, binds := config.LoadClient(config.ClientConfigPath())
	binds.Close()
	return newHost(cfg.Hosts, cfg.NewSessionHost, machine{})
}

// newTarget is cliTarget for commands that create a session: a target that
// names a machine wins, else new_session_host decides.
func newTarget(arg string) (machine, string, error) {
	m, name, explicit, err := cliTargetX(arg)
	if err != nil || explicit {
		return m, name, err
	}
	return cliNewHost(), name, nil
}
