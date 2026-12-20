//go:build linux

package singbox

import (
	"context"
	"fmt"
	"github.com/lucaswren/s2l/internal/model"
	"os"
	"sync"
	"testing"
)

func TestFailedStartAndStopReclaimProcesses(t *testing.T) {
	if os.Getenv("VM_FIXTURE") != "1" {
		t.Skip("offline guest only")
	}
	m := NewManager("/bin/false")
	for i := 1; i <= 32; i++ {
		name := fmt.Sprintf("tun%d", i)
		err := m.Start(model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}, model.TunnelMapping{TunName: name, TableID: i})
		if err == nil || m.procs[name] == nil {
			t.Fatal("failed fixture", err)
		}
		if i == 1 {
			node := model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}
			line := model.TunnelMapping{TunName: name, TableID: i}
			if m.Restart(node, line) == nil || m.RuntimeSnapshot()[name].Process.Exits != 2 {
				t.Fatal("restart lost prior exit")
			}
			if err := m.StopForRecovery(name); err != nil {
				t.Fatal(err)
			}
			evidence := m.procs[name]
			if evidence == nil || evidence.log != nil || evidence.cmd != nil || evidence.resolver != nil || evidence.apiSecret != "" || evidence.processStatus().Exits != 2 {
				t.Fatal("incorrect recovery evidence")
			}
			if m.Restart(node, line) == nil || m.RuntimeSnapshot()[name].Process.Exits != 3 {
				t.Fatal("retry lost exit count")
			}
			if err := m.Stop(name); err != nil {
				t.Fatal(err)
			}
			if m.Start(node, line) == nil || m.RuntimeSnapshot()[name].Process.Exits != 1 {
				t.Fatal("reused name inherited stale exits")
			}
		}
		if e := m.Stop(name); e != nil {
			t.Fatal(e)
		}
	}
	bad := "tun177"
	done := make(chan struct{})
	close(done)
	if err := os.MkdirAll(ConfigPath(bad)+"/fixture", 0700); err != nil {
		t.Fatal(err)
	}
	m.procs[bad] = &managedProc{done: done}
	if err := m.Stop(bad); err == nil || m.procs[bad] != nil {
		t.Fatal("file error retained process or was hidden")
	}
	if err := os.Remove(ConfigPath(bad) + "/fixture"); err != nil {
		t.Fatal(err)
	}
	if len(m.pendingCleanup) != 1 {
		t.Fatal("missing cleanup retry")
	}
	m.StopAll()
	if _, err := os.Stat(ConfigPath(bad)); !os.IsNotExist(err) || len(m.pendingCleanup) != 0 {
		t.Fatal("shutdown failed to retry removal", err)
	}
	if len(m.RuntimeSnapshot())+len(m.locks)+len(m.PIDs()) != 0 {
		t.Fatal("retained stopped processes or locks")
	}
}

func TestProcessLockWaitersAndCancellation(t *testing.T) {
	m := NewManager("")
	unlock := m.lock("tun")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Connections(ctx, "tun"); err != context.Canceled {
		t.Fatal(err)
	}
	if err := m.CloseConnection(ctx, "tun", "id"); err != context.Canceled {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var guard sync.Mutex
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release := m.lock("tun")
			defer release()
			if !guard.TryLock() {
				t.Error("concurrent owners")
				return
			}
			guard.Unlock()
		}()
	}
	unlock()
	wg.Wait()
	if len(m.locks) != 0 {
		t.Fatal("lock retained")
	}
}
