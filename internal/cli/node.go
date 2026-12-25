package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/yangtau/ssh-tunnel/internal/config"
	"github.com/yangtau/ssh-tunnel/internal/service"
	"github.com/yangtau/ssh-tunnel/internal/wire"
)

func (a *app) nameCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "name [name]",
		Short: "Show or change this machine's name",
		Long: `Show this machine's name and id, or change its name. Other machines
reach this one as <name>.gst. The name defaults to the host name. Names
need not be unique; ids are, and tell apart machines with the same name.`,
		Example: "  gst name\n  gst name laptop",
		Args:    a.args(0, 1),
		RunE: run(func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if err := config.ValidateName(args[0]); err != nil {
					return &usageError{err}
				}
			}
			node, err := a.updateNode(cmd.Context(), func(n *config.Node) {
				if len(args) == 1 {
					n.Name = args[0]
				}
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(a.stdout, "This machine is %s (%s).\n", node.Name, node.ID)
			return nil
		}),
	}
}

func (a *app) relayCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "relay [on|off]",
		Short: "Show or change whether this machine relays for the others",
		Long: `Show whether this machine is a relay, or make it one, or stop it being
one. Two machines that find no direct path to each other send through a
relay that both reach directly, over UDP, which is faster and steadier
than along the SSH links. The relay sees only what WireGuard encrypted.

A relay carries the traffic of other machines, so gst makes none by
itself. Pick machines that are always on and that the others reach from
anywhere: with a public address, or with gst's UDP port, 15355, open in
the firewall. Several machines can be relays; two machines use the one
with the shortest way through it.`,
		Example: "  gst relay\n  gst relay on",
		Args:    a.args(0, 1),
		RunE: run(func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "on" && args[0] != "off" {
				return usage("%q is neither on nor off", args[0])
			}
			node, err := a.updateNode(cmd.Context(), func(n *config.Node) {
				if len(args) == 1 {
					n.Relay = args[0] == "on"
				}
			})
			if err != nil {
				return err
			}
			if node.Relay {
				fmt.Fprintln(a.stdout, "This machine is a relay: machines with no direct path to each other, or a poor one, send through it.")
			} else {
				fmt.Fprintln(a.stdout, "This machine is no relay. Make it one with `gst relay on`.")
			}
			return nil
		}),
	}
}

// updateNode changes this machine's node with fn, applies a change, and
// returns the node.
func (a *app) updateNode(ctx context.Context, fn func(*config.Node)) (config.Node, error) {
	var node, before config.Node
	err := a.update(func(f *config.File) error {
		if f.Node == nil {
			f.Node = &config.Node{ID: config.NewNodeID(), Name: config.DefaultNodeName()}
		}
		before = *f.Node
		fn(f.Node)
		node = *f.Node
		return nil
	})
	if err != nil || node == before {
		return node, err
	}
	return node, a.sync(ctx)
}

func (a *app) upCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Start gst on this machine and put it on the network",
		Long: `Start gst in the background, now and at every login, and put this
machine on the network. Other machines can link to this one only after
this. Run it on each machine, and again after upgrading gst or gst down;
on a machine that is up it changes nothing. It also links this gst to
~/.local/state/gst/bin/gst, which the other machines' links run.

The network interface needs a small system service, the network helper,
which takes root to install. When it is missing or out of date, gst says
what sudo would run and what that changes, and asks first. Without a
terminal gst does not ask, and only says so.`,
		Example: `  gst up
  gst up --yes   # do not ask; gst still says what it runs`,
		Args: a.args(0, 0),
		RunE: run(func(cmd *cobra.Command, _ []string) error {
			if err := a.update(func(f *config.File) error { f.Down = false; return nil }); err != nil {
				return err
			}
			if err := a.sync(cmd.Context()); err != nil {
				return err
			}
			f, err := a.load()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.stdout, "gst is up. This machine is %s (%s).\n", f.Node.Name, shortID(f.Node.ID))
			return a.joinNetwork(yes)
		}),
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask before running sudo; gst still says what it runs")
	return cmd
}

func (a *app) downCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "down",
		Short: "Stop gst on this machine and take it off the network",
		Long: `Undo gst up: stop gst, so that links stop and other machines cannot link
to this one, and remove the network helper, with the interface, routes,
and names. The configuration stays, with this machine's gst IP, links,
and exposed ports; gst up starts it all again.`,
		Args: a.args(0, 0),
		RunE: run(func(cmd *cobra.Command, _ []string) error {
			if err := a.update(func(f *config.File) error { f.Down = true; return nil }); err != nil {
				return err
			}
			if err := a.sync(cmd.Context()); err != nil {
				return err
			}
			fmt.Fprintln(a.stdout, "gst is down. Start it again with `gst up`.")
			return a.leaveNetwork(yes)
		}),
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask if removing the network helper takes sudo; gst still says what it runs")
	return cmd
}

// tellSeen copies the daemon's Hello, the first frame of r, to w, and adds
// where the SSH connection came from to it (wire.Hello.Seen): sshd tells
// only its session, in SSH_CONNECTION, whose value is connection. The
// machine that opened the link learns its address from it, as this one
// sees it. Without that address the Hello passes as it is.
func tellSeen(w io.Writer, r io.Reader, connection string) error {
	var hello json.RawMessage
	if err := wire.ReadFrame(r, &hello); err != nil {
		return err
	}
	client, _, _ := strings.Cut(connection, " ")
	var fields map[string]json.RawMessage
	if addr, err := netip.ParseAddr(client); err == nil && json.Unmarshal(hello, &fields) == nil && fields != nil {
		fields["seen"], _ = json.Marshal(addr.Unmap().String())
		return wire.WriteFrame(w, fields)
	}
	return wire.WriteFrame(w, hello)
}

// notUp is how a machine refuses a link until someone runs gst up there,
// in the words of the machine that the link comes from, which reads it.
const notUp = "gst is not up on that machine"

// peerBridgeCommand connects its standard input and output to the gst
// daemon on this machine. Another machine's daemon runs it over SSH to
// link with this one.
func (a *app) peerBridgeCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "peer-bridge",
		Short:  "Connect standard input and output to the gst daemon",
		Long:   "Connect standard input and output to the gst daemon on this machine, for another machine's gst, which runs this command over SSH to link with this one, and tell it the address that its SSH connection came from. It refuses unless someone ran gst up here. The daemon restarts first if it stopped, or runs another gst.",
		Hidden: true,
		Args:   a.args(0, 0),
		RunE: run(func(cmd *cobra.Command, _ []string) error {
			f, err := a.load()
			if err != nil {
				return err
			}
			// Another machine never sets up gst here: that is for a person
			// on this one.
			if f.Down || f.Node == nil {
				return errors.New(notUp + "; run `gst up` there")
			}
			if err := a.sync(cmd.Context()); err != nil {
				return err
			}
			socket, err := service.Socket()
			if err != nil {
				return err
			}
			var d net.Dialer
			conn, err := d.DialContext(cmd.Context(), "unix", socket)
			if err != nil {
				return errNoDaemon
			}
			defer conn.Close()
			done := make(chan struct{}, 2)
			go func() {
				io.Copy(conn, os.Stdin)
				conn.(*net.UnixConn).CloseWrite()
				done <- struct{}{}
			}()
			go func() {
				if tellSeen(os.Stdout, conn, os.Getenv("SSH_CONNECTION")) == nil {
					io.Copy(os.Stdout, conn)
				}
				done <- struct{}{}
			}()
			// The link ends when either side ends.
			<-done
			return nil
		}),
	}
}
