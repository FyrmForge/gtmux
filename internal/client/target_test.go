package client

import "testing"

func TestParseTarget(t *testing.T) {
	hosts := []machine{
		{Name: "devbox", Host: "devbox.example.net"},
		{Name: "me", Host: "me", Self: true},
	}
	local := map[string]bool{"a:b": true, "devbox:old": true}
	has := func(n string) bool { return local[n] }
	tests := []struct {
		in      string
		sshHost bool
		want    target
		wantErr bool
	}{
		{in: "api", want: target{Current: true, Session: "api"}},
		{in: "sess:%7", want: target{Current: true, Session: "sess", Pane: "%7"}},
		{in: "devbox:api", want: target{Machine: hosts[0], Session: "api"}},
		{in: "devbox:api:%7", want: target{Machine: hosts[0], Session: "api", Pane: "%7"}},
		{in: "local:api", want: target{Session: "api"}},
		{in: "a:b", want: target{Session: "a:b"}},
		{in: "a:b:%3", want: target{Session: "a:b", Pane: "%3"}},
		{in: "devbox:old", want: target{Machine: hosts[0], Session: "old"}},
		{in: "me:api", want: target{Session: "api"}},
		{in: "other:api", sshHost: true, want: target{Machine: machine{Name: "other", Host: "other"}, Session: "api"}},
		{in: "other:api", want: target{Current: true, Session: "other:api"}},
		{in: "-oProxyCommand=x:api", sshHost: true, wantErr: true},
	}
	for _, tc := range tests {
		got, err := parseTarget(tc.in, hosts, has, tc.sshHost)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("parseTarget(%q, ssh=%v) = %+v, %v; want %+v, err=%v", tc.in, tc.sshHost, got, err, tc.want, tc.wantErr)
		}
	}
}
