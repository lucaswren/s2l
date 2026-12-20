package validation

import (
	"testing"

	"github.com/lucaswren/s2l/internal/model"
)

func TestStateConflictParity(t *testing.T) {
	state := model.AppState{Nodes: []model.SocksNode{{ID: "n", Addr: "127.0.0.1:1080"}}}
	for i, id := range []string{"a", "b", "c"} {
		state.Mappings = append(state.Mappings, model.TunnelMapping{ID: id, NodeID: "n", TunName: id, TableID: i + 1, L2TPUser: id, L2TPPass: "fixture"})
	}
	nets := []string{"10.0.1.0/24", "10.0.1.128/25", "10.0.0.0/23", "10.0.2.0/24", "10.0.1.0/25", "10.0.1.128/26", "192.168.1.0/24"}
	m := state.Mappings
	for _, a := range nets {
		for _, b := range nets {
			for _, c := range nets {
				m[0].Subnet, m[1].Subnet, m[2].Subnet = a, b, c
				want := SubnetsOverlap(a, b) || SubnetsOverlap(a, c) || SubnetsOverlap(b, c)
				if err := State(state); (err != nil) != want {
					t.Fatalf("%s %s %s conflict=%v err=%v", a, b, c, want, err)
				}
			}
		}
	}
	m[0].Subnet, m[1].Subnet, m[2].Subnet = nets[0], nets[3], nets[6]
	for _, change := range []func(*model.TunnelMapping){
		func(x *model.TunnelMapping) { x.TunName = m[0].TunName },
		func(x *model.TunnelMapping) { x.TableID = m[0].TableID },
		func(x *model.TunnelMapping) { x.L2TPUser = m[0].L2TPUser },
	} {
		original := m[2]
		change(&m[2])
		if State(state) == nil {
			t.Fatal("missed duplicate resource")
		}
		m[2] = original
	}
}
