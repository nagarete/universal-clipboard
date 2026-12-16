package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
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

func TestPausingIPhoneSyncUsesTheLogonTaskConfig(t *testing.T) {
	useTestService(t)
	service := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", service)
	path := config.DefaultPath()
	for path, data := range map[string]string{
		path:                 fmt.Sprintf(`{"port": %d}`, unusedPort(t)),
		pairingPath():        "saved\n",
		iphoneSettingsPath(): `{"wifi":false}`,
	} {
		if err := installFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + service})), 0600); err != nil {
		t.Fatal(err)
	}
	fakeSchtasks(t, `@type "`+task+`"`+"\r\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := setPhoneSync("stop", true, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.IPhoneEnabled {
		t.Fatalf("the logon task config still has iPhone sync on: %v", err)
	}
}
