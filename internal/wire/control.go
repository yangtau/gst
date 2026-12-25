package wire

import "time"

// Methods of control connections.
const (
	MethodStatus   = "daemon.status" // no params; returns Status
	MethodReload   = "daemon.reload" // no params; returns Status after syncing with the configuration
	MethodTopology = "mesh.topology" // no params; returns Topology
	// MethodNodeStatus ("mesh.status") takes NodeParams and returns the
	// Status of that node's daemon, asked through the mesh.
	MethodNodeStatus = "mesh.status"
	// MethodPing ("mesh.ping") takes NodeParams, calls ping on that
	// node through the mesh, and returns Ping.
	MethodPing = "mesh.ping"
	// MethodRemove ("mesh.remove") takes NodeParams, removes that node
	// from the network, and returns Removal.
	MethodRemove = "mesh.remove"
	// MethodSubnet ("mesh.subnet") takes SubnetParams and makes it the
	// subnet of the whole network; it returns nothing.
	MethodSubnet = "mesh.subnet"
	// MethodNetPing ("net.ping") takes NetPingParams and returns NetPing: a
	// packet to that node and back over the virtual network.
	MethodNetPing = "net.ping"
	// MethodDirect ("mesh.direct") takes NodeParams and returns
	// DirectReport.
	MethodDirect = "mesh.direct"
	// MethodLog ("daemon.log") takes NodeParams and returns Log: the end
	// of this daemon's log when Node is empty, and else of that node's,
	// asked through the mesh.
	MethodLog = "daemon.log"
	// MethodNetwork ("daemon.network") takes no params and returns
	// nothing: the system said that this machine's network changed, and
	// the daemon looks at it at once rather than at its next look. A
	// phone's app says so, where gst cannot hear it from the system.
	MethodNetwork = "daemon.network"
)

// Log is the end of a daemon's log, its latest lines, as the daemon
// keeps them since it started. Like the log, it names no servers, users,
// or addresses.
type Log struct {
	Text string `json:"text"`
}

// Link states reported by the daemon.
const (
	StateConnecting = "connecting" // connecting over SSH or starting the peer session
	StateRunning    = "running"    // the peer session is up
	StateDown       = "down"       // failed; waiting to retry
)

// Status describes the daemon, its configuration, and what it runs.
type Status struct {
	Software string        `json:"software"`
	Build    string        `json:"build"`
	PID      int           `json:"pid"`
	Config   string        `json:"config"`
	Node     NodeInfo      `json:"node"`
	Links    []LinkState   `json:"links"`
	Exposes  []ExposeState `json:"exposes,omitempty"`
	Net      *NetState     `json:"net,omitempty"` // nil while this daemon cannot run the network
	// Removed says that this node was removed from the network.
	Removed *Removed `json:"removed,omitempty"`
}

// Removed is a removal from the network: who removed the node, and
// when.
type Removed struct {
	By NodeInfo  `json:"by"`
	At time.Time `json:"at"`
}

// Removal is what gst remove did.
type Removal struct {
	Node NodeInfo `json:"node"` // the node removed
	Self bool     `json:"self"` // it is this node, which left the network
	// Stranded are the nodes that reached this one only through the
	// removed node.
	Stranded []NodeInfo `json:"stranded"`
}

// SubnetParams name the subnet of the network.
type SubnetParams struct {
	Subnet string `json:"subnet"`
}

// NetState is this node's part in the virtual network. Error says why
// it does not work; the rest is what it reached so far.
type NetState struct {
	Subnet    string    `json:"subnet,omitempty"`
	Address   string    `json:"address,omitempty"`
	Interface string    `json:"interface,omitempty"` // empty until the network is up
	Error     string    `json:"error,omitempty"`
	Hint      string    `json:"hint,omitempty"` // what to do about Error
	Peers     []NetPeer `json:"peers"`
}

// Ways that packets take to another node.
const (
	WayDirect   = "direct"    // over the UDP path to it
	WayUDPRelay = "udp-relay" // over the UDP paths of a relay
	WayRelay    = "relay"     // along the SSH links of the mesh
)

// NetPeer is another node of the virtual network.
type NetPeer struct {
	Node      string    `json:"node"` // its id
	Name      string    `json:"name"`
	Address   string    `json:"address"`
	Way       string    `json:"way"`                // one of the ways, or empty while it is offline
	Via       string    `json:"via,omitempty"`      // the name of the relay, with WayUDPRelay
	Endpoint  string    `json:"endpoint,omitempty"` // the IP:port of the other end of a UDP path
	Handshake time.Time `json:"handshake,omitzero"` // the latest WireGuard handshake
	Received  uint64    `json:"received"`           // bytes
	Sent      uint64    `json:"sent"`               // bytes
}

// LinkState is a configured link and its state. Error is the last
// failure, which may quote the remote gst. Peer is the node at the other
// end while the link runs.
type LinkState struct {
	Destination string    `json:"destination"`
	SSHArgs     []string  `json:"ssh_args,omitempty"`
	State       string    `json:"state"`
	Since       time.Time `json:"since,omitzero"`
	Error       string    `json:"error,omitempty"`
	Reconnects  int       `json:"reconnects"`
	Peer        *NodeInfo `json:"peer,omitempty"`
}

// NodeParams name a node of the mesh, as the user refers to it.
type NodeParams struct {
	Node string `json:"node"`
}

// Ping is a node's answer over the SSH links of the mesh: the node,
// the nodes in between, in order, and how long the answer took, in
// milliseconds.
type Ping struct {
	Node   NodeInfo   `json:"node"`
	Via    []NodeInfo `json:"via"`
	TimeMS float64    `json:"time_ms"`
}

// NetPingParams asks for a reply over the virtual network.
type NetPingParams struct {
	Node string `json:"node"`
	Size int    `json:"size,omitempty"` // of the packet's UDP payload, in bytes
}

// NetPing is a reply over the virtual network: it took the way that every
// program's packets take, through the interface and WireGuard.
type NetPing struct {
	Node    NodeInfo `json:"node"`
	Address string   `json:"address"`
	// Way is one of the ways, and empty for this node.
	Way      string     `json:"way,omitempty"`
	Endpoint string     `json:"endpoint,omitempty"` // the IP:port of the other end of a UDP path
	Via      []NodeInfo `json:"via"`                // the nodes on the way: along the SSH links, or the relay
	TimeMS   float64    `json:"time_ms"`
}

// DirectReport is the UDP path to a node, or why there is none, and
// what this node and that node did in their latest try at one.
type DirectReport struct {
	Node NodeInfo `json:"node"`
	// Off says that UDP paths are off on this node.
	Off    bool        `json:"off,omitempty"`
	Trying bool        `json:"trying,omitempty"` // a try is running
	Path   *DirectPath `json:"path,omitempty"`   // the running path
	// Next is when a new try can start, after a failure.
	Next  time.Time   `json:"next,omitzero"`
	Local DirectTrace `json:"local"`
	Peer  DirectTrace `json:"peer"`
	// PeerError says why the node's own trace is missing.
	PeerError string `json:"peer_error,omitempty"`
	// Stats says where packets get lost on this node.
	Stats DirectStats `json:"stats"`
}

// DirectStats is what this node knows of the packets of the network.
type DirectStats struct {
	Port        int      `json:"port,omitempty"`       // of the UDP sockets
	Interfaces  []string `json:"interfaces,omitempty"` // that they are bound to
	ReadBuffer  int      `json:"read_buffer,omitempty"`
	WriteBuffer int      `json:"write_buffer,omitempty"`
	// To the node of the report: packets that UDP could not send, which
	// then took the SSH links, and packets lost as the queue of those was full.
	WriteErrors uint64 `json:"write_errors"`
	QueueDrops  uint64 `json:"queue_drops"`
	// From any node: WireGuard packets from a source of no UDP path,
	// and packets lost as WireGuard could not keep up.
	Strays       uint64 `json:"strays"`
	InboundDrops uint64 `json:"inbound_drops"`
}

// DirectPath is a running UDP path as this node sees it: the IP:port at
// each end.
type DirectPath struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

// Topology is the network as one node knows it: its nodes, online or
// not, and the running links between them.
type Topology struct {
	Self   string     `json:"self"`   // this node's id
	Subnet string     `json:"subnet"` // of the virtual network; empty until one is chosen
	Nodes  []TopoNode `json:"nodes"`
	Links  []TopoLink `json:"links"`
}

// TopoNode is a node of the network.
type TopoNode struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Software  string    `json:"software,omitempty"`
	Reachable bool      `json:"reachable"`        // the SSH links lead to it now
	Route     []string  `json:"route,omitempty"`  // node ids from this node, for reachable nodes
	Direct    bool      `json:"direct,omitempty"` // this node's packets to it go over the UDP path to it
	Via       string    `json:"via,omitempty"`    // the id of the relay that this node's packets to it go through
	Relay     bool      `json:"relay,omitempty"`  // it relays
	Seen      time.Time `json:"seen,omitzero"`    // when it was last known online; zero for this node
	Net       *NodeNet  `json:"net,omitempty"`    // its part in the virtual network
}

// Online reports whether packets reach the node now.
func (n TopoNode) Online() bool { return n.Reachable || n.OverUDP() }

// OverUDP reports whether packets reach the node over UDP now: over the
// UDP path to it, or through a relay. Neither needs the links once it runs.
func (n TopoNode) OverUDP() bool { return n.Direct || n.Via != "" }

// Info is who the node is.
func (n TopoNode) Info() NodeInfo { return NodeInfo{ID: n.ID, Name: n.Name, Software: n.Software} }

// TopoLink is a running link, from the node that opened it.
type TopoLink struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// States of exposed ports; StateRunning means listening.
const (
	StateWaiting = "waiting" // for the virtual network
	StateFailed  = "failed"  // could not listen; Error says why
	StateStopped = "stopped" // the daemon does not run the rule: gst is down or not reachable
)

// ExposeState distinguishes a listening port from one waiting for the network
// or unable to bind. Running does not imply that the target is reachable.
type ExposeState struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
	Target   string `json:"target"`
	Address  string `json:"address,omitempty"`
	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
}
