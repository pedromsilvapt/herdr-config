package main

import (
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake agent at a temp socket. keys < 0: accept and never answer.
func fakeAgent(t *testing.T, keys int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent.sock")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req [5]byte
				if _, err := io.ReadFull(c, req[:]); err != nil || keys < 0 {
					time.Sleep(3 * agentProbeTimeout)
					return
				}
				body := []byte{12, 0, 0, 0, 0}
				binary.BigEndian.PutUint32(body[1:], uint32(keys))
				for i := 0; i < keys; i++ {
					body = append(body, 0, 0, 0, 1, 'k', 0, 0, 0, 1, 'c')
				}
				msg := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
				c.Write(append(msg, body...))
			}(c)
		}
	}()
	return p
}

// A socket file nobody listens on: connections are refused.
func deadAgent(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dead.sock")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if !isSocket(p) {
		t.Fatal("dead socket file is gone")
	}
	return p
}

func cands(paths ...string) []agentCand {
	var cs []agentCand
	for i, p := range paths {
		cs = append(cs, agentCand{source: string(rune('a' + i)), path: p})
	}
	return cs
}

func TestProbeAgent(t *testing.T) {
	if n, err := probeAgent(fakeAgent(t, 2)); err != nil || n != 2 {
		t.Errorf("keyed: %d, %v", n, err)
	}
	if n, err := probeAgent(fakeAgent(t, 0)); err != nil || n != 0 {
		t.Errorf("empty: %d, %v", n, err)
	}
	if _, err := probeAgent(deadAgent(t)); err == nil {
		t.Error("dead: no error")
	}
	start := time.Now()
	if _, err := probeAgent(fakeAgent(t, -1)); err == nil {
		t.Error("silent: no error")
	}
	if d := time.Since(start); d > 2*agentProbeTimeout {
		t.Errorf("silent: took %v", d)
	}
	if _, err := probeAgent(filepath.Join(t.TempDir(), "nothing")); err == nil {
		t.Error("missing: no error")
	}
}

func TestPickAgent(t *testing.T) {
	dead, empty, keyed := deadAgent(t), fakeAgent(t, 0), fakeAgent(t, 1)
	none := func() []agentCand { return nil }

	a, err := pickAgent(cands(dead, keyed), none)
	if err != nil || a.Path != keyed || a.Keys != 1 || len(a.Skipped) != 1 || !strings.Contains(a.Skipped[0], dead) {
		t.Errorf("dead then keyed: %+v, %v", a, err)
	}

	a, err = pickAgent(cands(empty), func() []agentCand { return cands(keyed) })
	if err != nil || a.Path != keyed {
		t.Errorf("empty then keyed in more: %+v, %v", a, err)
	}

	a, err = pickAgent(cands(dead, empty), func() []agentCand { return cands(dead) })
	if err != nil || a.Path != empty || a.Keys != 0 || len(a.Skipped) != 2 {
		t.Errorf("only empty: %+v, %v", a, err)
	}

	explicit := []agentCand{{"config", empty, true}, {"env", keyed, false}}
	if a, err = pickAgent(explicit, none); err != nil || a.Path != empty {
		t.Errorf("explicit empty: %+v, %v", a, err)
	}

	explicit = []agentCand{{"config", dead, true}, {"env", keyed, false}}
	if a, err = pickAgent(explicit, none); err != nil || a.Path != keyed {
		t.Errorf("explicit dead: %+v, %v", a, err)
	}

	if _, err = pickAgent(cands(dead, ""), func() []agentCand { return cands(dead) }); err == nil || !strings.Contains(err.Error(), dead) {
		t.Errorf("all dead: %v", err)
	}

	called := false
	if a, err = pickAgent(cands(keyed), func() []agentCand { called = true; return nil }); err != nil || a.Path != keyed || called {
		t.Errorf("keyed first: %+v, %v, more called %v", a, err, called)
	}
}
