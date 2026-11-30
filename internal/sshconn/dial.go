package sshconn

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// newClientConfig authenticates with every usable identity and verifies
// the server strictly against the known_hosts files. close ends the
// connection to the agent once the login is over.
func newClientConfig(opts Options) (config *ssh.ClientConfig, close func(), err error) {
	signers, close := allSigners(opts)
	if len(signers) == 0 {
		return nil, nil, errors.New("no usable identity")
	}
	hostKeyCallback, _, err := loadKnownHosts(opts.KnownHostsFiles)
	if err != nil {
		close()
		return nil, nil, errors.New("known hosts load failed")
	}
	return &ssh.ClientConfig{
		User:              opts.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: knownHostKeyAlgorithms(hostKeyCallback, opts.Server),
	}, close, nil
}

// allSigners returns the keys to offer: those of the usable identity
// files, then the agent's. The agent's sign over the connection to it,
// which close ends.
func allSigners(opts Options) (signers []ssh.Signer, close func()) {
	for _, id := range loadIdentities(opts.IdentityFiles) {
		if id.signer != nil {
			signers = append(signers, id.signer)
		}
	}
	fromAgent, conn, _ := agentSigners(opts)
	if conn == nil {
		return signers, func() {}
	}
	return append(signers, fromAgent...), func() { conn.Close() }
}

// agentSigners returns the keys of the agent at opts.IdentityAgent, with
// IdentitiesOnly only those that the identity files name, and the
// connection that they sign over, which the caller closes. Without keys,
// it returns no connection, and problem says why, unless there is no agent.
func agentSigners(opts Options) (signers []ssh.Signer, conn net.Conn, problem string) {
	if opts.IdentityAgent == "" {
		return nil, nil, ""
	}
	conn, err := net.DialTimeout("unix", opts.IdentityAgent, opts.ConnectTimeout)
	if err != nil {
		return nil, nil, "does not answer"
	}
	// Signing may wait for the user to confirm; the login waits as long.
	conn.SetDeadline(time.Now().Add(opts.ConnectTimeout))
	all, err := agent.NewClient(conn).Signers()
	if err != nil {
		conn.Close()
		return nil, nil, "does not answer"
	}
	named := namedKeys(opts.IdentityFiles)
	for _, s := range all {
		if !opts.IdentitiesOnly || named[string(s.PublicKey().Marshal())] {
			signers = append(signers, s)
		}
	}
	switch {
	case len(signers) > 0:
		return signers, conn, ""
	case opts.IdentitiesOnly && len(all) > 0:
		problem = "holds none of the keys that IdentityFile names"
	default:
		problem = "holds no keys"
	}
	conn.Close()
	return nil, nil, problem
}

// namedKeys returns the public keys that the identity files name, as ssh
// finds them for IdentitiesOnly: in the file, a private or public key, or
// in the file with .pub added.
func namedKeys(paths []string) map[string]bool {
	keys := map[string]bool{}
	for _, path := range paths {
		for _, file := range []string{path, path + ".pub"} {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			if key, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
				keys[string(key.Marshal())] = true
			} else if signer, err := ssh.ParsePrivateKey(data); err == nil {
				keys[string(signer.PublicKey().Marshal())] = true
			}
		}
	}
	return keys
}

// identity is a candidate private key file. Exactly one of signer and
// problem is set.
type identity struct {
	path    string
	signer  ssh.Signer
	problem string
}

func loadIdentities(paths []string) []identity {
	ids := make([]identity, 0, len(paths))
	for _, path := range paths {
		id := identity{path: path}
		key, err := os.ReadFile(path)
		var missing *ssh.PassphraseMissingError
		switch {
		case errors.Is(err, fs.ErrNotExist):
			id.problem = "missing"
		case err != nil:
			id.problem = "unreadable"
		default:
			id.signer, err = ssh.ParsePrivateKey(key)
			switch {
			case errors.As(err, &missing):
				id.problem = "passphrase-protected"
			case err != nil:
				id.problem = "unsupported key"
			}
		}
		ids = append(ids, id)
	}
	return ids
}

// loadKnownHosts reads the existing files among paths and returns them.
func loadKnownHosts(paths []string) (ssh.HostKeyCallback, []string, error) {
	var existing []string
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			existing = append(existing, path)
		}
	}
	if len(existing) == 0 {
		return nil, nil, errors.New("no known_hosts file exists")
	}
	callback, err := knownhosts.New(existing...)
	if err != nil {
		return nil, existing, err
	}
	return callback, existing, nil
}

// knownHostKeyAlgorithms returns the algorithms of the host keys recorded for
// address, so that the server presents one of them. Otherwise x/crypto/ssh
// negotiates by its own preference, which starts with ECDSA, and a server
// recorded only by its ED25519 key fails verification as a key mismatch.
func knownHostKeyAlgorithms(callback ssh.HostKeyCallback, address string) []string {
	var keyErr *knownhosts.KeyError
	if !errors.As(callback(address, &net.TCPAddr{}, unknownKey{}), &keyErr) {
		return nil
	}
	var algorithms []string
	for _, known := range keyErr.Want {
		if keyType := known.Key.Type(); keyType == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			algorithms = append(algorithms, keyType)
		}
	}
	return algorithms
}

// unknownKey matches no known_hosts entry, so checking it makes the callback
// report every key recorded for the host.
type unknownKey struct{}

func (unknownKey) Type() string                        { return "" }
func (unknownKey) Marshal() []byte                     { return nil }
func (unknownKey) Verify([]byte, *ssh.Signature) error { return errors.New("unknown key") }

// dial opens an SSH client connection, and says how long its steps took.
// timeout bounds both the TCP connect and the SSH handshake; cancelling
// ctx aborts the handshake or, later, closes the established connection.
func dial(ctx context.Context, address string, clientConfig *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, []step, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	// The dialer asks for the first socket once the name is resolved.
	var resolved atomic.Int64
	dialer := net.Dialer{ControlContext: func(context.Context, string, string, syscall.RawConn) error {
		resolved.CompareAndSwap(0, time.Now().UnixNano())
		return nil
	}}
	conn, err := dialer.DialContext(dialCtx, "tcp", address)
	switch {
	case err != nil && resolved.Load() == 0:
		return nil, nil, errors.New("the name did not resolve")
	case err != nil:
		return nil, nil, errors.New("TCP connection failed")
	}
	connected := time.Now()
	dns := time.Unix(0, resolved.Load()).Sub(start)
	stopClosing := closeOnDone(ctx, conn)

	deadline, _ := dialCtx.Deadline()
	conn.SetDeadline(deadline)
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, clientConfig)
	switch {
	case err != nil:
		err = errors.New("SSH handshake failed")
	case dialCtx.Err() != nil:
		err = errors.New("SSH handshake timed out")
	}
	if err != nil {
		stopClosing()
		conn.Close()
		return nil, nil, err
	}
	conn.SetDeadline(time.Time{})

	client := ssh.NewClient(sshConn, channels, requests)
	go func() {
		client.Wait()
		stopClosing()
	}()
	return client, []step{{"DNS", dns}, {"TCP", connected.Sub(start) - dns}, {"SSH", time.Since(connected)}}, nil
}
