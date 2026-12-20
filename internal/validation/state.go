package validation

import (
	"fmt"
	"net"
	"net/netip"
	"sort"

	"github.com/lucaswren/s2l/internal/model"
)

func State(state model.AppState) error {
	nodes := map[string]bool{}
	for _, n := range state.Nodes {
		if n.ID == "" || nodes[n.ID] {
			return fmt.Errorf("backup contains missing or duplicate node IDs")
		}
		if err := Node(n); err != nil {
			return fmt.Errorf("invalid node %s: %w", n.ID, err)
		}
		nodes[n.ID] = true
	}
	ids := make(map[string]bool, len(state.Mappings))
	tuns, users := make(map[string]string, len(state.Mappings)), make(map[string]string, len(state.Mappings))
	tables := make(map[int]string, len(state.Mappings))
	type network struct {
		prefix netip.Prefix
		id     string
	}
	networks := make([]network, 0, len(state.Mappings))
	for _, m := range state.Mappings {
		if m.ID == "" || ids[m.ID] || !nodes[m.NodeID] {
			return fmt.Errorf("backup contains missing/duplicate mapping IDs or missing nodes")
		}
		ids[m.ID] = true
		if err := Mapping(m); err != nil {
			return fmt.Errorf("invalid mapping %s: %w", m.ID, err)
		}
		for _, other := range []string{tuns[m.TunName], tables[m.TableID], users[m.L2TPUser]} {
			if other != "" {
				return fmt.Errorf("mapping %s conflicts with %s", m.ID, other)
			}
		}
		tuns[m.TunName], tables[m.TableID], users[m.L2TPUser] = m.ID, m.ID, m.ID
		_, subnet, err := net.ParseCIDR(m.Subnet)
		if err != nil {
			return err
		}
		ones, _ := subnet.Mask.Size()
		prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte(subnet.IP.To4())), ones)
		networks = append(networks, network{prefix, m.ID})
	}
	// In start-address order, the first intersecting pair must be adjacent.
	sort.Slice(networks, func(i, j int) bool { return networks[i].prefix.Addr().Less(networks[j].prefix.Addr()) })
	for i := 1; i < len(networks); i++ {
		if networks[i-1].prefix.Overlaps(networks[i].prefix) {
			return fmt.Errorf("mapping %s conflicts with %s", networks[i].id, networks[i-1].id)
		}
	}
	return WANBindings(state.Nodes, state.Mappings)
}
