package client

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// Timings of a remote connection. Vars so tests can shrink them.
var (
	pingEvery  = 2 * time.Second
	lagAfter   = time.Second
	deadAfter  = 10 * time.Second
	cleanGrace = 2 * time.Second // how long ssh gets to exit by itself after EOF
	tickEvery  = time.Second     // repaint rate of the reconnecting notice
	backoffMin = time.Second
	backoffMax = 10 * time.Second
)

// isRemote reports whether m is reached over ssh.
func isRemote(m machine) bool { return !(m.Self || m == machine{}) }

// machineName is what the user sees for m.
func machineName(m machine) string {
	if m.Name != "" {
		return m.Name
	}
	return m.Host
}

// backoffFor is the pause before redial number n (1 is the first) of a link
// that keeps dropping at once.
func backoffFor(n int) time.Duration {
	d := backoffMin
	for i := 1; i < n && d < backoffMax; i++ {
		d = nextBackoff(d)
	}
	return d
}

// nextBackoff doubles d up to backoffMax.
func nextBackoff(d time.Duration) time.Duration { return min(d*2, backoffMax) }

// linkHealth is the watchdog's decision. lastRecv is when anything last came
// in from the far side, lag the slowest of the last round trip and the age of
// a ping still unanswered. Sending plays no part: a stuck write must not hide
// a dead link.
func linkHealth(now, lastRecv time.Time, lag time.Duration) (lagging, dead bool) {
	return lag > lagAfter, now.Sub(lastRecv) > deadAfter
}

// linkMon is what the decode loop, the pinger and the watchdog share for one
// remote connection. All fields are unix nanoseconds.
type linkMon struct {
	lastRecv atomic.Int64
	pingSent atomic.Int64 // oldest unanswered ping, 0 when none
	rtt      atomic.Int64 // last measured round trip
}

func (l *linkMon) recv(now time.Time) { l.lastRecv.Store(now.UnixNano()) }

// pinged records an outgoing ping and returns what to put in it.
func (l *linkMon) pinged(now time.Time) int64 {
	l.pingSent.CompareAndSwap(0, now.UnixNano())
	return now.UnixNano()
}

func (l *linkMon) ponged(sent int64, now time.Time) {
	l.rtt.Store(now.UnixNano() - sent)
	l.pingSent.Store(0)
}

func (l *linkMon) health(now time.Time) (lagging, dead bool) {
	lag := time.Duration(l.rtt.Load())
	if ps := l.pingSent.Load(); ps != 0 {
		lag = max(lag, now.Sub(time.Unix(0, ps)))
	}
	return linkHealth(now, time.Unix(0, l.lastRecv.Load()), lag)
}

var errDetached = errors.New("detached while disconnected")

// reconnect dials m in the background until it works, backing off between
// tries. paint shows the notice, about once per tickEvery. A closed quit means
// the user detached. Only a version or install problem stops it: those need a
// human, everything else (offline, login needed) may fix itself.
func reconnect(m machine, dialFn func(machine) (io.ReadWriteCloser, error), paint func(string), quit <-chan struct{}) (io.ReadWriteCloser, error) {
	return reconnectAfter(0, m, dialFn, paint, quit)
}

// reconnectAfter is reconnect that first waits wait before the first try, for a
// link that connected and then dropped again at once.
func reconnectAfter(wait time.Duration, m machine, dialFn func(machine) (io.ReadWriteCloser, error), paint func(string), quit <-chan struct{}) (io.ReadWriteCloser, error) {
	type result struct {
		conn io.ReadWriteCloser
		err  error
	}
	name := machineName(m)
	start := time.Now()
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	delay := backoffMin
	var res chan result // non-nil while a dial is in flight
	retryAt := time.Now().Add(wait)
	login, logins := false, 0
	for {
		if res == nil && !time.Now().Before(retryAt) {
			res = make(chan result, 1)
			go func(r chan result) {
				c, err := dialFn(m)
				r <- result{c, err}
			}(res)
		}
		if login {
			paint("login needed on " + name)
		} else {
			paint(fmt.Sprintf("reconnecting %s %ds", name, int(time.Since(start)/time.Second)))
		}
		select {
		case <-quit:
			if res != nil { // the dial ends by itself (dialTimeout); close what it returns
				go func(r chan result) {
					if x := <-r; x.conn != nil {
						x.conn.Close()
					}
				}(res)
			}
			return nil, errDetached
		case r := <-res:
			res = nil
			if r.err == nil {
				return r.conn, nil
			}
			var ve *VersionError
			var ni *NotInstalledError
			if errors.As(r.err, &ve) || errors.As(r.err, &ni) {
				return nil, r.err
			}
			var ln *LoginNeededError
			login = errors.As(r.err, &ln)
			if login { // failed logins can trip fail2ban: same slow pacing as the feeds
				logins++
				retryAt = time.Now().Add(backoffTo(feedLoginMin, feedLoginMax, logins))
				continue
			}
			logins = 0
			retryAt = time.Now().Add(delay)
			delay = nextBackoff(delay)
		case <-tick.C:
		}
	}
}
