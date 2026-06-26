// Package network owns the kata0 Linux bridge: per-instance TAP devices,
// in-memory IP allocation, and NAT so guests can reach the internet.
package network

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
)

// tapPrefix names the TAP devices we own, so a startup sweep can recognize
// leftovers from a previous run.
const tapPrefix = "kt-"

// Manager owns the bridge and the in-memory IPAM for its subnet.
type Manager struct {
	bridgeName string
	gateway    net.IP
	subnet     *net.IPNet
	// tapOwner/tapGroup own the TAP devices: jailer drops firecracker to an
	// unprivileged identity, and opening an existing TAP without
	// CAP_NET_ADMIN requires owning it.
	tapOwner int
	tapGroup int

	mu        sync.Mutex
	allocated map[uint32]bool
	next      uint32
	// exposed tracks open guest ports (kata expose) per instance IP; the
	// nft "exposed" chain is rebuilt from it on every change.
	exposed map[string]map[int64]bool
}

// New returns a Manager for a bridge at gatewayCIDR (e.g. "10.121.0.1/16").
// TAP devices are created owned by tapOwner/tapGroup, the identity the VMM
// runs as.
func New(bridgeName, gatewayCIDR string, tapOwner, tapGroup int) (*Manager, error) {
	ip, subnet, err := net.ParseCIDR(gatewayCIDR)
	if err != nil {
		return nil, fmt.Errorf("parsing subnet %q: %w", gatewayCIDR, err)
	}
	ip = ip.To4()
	if ip == nil {
		return nil, fmt.Errorf("subnet %q: IPv4 only", gatewayCIDR)
	}
	return &Manager{
		bridgeName: bridgeName,
		gateway:    ip,
		subnet:     subnet,
		tapOwner:   tapOwner,
		tapGroup:   tapGroup,
		allocated:  map[uint32]bool{ipToU32(ip): true},
		next:       ipToU32(ip) + 1,
		exposed:    map[string]map[int64]bool{},
	}, nil
}

// Gateway is the bridge's address, used as the guests' default route.
func (m *Manager) Gateway() net.IP { return m.gateway }

// Netmask is the subnet mask in dotted form (for ip= boot args).
func (m *Manager) Netmask() string {
	return net.IP(m.subnet.Mask).String()
}

// Setup creates the bridge if needed, assigns the gateway address, enables
// forwarding, and installs the NAT rule. Idempotent.
func (m *Manager) Setup() error {
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: m.bridgeName}}
	if err := netlink.LinkAdd(br); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("creating bridge %s: %w", m.bridgeName, err)
	}
	link, err := netlink.LinkByName(m.bridgeName)
	if err != nil {
		return err
	}
	ones, _ := m.subnet.Mask.Size()
	addr, err := netlink.ParseAddr(fmt.Sprintf("%s/%d", m.gateway, ones))
	if err != nil {
		return err
	}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("addressing bridge: %w", err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bringing bridge up: %w", err)
	}

	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
		return fmt.Errorf("enabling ip_forward: %w", err)
	}
	if err := m.installNAT(); err != nil {
		return err
	}
	m.allowDockerForward()
	return nil
}

// installNAT (re)creates our own nftables table; host rules are untouched.
// Declaring the table before deleting it makes the delete idempotent.
//
// Besides the outbound masquerade, the table owns the guests' inbound
// policy for routed clients (instance IPs are routable; see §2/§6): new
// connections to a guest IP are dropped unless the port is SSH or has been
// opened by kata expose (the "exposed" chain, rebuilt by syncExposed).
func (m *Manager) installNAT() error {
	rules := fmt.Sprintf(`table ip kata
delete table ip kata
table ip kata {
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %[1]s oifname != %[2]q masquerade
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		ip daddr %[1]s jump guest-inbound
	}
	chain guest-inbound {
		ct state related,established accept
		tcp dport 22 accept
		icmp type echo-request accept
		jump exposed
		drop
	}
	chain exposed {
	}
}
`, m.subnet, m.bridgeName)

	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("installing NAT rules: %w: %s", err, out)
	}
	return nil
}

// ExposePort opens a guest TCP port to routed clients. Idempotent.
func (m *Manager) ExposePort(ip string, port int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exposed[ip][port] {
		return nil
	}
	if m.exposed[ip] == nil {
		m.exposed[ip] = map[int64]bool{}
	}
	m.exposed[ip][port] = true
	if err := m.syncExposed(); err != nil {
		delete(m.exposed[ip], port)
		return err
	}
	return nil
}

// ReleasePorts closes all of an instance's exposed ports.
func (m *Manager) ReleasePorts(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, any := m.exposed[ip]; !any {
		return
	}
	delete(m.exposed, ip)
	if err := m.syncExposed(); err != nil {
		slog.Warn("releasing exposed ports", "ip", ip, "error", err)
	}
}

// syncExposed rebuilds the nft "exposed" chain from m.exposed. Callers hold
// mu.
func (m *Manager) syncExposed() error {
	var b strings.Builder
	b.WriteString("flush chain ip kata exposed\n")
	for ip, ports := range m.exposed {
		for port := range ports {
			fmt.Fprintf(&b, "add rule ip kata exposed ip daddr %s tcp dport %d accept\n", ip, port)
		}
	}
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("syncing exposed ports: %w: %s", err, out)
	}
	return nil
}

// allowDockerForward accepts the guest subnet's traffic in Docker's
// DOCKER-USER chain. A Docker-managed host sets the iptables FORWARD policy
// to DROP, which would strand the guests' traffic; DOCKER-USER is the chain
// Docker reserves for the host owner. The accepts are blanket — the actual
// inbound policy (SSH + exposed ports only) is enforced by our own forward
// chain (installNAT), whose drops apply regardless. Hosts without the chain
// don't need this — failure is logged and ignored. Best-effort and
// idempotent across server restarts.
func (m *Manager) allowDockerForward() {
	existing, err := exec.Command("nft", "list", "chain", "ip", "filter", "DOCKER-USER").CombinedOutput()
	if err != nil {
		slog.Info("skipping DOCKER-USER forward rules (no Docker-managed firewall?)", "error", err)
		return
	}
	for _, rule := range []string{
		fmt.Sprintf("ip daddr %s accept", m.subnet),
		fmt.Sprintf("ip saddr %s accept", m.subnet),
	} {
		if strings.Contains(string(existing), rule) {
			continue
		}
		cmd := exec.Command("nft", "insert", "rule", "ip", "filter", "DOCKER-USER", rule)
		if out, err := cmd.CombinedOutput(); err != nil {
			slog.Warn("installing DOCKER-USER forward rule", "rule", rule, "error", err, "output", string(out))
		}
	}
}

// SweepStale removes TAP devices left over from a previous server run. With
// no persisted state, a fresh start means nothing owns them.
func (m *Manager) SweepStale() {
	links, err := netlink.LinkList()
	if err != nil {
		slog.Warn("sweep: listing links", "error", err)
		return
	}
	for _, l := range links {
		if strings.HasPrefix(l.Attrs().Name, tapPrefix) {
			if err := netlink.LinkDel(l); err != nil {
				slog.Warn("sweep: deleting stale tap", "tap", l.Attrs().Name, "error", err)
			} else {
				slog.Info("sweep: deleted stale tap", "tap", l.Attrs().Name)
			}
		}
	}
}

// AllocateIP reserves the next free address in the subnet.
func (m *Manager) AllocateIP() (net.IP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	first := ipToU32(m.subnet.IP.To4()) + 1 // skip network address
	ones, bits := m.subnet.Mask.Size()
	last := ipToU32(m.subnet.IP.To4()) + (1 << (bits - ones)) - 2 // skip broadcast

	if m.next < first || m.next > last {
		m.next = first
	}
	for ip := m.next; ip <= last; ip++ {
		if !m.allocated[ip] {
			m.allocated[ip] = true
			m.next = ip + 1
			return u32ToIP(ip), nil
		}
	}
	for ip := first; ip < m.next; ip++ {
		if !m.allocated[ip] {
			m.allocated[ip] = true
			m.next = ip + 1
			return u32ToIP(ip), nil
		}
	}
	return nil, errors.New("subnet exhausted")
}

// ReleaseIP returns an address to the pool.
func (m *Manager) ReleaseIP(ip net.IP) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.allocated, ipToU32(ip.To4()))
}

// CreateTap makes a TAP device for an instance and attaches it to the
// bridge. suffix should be unique per instance (we use the ID's random
// part); interface names cap at 15 chars.
func (m *Manager) CreateTap(suffix string) (string, error) {
	name := tapPrefix + suffix
	if len(name) > 15 {
		name = name[:15]
	}
	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{Name: name},
		Mode:      netlink.TUNTAP_MODE_TAP,
		Owner:     uint32(m.tapOwner),
		Group:     uint32(m.tapGroup),
	}
	if err := netlink.LinkAdd(tap); err != nil {
		return "", fmt.Errorf("creating tap %s: %w", name, err)
	}
	bridge, err := netlink.LinkByName(m.bridgeName)
	if err != nil {
		return "", err
	}
	if err := netlink.LinkSetMaster(tap, bridge); err != nil {
		return "", fmt.Errorf("attaching %s to %s: %w", name, m.bridgeName, err)
	}
	if err := netlink.LinkSetUp(tap); err != nil {
		return "", fmt.Errorf("bringing %s up: %w", name, err)
	}
	return name, nil
}

// DeleteTap removes an instance's TAP device.
func (m *Manager) DeleteTap(name string) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return // already gone
	}
	if err := netlink.LinkDel(link); err != nil {
		slog.Warn("deleting tap", "tap", name, "error", err)
	}
}

func ipToU32(ip net.IP) uint32 {
	return binary.BigEndian.Uint32(ip.To4())
}

func u32ToIP(n uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, n)
	return ip
}
