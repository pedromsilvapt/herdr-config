package main

// The host's SSH agent, found again for every connection so an agent that
// restarts (or moves) doesn't break the relay.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// SSH_AUTH_SOCK as the host's login shell sets it, for an app started from
// a desktop launcher that never ran the profile. Asked once per process.
var loginShellAgent = sync.OnceValue(func() string {
	return loginShellValue("SSH_AUTH_SOCK")
})

// The login shell's PATH, for host tools an app started from a launcher
// can't find.
var loginShellPath = sync.OnceValue(func() string {
	return loginShellValue("PATH")
})

// One variable from the host's login shell ($SHELL -lc), or "".
func loginShellValue(name string) string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// printenv rather than $NAME: the same in sh, bash, zsh and fish.
	out, err := exec.CommandContext(ctx, shell, "-lc", "printenv "+name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

type agentSocket struct {
	Path    string   `json:"path"`
	Source  string   `json:"source"`
	Keys    int      `json:"keys"`
	Skipped []string `json:"skipped,omitempty"` // candidates passed over, and why
}

const agentProbeTimeout = time.Second

// Asks the agent at path for its identities (SSH_AGENTC_REQUEST_IDENTITIES)
// and returns how many it has. A socket file whose agent is gone (a stale
// GNOME keyring one, say) fails here instead of in the container.
func probeAgent(path string) (int, error) {
	if !isSocket(path) {
		return 0, errors.New("not a socket")
	}
	c, err := net.DialTimeout("unix", path, agentProbeTimeout)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) {
			err = op.Err
		}
		return 0, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(agentProbeTimeout))
	if _, err := c.Write([]byte{0, 0, 0, 1, 11}); err != nil {
		return 0, err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return 0, fmt.Errorf("no answer: %v", err)
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < 5 || n > 1<<20 {
		return 0, fmt.Errorf("bad answer length %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return 0, fmt.Errorf("short answer: %v", err)
	}
	if body[0] != 12 { // SSH_AGENT_IDENTITIES_ANSWER
		return 0, fmt.Errorf("answered with message type %d", body[0])
	}
	return int(binary.BigEndian.Uint32(body[1:5])), nil
}

type agentCand struct {
	source, path string
	explicit     bool // the config's: used even with no keys
}

// The first candidate whose agent has keys; else the first that answers.
// more is only called when first has no agent with keys.
func pickAgent(first []agentCand, more func() []agentCand) (agentSocket, error) {
	var skipped []string
	var empty *agentSocket
	for i, cs := range [][]agentCand{first, nil} {
		if i == 1 {
			cs = more()
		}
		for _, c := range cs {
			if c.path == "" {
				continue
			}
			keys, err := probeAgent(c.path)
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s %s: %v", c.source, c.path, err))
				continue
			}
			a := agentSocket{Path: c.path, Source: c.source, Keys: keys}
			if keys > 0 || c.explicit {
				a.Skipped = skipped
				return a, nil
			}
			skipped = append(skipped, fmt.Sprintf("%s %s: no keys", c.source, c.path))
			if empty == nil {
				empty = &a
			}
		}
	}
	if empty != nil {
		empty.Skipped = slices.DeleteFunc(skipped, func(s string) bool {
			return strings.HasPrefix(s, empty.Source+" "+empty.Path+":")
		})
		return *empty, nil
	}
	msg := "no SSH agent found on the host (set ssh.agentSocket in the herdr-dc config)"
	if len(skipped) > 0 {
		msg += "; tried " + strings.Join(skipped, "; ")
	}
	return agentSocket{}, errors.New(msg)
}

// Config, our own environment, the login shell's, then where the usual
// agents put theirs; each must answer, and one with keys wins.
func findAgent() (agentSocket, error) {
	var first []agentCand
	if p := config().SSH.AgentSocket; p != "" {
		first = append(first, agentCand{"config ssh.agentSocket", p, true})
	}
	first = append(first, agentCand{"$SSH_AUTH_SOCK", os.Getenv("SSH_AUTH_SOCK"), false})
	return pickAgent(first, func() []agentCand {
		// Only now pay for a login shell.
		cands := []agentCand{{"the login shell's SSH_AUTH_SOCK", loginShellAgent(), false}}
		if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
			cands = append(cands,
				agentCand{"GNOME gcr", filepath.Join(rt, "gcr/ssh"), false},
				agentCand{"GNOME keyring", filepath.Join(rt, "keyring/ssh"), false},
				agentCand{"systemd ssh-agent", filepath.Join(rt, "ssh-agent.socket"), false},
				agentCand{"OpenSSH ssh-agent", filepath.Join(rt, "openssh_agent"), false},
			)
		}
		if out, err := exec.Command("gpgconf", "--list-dirs", "agent-ssh-socket").Output(); err == nil {
			cands = append(cands, agentCand{"gpg-agent", strings.TrimSpace(string(out)), false})
		}
		if home, err := os.UserHomeDir(); err == nil {
			cands = append(cands, agentCand{"1Password", filepath.Join(home, ".1password/agent.sock"), false})
		}
		return cands
	})
}

func dialAgent() (net.Conn, error) {
	a, err := findAgent()
	if err != nil {
		return nil, err
	}
	return net.Dial("unix", a.Path)
}

// Whether the container side should get our agent: on in the config, and
// the container doesn't bring its own SSH_AUTH_SOCK.
func (c *Container) wantsSSHAgent() bool {
	if !config().SSH.Agent {
		return false
	}
	_, set := c.definedEnv()["SSH_AUTH_SOCK"]
	return !set
}

// `ssh setup <c>`: the host's known_hosts, when the container has ssh and no
// known_hosts of its own.
func sshSetup(id string) error {
	if !config().SSH.KnownHosts {
		return nil
	}
	home, _ := os.UserHomeDir()
	data, err := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	bin, err := ensure(id)
	if err != nil {
		return err
	}
	c, err := inspect(id)
	if err != nil {
		return err
	}
	out, err := userSh(id, c.remoteUser(), path.Dir(bin), string(data), `command -v ssh >/dev/null 2>&1 || { echo "not in the container; skipped"; exit 0; }
f=$HOME/.ssh/known_hosts
[ -e "$f" ] && { echo "already in the container; left alone"; exit 0; }
mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh" && cat > "$f.herdr-dc.tmp" && chmod 644 "$f.herdr-dc.tmp" && mv -f "$f.herdr-dc.tmp" "$f" && echo "copied to $f"`)
	if err != nil {
		return err
	}
	fmt.Println("ssh: known_hosts", out)
	return nil
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
