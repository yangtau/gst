package sshconn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// startAgent serves an ssh-agent that holds keys, and returns its socket.
func startAgent(t *testing.T, keys ...ed25519.PrivateKey) string {
	t.Helper()
	// A short path, as Unix socket paths are limited.
	dir, err := os.MkdirTemp("", "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	keyring := agent.NewKeyring()
	for _, key := range keys {
		if err := keyring.Add(agent.AddedKey{PrivateKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				agent.ServeAgent(keyring, conn)
			}()
		}
	}()
	return socket
}

// agentServer is a server that accepts only the key of an agent, and
// options without a usable identity file but with that agent.
func agentServer(t *testing.T) (*testServer, ed25519.PrivateKey) {
	t.Helper()
	s := startServer(t)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	s.authKey = signer.PublicKey()
	s.opts.IdentityFiles = []string{filepath.Join(t.TempDir(), "id_ed25519")}
	s.opts.IdentityAgent = startAgent(t, key)
	return s, key
}

func TestAgent(t *testing.T) {
	s, key := agentServer(t)
	dialServer(t, s).Close()
	if err := Try(context.Background(), s.opts); err != nil {
		t.Fatalf("Try = %v", err)
	}
	if err := Check(s.opts); err != nil {
		t.Fatalf("Check = %v", err)
	}

	// With IdentitiesOnly, the agent's key counts once an identity file
	// names it, by its public key next to it.
	s.opts.IdentitiesOnly = true
	if c, err := Dial(context.Background(), s.opts); err == nil {
		c.Close()
		t.Fatal("IdentitiesOnly offered a key that no identity file names")
	}
	var ce *CheckError
	if err := Check(s.opts); !errors.As(err, &ce) || !strings.Contains(ce.Problem, "holds none of the keys that IdentityFile names") {
		t.Fatalf("Check = %v", err)
	}
	public, _ := ssh.NewPublicKey(key.Public())
	writeFile(t, s.opts.IdentityFiles[0]+".pub", string(ssh.MarshalAuthorizedKey(public)))
	dialServer(t, s).Close()
}

func TestAgentProblems(t *testing.T) {
	s, _ := agentServer(t)
	for name, tt := range map[string]struct {
		socket  string
		problem string
	}{
		"no keys":   {startAgent(t), "holds no keys"},
		"no answer": {filepath.Join(t.TempDir(), "missing"), "does not answer"},
	} {
		t.Run(name, func(t *testing.T) {
			s.opts.IdentityAgent = tt.socket
			var ce *CheckError
			if err := Check(s.opts); !errors.As(err, &ce) || !strings.Contains(ce.Problem, "the agent at "+tt.socket+" "+tt.problem) || !strings.Contains(ce.Hint, "ssh-agent") {
				t.Fatalf("Check = %v", err)
			}
			if c, err := Dial(context.Background(), s.opts); err == nil || err.Error() != "no usable identity" {
				if c != nil {
					c.Close()
				}
				t.Fatalf("Dial = %v", err)
			}
		})
	}
}
