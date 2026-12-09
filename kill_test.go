package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/xhwarp/warp-client/internal/core"
)

// TestKillStaleCoresReal proves the sweep actually reaps every core the client
// spawned, not just the one pid recorded in state.json.
//
// The user's report was a dozen mihomo processes surviving a tray exit. Each
// connect retry, health repair and probe starts its own core, and disconnect
// only killed the recorded pid.
func TestKillStaleCoresReal(t *testing.T) {
	cDir, err := coreDir()
	if err != nil {
		t.Skip("no core dir")
	}
	bin := core.CoreInDir(cDir)
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no core binary")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(cfg, []byte("mixed-port: 17771\nexternal-controller: 127.0.0.1:19771\nmode: direct\nrules:\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var started []*exec.Cmd
	for i := 0; i < 3; i++ {
		c := exec.Command(bin, "-d", cDir, "-f", cfg)
		if err := c.Start(); err == nil {
			started = append(started, c)
		}
	}
	time.Sleep(2 * time.Second)
	fmt.Printf("started %d stray cores\n", len(started))

	n := core.KillStaleCores(bin)
	fmt.Printf("KillStaleCores swept %d\n", n)
	time.Sleep(time.Second)

	for _, c := range started {
		_ = c.Wait()
	}
	if n < len(started) {
		t.Fatalf("expected to sweep all %d strays, swept %d", len(started), n)
	}
}
