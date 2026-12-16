package main

import (
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/narasaka/universal-clipboard/internal/config"
)

func TestStartIPhoneIgnoresCopiedLinuxService(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for path, data := range map[string]string{
		legacyIPhoneUnit():   "[Service]\n",
		pairingPath():        "saved\n",
		iphoneSettingsPath(): `{"wifi":false}`,
	} {
		if err := installFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan string, 1)
	oldRun := runIPhoneBridge
	runIPhoneBridge = func(ctx context.Context, id string, _ bool, _, _ int) error {
		started <- id
		<-ctx.Done()
		return nil
	}
	t.Cleanup(func() { runIPhoneBridge = oldRun })
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	startIPhone(ctx, config.Default(), log.New(io.Discard, "", 0), &wg)
	select {
	case id := <-started:
		if id != "saved" {
			t.Fatalf("bridge started for %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("iPhone sync did not start")
	}
}
